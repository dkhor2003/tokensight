# Tokensight

Local-first CLI that parses AI coding tool session logs (Claude Code, Codex,
and future sources) into SQLite, exposes Prometheus metrics, and ships a
pre-provisioned Grafana dashboard for cost/token/usage visibility and budget
alerting. No data leaves the user's machine. Ships as a single static binary.

## Working style

Work like a senior experience Go engineer who has shipped this kind of tool before: a single-binary, local-first log parser where the hard parts are malformed input, files that change while you read them, and numbers users will trust enough to alert on.

When there's a real fork in the design:

- List each option with 2-3 concrete pros/cons.
- Suggest the one you recommend, and why, in one sentence.
- Wait for my confirmation before writing implementation code. Sketching a
  struct or a query to make an option concrete is fine.

When writing code:

- Clarity over cleverness — people read this source to decide whether to
  trust its cost numbers.
- Name the tradeoff you made: one wide query vs several small ones, an extra
  column vs a join, buffering vs memory, allocation vs readability.
- Flag anything whose behavior changes when a JSONL file is mid-append, a
  session log is rotated or deleted, or `scan` and `watch` hit the same
  SQLite file at once.

Always think through:

- Failure modes — a truncated line, a log dir that doesn't exist, a model ID
  missing from `internal/pricing/`, SIGINT halfway through a scan. Partial
  results are acceptable; wrong totals are not.
- Idempotency — re-running `scan` over the same logs must not double-count.
  Say what the dedupe key is. For Claude Code it is two keys at two grains,
  not one: records dedupe on `uuid`, billable usage dedupes on `requestId`
  (see the one-request-many-records gotcha below). Enforce both with `UNIQUE`
  constraints and `INSERT ... ON CONFLICT DO NOTHING` so idempotency is a
  database property, not a Go invariant someone has to remember.
- Cost of growth — `/metrics` recomputes from SQLite on every scrape. If a
  change turns that into a full scan over months of sessions, say so and
  propose the index or rollup.

If a request is ambiguous, ask one clarifying question before proceeding —
don't assume.

## Commands

```bash
# Build
go build -o bin/tokensight ./cmd/tokensight

# Run the CLI
go run ./cmd/tokensight scan     # one-off parse of log sources into SQLite
go run ./cmd/tokensight watch    # long-running: tails logs, updates SQLite, serves /metrics
go run ./cmd/tokensight report   # prints a summary table to stdout

# Tests — always run the full suite before considering a change done
go test ./...

# Run a single package/test while iterating
go test ./internal/parser/... -run TestCodex

# Lint + vet — run both after any code change
golangci-lint run
go vet ./...

# Local observability stack
docker compose -f docker/docker-compose.yml up -d    # prometheus, alertmanager, grafana
docker compose -f docker/docker-compose.yml down     # stop and remove containers

# Alert rules
docker run --rm -v "$PWD/docker:/d:ro" -w /d --entrypoint promtool \
  prom/prometheus:v2.55.1 test rules alerts_test.yml
```

`tokensight watch` must be running on the host (not in Docker) before
`docker compose up` — Prometheus scrapes `host.docker.internal:9477`. It binds
`127.0.0.1` by default; plain Docker Engine on Linux needs
`--listen 172.17.0.1:9477`.

## Architecture

- `internal/parser/` — one file per log source (`claudecode.go`, `codex.go`),
  each implementing the `Parser` interface defined in `parser.go`. Parsers
  normalize their tool's JSONL format into the shared `Session`/`Turn` structs
  in `internal/model/`. Add new tools here.
- `internal/store/` — all SQLite access goes through this package
  (`modernc.org/sqlite`, no cgo, keeps the static-binary build simple). Never
  open a `sql.DB` anywhere else.
- `internal/metrics/` — Prometheus collector definitions and the `/metrics`
  HTTP handler (`promhttp`). Metrics are computed from SQLite on scrape, not
  cached in memory.
- `internal/scan/` — walks each tool's log dir, hands files to the matching
  parser, commits per file. Shared by `scan` and `watch` so discovery
  rules live in one place. One transaction per file: a SIGINT mid-run leaves
  already-scanned files durably stored.
- `internal/pricing/` — the rate table and `Cost`, the only place a request is
  priced. `internal/store/usage.go` calls it for every query, so the report,
  the counters and the budget gauge share one path. A new pricing rule goes in
  `pricing.Request` and `usageColumns`, never in a caller.
- `internal/budget/` — budget limits and the calendar day/week boundaries.
  `store.BudgetStatus` measures spend against them for both `report` and the
  collector.
- `internal/notify/` — polls Alertmanager and raises desktop notifications
  (`tokensight notify`). Platform dispatch is a `runtime.GOOS` switch with NO
  build tags, so every platform's argv is testable from any machine — a
  Windows toast compiled only on Windows is one nobody reviews. The single
  exception is `hidewindow_*.go`, because `syscall.SysProcAttr` genuinely
  differs per OS. Alert text is always data: argv elements for `notify-send`
  and `gdbus`, environment values for PowerShell, whose API is a scripting
  language. Never build a command string from an annotation.

  Supported: Windows, Linux (needs a client and a running daemon), and WSL
  (needs interop). macOS is NOT supported and the README says so — `osascript`
  exits 0 when notifications are disabled for Script Editor, so the startup
  probe cannot tell a working notifier from a silent one, which defeats the
  only guarantee this package makes. Do not "fix" this by shipping the
  osascript path as supported without a way to verify delivery.
- `cmd/tokensight/` — CLI entrypoint and subcommands (Cobra). Keep command
  files thin; business logic belongs in `internal/`.
- `docker/` — `docker-compose.yml`, `prometheus.yml`, and
  `grafana/provisioning/` (datasource + dashboard JSON, checked in — the
  dashboard must render with zero manual Grafana setup after `docker compose up`).
- Schema lives in `internal/store/schema.sql`, embedded via `go:embed` and
  applied on startup. Three tables carry three grains: `turns` (one row per
  log record, keyed by `uuid`), `request_usage` (one row per API request,
  keyed by `request_id`), and `tool_calls` (one row per agent tool
  invocation, keyed by the provider's tool-use ID). Token and cost
  aggregates read `request_usage`; `tool_calls_total` reads `tool_calls`.
  Don't collapse them. `schema.sql` is the frozen v2 base and runs on every
  open; later changes are appended to the `migrations` list in
  `internal/store/migrate.go`, which runs each one once (tracked by `PRAGMA
  user_version`) after backing up a non-empty database.

## Metrics

Everything here is exported by `internal/metrics/` and computed from SQLite on
scrape. These names are the contract the Grafana dashboards are built against
— renaming one is a breaking change that also touches
`docker/grafana/provisioning/`.

Conventions:

- Prefix every metric `tokensight_`. Base units only (seconds, bytes, USD),
  `_total` suffix on counters.
- Shared label set is `tool` (`claude-code`, `codex`), `model`, `project`.
  `tool` always means the AI coding tool the log came from.
- Never label by session ID, file path, or turn ID — that is unbounded
  cardinality and will melt Prometheus on a busy machine. Per-session
  questions are answered by histograms, not labels. `project` is a basename
  or stable slug, never the full filesystem path.
- Counters are monotonic across restarts because they are recomputed from
  SQLite, not accumulated in memory. A re-scan that double-counts shows up
  here as a counter that jumps — see the idempotency rule above.
- `type` on `tokens_total` splits cache tokens into `cache_read` and
  `cache_write` rather than a single `cached`, because providers bill them at
  very different rates (a cache read is roughly an order of magnitude cheaper
  than the write that created it). Blending them into one series makes
  `estimated_cost_usd_total` systematically wrong and gives the dashboard no
  way to show a cache that is being written more often than it is read.

Core usage and cost:

| Metric | Type | Labels |
| --- | --- | --- |
| `tokensight_tokens_total` | counter | `tool`, `model`, `project`, `type` (`input`/`output`/`cache_read`/`cache_write`) |
| `tokensight_estimated_cost_usd_total` | counter | `tool`, `model`, `project` |
| `tokensight_session_duration_seconds` | histogram | `tool`, `project` |
| `tokensight_active_sessions` | gauge | `tool`, `project` |

Distributions — these exist so "cost per session" is answerable without a
`session_id` label:

| Metric | Type | Labels |
| --- | --- | --- |
| `tokensight_session_cost_usd` | histogram | `tool`, `project` |
| `tokensight_turn_tokens` | histogram | `tool`, `model` |

Set explicit buckets on both, plus `session_duration_seconds`. The client
library defaults are HTTP-latency shaped (5ms–10s) and useless for sessions
that run for hours or turns that burn six-figure token counts.

Correctness and exporter health — a parser broken by an upstream log-format
change looks exactly like "no spend", so these are what keep a flat dashboard
honest:

| Metric | Type | Labels |
| --- | --- | --- |
| `tokensight_last_successful_parse_timestamp_seconds` | gauge | `tool` |
| `tokensight_log_lines_skipped_total` | counter | `tool`, `reason` |
| `tokensight_unpriced_turns_total` | counter | `tool`, `model` |

- `reason` is a closed set (`malformed`, `truncated`, `unknown_schema`) — never
  an error string, which would be unbounded cardinality.
- `tokensight_unpriced_turns_total` increments when a model ID is missing from
  `internal/pricing/`. Nonzero means `estimated_cost_usd_total` is undercounting;
  surface it on the dashboard rather than failing the scrape. It also means
  `budget_utilization_ratio` is undercounting, which is why the budget alerts
  ship alongside a rule on this counter.

Budget guardrail:

| Metric | Type | Labels |
| --- | --- | --- |
| `tokensight_budget_utilization_ratio` | gauge | `period` (`daily`/`weekly`) |
| `tokensight_budget_usd` | gauge | `period` (`daily`/`weekly`) |

Current-period spend over the configured budget, so the Grafana gauge and the
Alertmanager rule read the same number instead of each recomputing a rate
threshold. Alert on this, not on `rate(tokensight_estimated_cost_usd_total)`.
`tokensight_budget_usd` is a constant echo of the configured limit, so a panel
can render "$12.40 of $20" and an alert can name the limit it tripped without
either of them hardcoding it.

Periods are CALENDAR periods in the host's local timezone — midnight to
midnight, and Monday 00:00 for the week — not rolling windows. The boundary
lives in `internal/budget` and is used by `report`, the collector and (through
the gauge) the alert rules, because a CLI and a page that disagree about when
"today" started is the failure this metric exists to prevent.

Both series are ABSENT when no budget is configured, never zero. A ratio over a
zero budget is +Inf or NaN, which an alert rule reads as a permanent breach and
Prometheus may drop outright; and a zero would read on the dashboard as "you
have a budget and you are well under it".

Usage breakdown:

| Metric | Type | Labels |
| --- | --- | --- |
| `tokensight_tool_calls_total` | counter | `tool`, `agent_tool` |

`agent_tool` is the tool the agent invoked (`Bash`, `Edit`, `Read`) — distinct
from `tool`, the coding tool the session belongs to. Answers "what is driving
my spend" when raw token counts can't.

Do not export these — they are PromQL, not metrics:

- Burn rate — `rate(tokensight_estimated_cost_usd_total[1h])`.
- Cache hit ratio — from `tokensight_tokens_total` split by `type`.
- Mean cost per session — `_sum / _count` on `tokensight_session_cost_usd`.

Put anything reused across panels in a Prometheus recording rule instead of a
new collector.

## Alerting

Alert rules live in `docker/alerts.yml` and are tested with `promtool test
rules` against `docker/alerts_test.yml` — the Go suite cannot reach PromQL, and
an expression that never matches produces a stack that looks healthy for the
same reason a correct one does. Any new rule needs a case there.

Alertmanager's default receiver sends NOTHING, and that is deliberate: a
checked-in live webhook would mail a user's project names and dollar figures to
a third party on first `docker compose up`.

`tokensight notify` is the local consumer. Two rules it must keep:

- It POLLS Alertmanager, never receives webhooks. Containers reach the host at
  the Docker bridge address, so a webhook listener could not be loopback-only,
  and it would be rendering arbitrary POST bodies as desktop popups.
- It PROVES the notification mechanism at startup by sending a real one, and
  falls back loudly. `notify-send` exits 0 while displaying nothing when no
  D-Bus notification daemon is running, which is the default state on WSL —
  detection alone would ship the exact silence this feature exists to break.

## Code style

- Go 1.25+ — the floor is set by `modernc.org/sqlite`, which requires it as of
  v1.58.0. Bumping the driver can raise this again; a build box pinned to
  `GOTOOLCHAIN=local` on an older Go will fail rather than silently download a
  toolchain. Run `gofmt`/`goimports` before every commit (most editors do this
  on save — if yours doesn't, run `gofmt -w .`).
- Return errors, don't panic, outside of `main()` and true invariant
  violations. Wrap errors with `fmt.Errorf("...: %w", err)` for context.
- Structs (not `map[string]any`) for anything crossing a package boundary
  (`Session`, `Turn`, `MetricSample`).
- No ORM — raw SQL via `database/sql`, parameterized queries only.
- Prefer table-driven tests (`for _, tt := range tests`) — this is the
  existing convention across the test suite, follow it for new tests.

## Testing

- New parser → add a fixture JSONL file under
  `internal/parser/testdata/<tool>/` and a corresponding table-driven test.
  Use real (anonymized) log shapes, not hand-invented ones.
- Every new Prometheus metric needs a test asserting its value after seeding
  known SQLite rows — see `internal/metrics/metrics_test.go` for the pattern.
- Prefer running a single package/test during iteration; run `go test ./...`
  before calling a task done.

## Repo etiquette

- Branch naming: `feat/<short-desc>`, `fix/<short-desc>`.
- Commits: imperative mood, one logical change per commit.
- Every PR touching the schema or `internal/metrics/` must update
  `docker/grafana/provisioning/dashboards/` if a panel is affected.

## Gotchas

- Log paths differ per tool and OS (`~/.claude/projects/`, `~/.codex/sessions/`).
  Never hardcode `~` — resolve via `os.UserHomeDir()` and allow override via
  `TOKENSIGHT_<TOOL>_LOG_DIR` env vars (see `internal/config`).
- JSONL files are appended to while a session is active — `watch` mode must
  handle partial trailing lines (buffer until newline via `bufio.Scanner` /
  `bufio.Reader.ReadString`) instead of assuming each read is a complete record.
- One API request becomes MANY JSONL records in Claude Code logs — one per
  content block (`thinking`, each `tool_use`) — and every one of them repeats
  the same complete `usage` object. Summing `usage` per record inflates
  tokens and cost: measured at 1.83x over a real `~/.claude/projects` tree
  (1,267 assistant records, 639 distinct `requestId`s). Attribute usage once
  per `requestId`; count tool calls per record, since those really are
  distinct invocations. This is the failure that looks like "I spend more
  than I thought" rather than like a bug, so it has a fixture test.
- Cache token accounting is finer than read-vs-write: Claude Code reports
  `cache_creation.ephemeral_5m_input_tokens` and `ephemeral_1h_input_tokens`
  separately, and the two TTLs are priced differently. Store all three
  columns (`cache_read`, `cache_write_5m`, `cache_write_1h`) even though
  `tokens_total` currently exports writes as one `cache_write` series — the
  data is unrecoverable once discarded, the label can widen later.
- Messages Claude Code generated itself carry model `<synthetic>` and all-zero
  usage — an API error or an interrupt, never an API call. Most have no
  `requestId`, but **some do** (2 of 2,310 requests in a real tree). Detect
  them by model + zero usage, not by a missing `requestId`: storing one
  creates a `request_usage` row worth $0.00 with an empty model, which then
  sits in `unpriced_turns_total` forever and teaches the reader to ignore the
  one metric whose job is to say the cost estimate is low.
- Cost estimates come from a static pricing table in `internal/pricing/`,
  which goes stale when providers change prices. Check it before trusting
  cost numbers in a bug report. Cost is **never stored** — it is recomputed
  from `request_usage` on every report and every scrape, so fixing a rate is
  retroactive with no backfill. Do not add a `cost_usd` column: inserts are
  `ON CONFLICT DO NOTHING`, so a re-scan after a price fix would update zero
  rows and report no error.
- The usage object records `speed` and `inference_geo`, and both change the
  price (fast mode 2x, US inference 1.1x). Haiku 5.5 also charges 5x for prompts
  over 100k tokens. Tokens may only be summed before pricing when all of these
  match, so any query feeding a cost must group by them. Rows stored before
  parser version 2 have neither field and price at the standard rate.
- The database is not disposable. Claude Code deletes old logs, so for older
  sessions it is the only copy: all 26 files behind one real database were gone.
  Never suggest deleting it to fix a problem; write a migration.
- Bump the parser's version constant whenever it reads the same line
  differently. That is what makes the next scan overwrite existing rows
  (`store.Batch.Overwrite`); otherwise `DO NOTHING` keeps the old values.
- A record's `cwd` follows the agent's `cd`. The store files every record under
  the project its session started in (`sessionProjects`), or one session shows up
  as several projects.
- WSL does not pass the Linux environment to a Windows executable. Only
  variables named in `WSLENV` cross, and the flag picks the DIRECTION: `/w`
  shares when invoking Win32 from WSL, `/u` is the opposite. `internal/notify`
  hands the toast its text through the environment (the PowerShell API is a
  scripting language, so interpolating alert text into it would be an
  injection surface), which means the WSLENV plumbing is load-bearing. Get the
  flag wrong and every value arrives empty, `CreateToastNotifier` fails with
  "The parameter is incorrect. applicationId", and it reads like a bad AUMID
  rather than an empty one. Verified by hand against `powershell.exe`; pinned
  by TestWSLEnvPlumbing.
- `modernc.org/sqlite` is pure-Go (no cgo) — keep it that way so
  `CGO_ENABLED=0` cross-compilation keeps working. Don't swap in
  `mattn/go-sqlite3` without discussing it first.
