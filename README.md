# TokenSight

A local-first CLI that turns your AI coding tool session logs into trustworthy cost, token and usage metrics — built for developers who run Claude Code (and soon Codex) daily and want to know where their spend is going before the bill arrives.

Everything runs on your machine. Logs are parsed into a local SQLite database, exposed as Prometheus metrics, and visualized in a pre-provisioned Grafana dashboard. **No data ever leaves your computer.**

---

## Demo

<!-- TODO: add a screenshot or GIF of the Grafana dashboard and/or `tokensight report`. -->

_Coming soon._

---

## Features

- **Accurate token accounting.** Claude Code writes one log record per content block and repeats the full usage object on every one of them. TokenSight attributes usage once per API request, avoiding a measured **1.83x overcount** of tokens and cost.
- **Idempotent scanning.** Re-running `scan` over the same logs inserts nothing new. Deduplication is enforced by database primary keys, not by application logic, so a re-scan can never double-count your spend.
- **Cost estimation that ages well.** Cost is never stored — it is recomputed from a static pricing table on every report and every scrape, so correcting a stale rate retroactively fixes all historical numbers with no backfill.
- **Honest about what it doesn't know.** A model with no known rate is reported separately rather than being silently counted as free.
- **Prometheus metrics.** A `/metrics` endpoint computed from SQLite on every scrape, including exporter-health metrics so a broken parser never looks like "no spend".
- **Incremental watching.** `watch` re-reads only log files that actually changed, and correctly handles files being appended to by a live session.
- **Single static binary.** Pure Go with no cgo, so `CGO_ENABLED=0` cross-compilation works out of the box.

### Tech stack

| Layer | Technology |
| --- | --- |
| Language | Go 1.25+ |
| CLI framework | [Cobra](https://github.com/spf13/cobra) |
| Storage | SQLite via [`modernc.org/sqlite`](https://modernc.org/sqlite) (pure Go, no cgo) |
| Metrics | [Prometheus `client_golang`](https://github.com/prometheus/client_golang) |
| Dashboards | Grafana + Prometheus via Docker Compose |
| Alerting | Prometheus Alertmanager |

---

## Project status

TokenSight is under active development. The table below reflects what works today.

| Capability | Status |
| --- | --- |
| Claude Code log parsing → SQLite | ✅ Available |
| `report` — cost and usage by project, model, day or session, as a table or JSON | ✅ Available |
| Cost estimation from a static pricing table | ✅ Available |
| `watch` — incremental scanning + `/metrics` endpoint | ✅ Available |
| Pre-provisioned Grafana dashboard (Docker Compose) | ✅ Available |
| Budget guardrails and Alertmanager rules | ✅ Available |
| Codex log parsing | 🚧 Planned |

---

## Architecture

```mermaid
flowchart TB
    logs[("Claude Code logs<br/>~/.claude/projects/**/*.jsonl")]

    subgraph host["Your machine: one static binary"]
        direction TB
        cmd["cmd/tokensight<br/>scan · watch · report"]
        watch["internal/watch<br/>re-scan every 15s, serve HTTP"]
        scan["internal/scan<br/>find changed files, one transaction each"]
        parser["internal/parser<br/>one parser per tool"]
        store["internal/store<br/>all SQLite access, migrations"]
        pricing["internal/pricing<br/>rate table, computes every cost"]
        metrics["internal/metrics<br/>/metrics, rebuilt on every scrape"]
        db[("SQLite<br/>turns · request_usage · tool_calls")]
    end

    subgraph docker["Docker Compose (optional)"]
        direction TB
        prom["Prometheus<br/>history + alert rules"]
        graf["Grafana<br/>dashboard"]
        am["Alertmanager<br/>budget + health alerts"]
    end

    cmd -->|scan| scan
    cmd -->|watch| watch
    cmd -->|report| store
    watch --> scan
    watch --> metrics
    scan -->|raw lines| parser
    logs -->|read only| scan
    scan -->|parsed rows| store
    metrics -->|one snapshot per scrape| store
    store --> pricing
    store <--> db
    prom -->|"scrapes 127.0.0.1:9477"| metrics
    graf -->|queries| prom
    prom -->|firing alerts| am
```

Three choices explain most of the design:

- **Usage is stored per API request, not per log line.** Claude Code repeats the same usage on several lines, so `turns` (one row per line), `request_usage` (one row per request) and `tool_calls` are separate tables. Their primary keys make re-scanning safe.
- **Cost is never stored.** The database holds token counts, and `internal/pricing` turns them into dollars on every read. Correcting a rate corrects all of your history.
- **Every cost takes the same path.** The report, the dashboard and the budget alert all go through one pricing function, so they cannot disagree.

---

## Getting started

### Prerequisites

| Requirement | Version | Notes |
| --- | --- | --- |
| **Go** | **1.25 or newer** | Only needed to build from source. The floor is set by `modernc.org/sqlite`, which requires Go 1.25 as of v1.58.0. |
| **Operating system** | Linux, macOS, or Windows | Log directories are resolved from your home directory, so no paths are hardcoded. |
| **At least one supported AI coding tool** | — | Currently Claude Code. TokenSight reads logs that already exist on your machine; it does not need API keys or network access. |
| **Docker + Docker Compose** | _(optional)_ | Only required for the Grafana dashboard. Everything else — `scan`, `report`, `watch` — runs without it. |

> **No database setup is required.** SQLite is embedded in the binary, and the database file is created automatically on first run.

Check your Go version:

```bash
go version   # must report go1.25.0 or newer
```

### Installation

**Build from source:**

```bash
git clone https://github.com/dkhor2003/tokensight.git
cd tokensight
go build -o bin/tokensight ./cmd/tokensight
```

The binary is then at `./bin/tokensight`. Move it somewhere on your `PATH` to run it as `tokensight`:

```bash
sudo mv bin/tokensight /usr/local/bin/
```

Once this repository is public, `go install` will also work:

```bash
go install github.com/dkhor2003/tokensight/cmd/tokensight@latest
```

To cross-compile a fully static binary for another platform:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/tokensight ./cmd/tokensight
```

Verify the installation:

```bash
tokensight --version
```

### Configuration

TokenSight works with zero configuration. Every path below has a sensible default and can be overridden with an environment variable — useful if you keep logs in a non-standard location or want to analyze an archived log tree without touching your live one.

| Environment variable | Default | Purpose |
| --- | --- | --- |
| `TOKENSIGHT_CLAUDE_CODE_LOG_DIR` | `~/.claude/projects` | Where Claude Code session logs are read from. |
| `TOKENSIGHT_CODEX_LOG_DIR` | `~/.codex/sessions` | Where Codex session logs are read from _(parser not yet implemented)_. |
| `TOKENSIGHT_DB` | `~/.local/share/tokensight/tokensight.db` | Where the SQLite database is stored. |
| `TOKENSIGHT_BUDGET_DAILY_USD` | _unset_ | Daily spend budget in USD. Unset exports no budget metric. |
| `TOKENSIGHT_BUDGET_WEEKLY_USD` | _unset_ | Weekly spend budget in USD. Unset exports no budget metric. |

**Keep the database.** Claude Code deletes old logs, so for older sessions `tokensight.db` is the only record and cannot be rebuilt. When an upgrade changes the database format, TokenSight first saves a copy next to it, such as `tokensight.db.v0.bak`. You can delete that copy once the new version looks right.

There is no `.env` file. Set these in your shell, or inline for a single command:

```bash
# Analyze an archived log tree without touching your live database
TOKENSIGHT_CLAUDE_CODE_LOG_DIR=/backups/claude-logs \
TOKENSIGHT_DB=/tmp/archive.db \
  tokensight scan
```

The `--db` flag overrides both the default and `TOKENSIGHT_DB`:

```bash
tokensight scan --db ./local.db
```

**A missing log directory is not an error.** If you don't have a given tool installed, TokenSight reports that the directory was not found and exits successfully — so "no data" is never silently mistaken for "no spend".

---

## Usage

### 1. Scan your logs

```bash
tokensight scan
```

```
TOOL         FILES  UNCHANGED  NEW TURNS  NEW REQUESTS  NEW TOOL CALLS  SKIPPED
claude-code  24     0          5631       1903          2008            0

scanned in 1.168s
```

`scan` is safe to run as often as you like — re-running it inserts nothing new. Files whose size and modification time haven't changed are skipped without being re-read, which makes repeat scans roughly 20x faster. Use `--full` to force a complete re-parse:

```bash
tokensight scan --full
```

### 2. Read the summary

```bash
tokensight report
```

```
TOOL         PROJECT     SESSIONS  REQUESTS  TOOL CALLS  INPUT  OUTPUT     CACHE R     CACHE W    TOTAL       EST. VALUE
claude-code  api-server  12        939       987         1,878  1,244,240  150,925,594 3,074,603  155,246,315 $137.32
claude-code  web-client  7         436       459         872    533,593    62,948,282  1,797,156  65,279,903  $62.79
claude-code  docs-site   5         14        16          28     3,423      1,175,673   24,499     1,203,623   $0.92

ALL                      24        1389      1462        2,778  1,781,256  215,049,549 4,896,258  221,729,841 $201.03

Estimated value $201.03 at pay-as-you-go API rates — not a bill. A Pro or Max subscription is a flat fee, not per-token billing.
```

Narrow it down or change the grouping:

```bash
tokensight report --since 7d             # the last 7 days (12h also works)
tokensight report --by model             # or: project (default), day, session
tokensight report --since 7d --by day --json
```

A session belongs to the project it started in, even if the agent later changes directory.

Token counts come from request-level rows, so the totals match what an API bill would count — not the number of log records.

### 3. Serve metrics

```bash
tokensight watch
```

```
serving metrics on http://127.0.0.1:9477/metrics, scanning every 15s
```

`watch` re-scans your log directories on an interval and serves Prometheus metrics on port `9477`. It handles log files that are actively being written: a trailing partial line is left for the next pass, and records deduplicate on their UUID so re-reading a growing file never double-counts.

It listens on `127.0.0.1` only, because the metrics include your project names and spend and have no password. Use `--listen` to change that.

Scrape it directly to see what is exported:

```bash
curl -s localhost:9477/metrics | grep '^tokensight_'
```

Useful flags:

```bash
# Listen on a different address and poll more frequently
tokensight watch --listen 127.0.0.1:9500 --interval 5s

# Treat a session as active if it logged anything in the last 30 minutes
tokensight watch --active-window 30m

# Set a budget, so the gauge and the alerts have a denominator
tokensight watch --budget-daily 20 --budget-weekly 100
```

Run `tokensight <command> --help` for the full flag list.

### 4. View the dashboard

The Grafana dashboard is pre-provisioned — there is no dashboard to import and no datasource to wire up.

**`tokensight watch` must already be running on the host**, because Prometheus scrapes it at `host.docker.internal:9477`. It stays on the host rather than in a container so it can read your log directories and database without bind-mounting your home directory into a container.

```bash
tokensight watch                                  # terminal 1 — leave running
docker compose -f docker/docker-compose.yml up -d # terminal 2
```

> **Linux with plain Docker Engine** (not Docker Desktop): containers cannot reach `127.0.0.1` on the host, so start the exporter with `tokensight watch --listen 172.17.0.1:9477`. That is Docker's default bridge address; `docker network inspect bridge` shows yours.

Then open **<http://localhost:3000>**. It lands directly on the dashboard, with no login prompt.

| Service | URL | Notes |
| --- | --- | --- |
| Grafana | <http://localhost:3000> | Anonymous read access. Sign in as `admin` / `admin` to edit. |
| Prometheus | <http://localhost:9090> | Useful for checking the scrape target is `UP`, and for the Alerts tab. |
| Alertmanager | <http://localhost:9093> | Firing budget and health alerts. Silence them here. |

These ports, and the exporter's own, bind to `127.0.0.1` by default, so nothing is reachable from your network.

```bash
docker compose -f docker/docker-compose.yml down    # stop
docker compose -f docker/docker-compose.yml down -v # stop and discard scraped history
```

#### Reading the rows of the dashboard

The dashboard mixes three different time semantics, which the row headings spell out, because the counters and Prometheus disagree about how much history exists:

- **Budget** reads the current calendar period — today, and this week — computed by the exporter from SQLite. It is blank unless you have [set a budget](#5-set-a-budget), and it ignores the time picker and the Tool/Project pickers.
- **Totals, Breakdown and Distributions** read the counters directly. Because every counter is recomputed from SQLite on each scrape, these are **all-time** figures covering your entire log history, and they populate on the very first scrape. They ignore the time picker, and they should agree with `tokensight report`.
- **Trend** uses `rate()` and `increase()` over what Prometheus has actually scraped. These follow the time picker, and they are **empty on a fresh stack** until a few scrape intervals have gone by. That is not a bug — Prometheus only holds samples it collected itself, and it cannot retroactively ingest the months of history already in SQLite.

The headline **Estimated usage value at API rates** panel is not a bill — see [A note on cost accuracy](#a-note-on-cost-accuracy) before reading anything into the number, especially on a Pro or Max subscription.

**Exporter health** is the row that keeps the rest honest. A parser broken by an upstream log-format change produces a flat, plausible-looking dashboard that is indistinguishable from a quiet week. If `Unpriced requests` is above zero your spend is undercounted; if `Last successful parse` is climbing, nothing is being ingested at all.

### 5. Set a budget

Budgets are opt-in. Give TokenSight a daily or weekly ceiling in USD and it exports `tokensight_budget_utilization_ratio` — current-period spend over your budget, where `1` means spent:

```bash
tokensight watch --budget-daily 20 --budget-weekly 100

# or, so the setting survives a restart
export TOKENSIGHT_BUDGET_DAILY_USD=20
export TOKENSIGHT_BUDGET_WEEKLY_USD=100
```

```bash
curl -s localhost:9477/metrics | grep budget_utilization
tokensight_budget_utilization_ratio{period="daily"} 0.207
tokensight_budget_utilization_ratio{period="weekly"} 0.387
```

A few things worth knowing before you alert on it:

- **Periods are calendar periods in your local timezone.** The daily ratio resets at midnight and the weekly one on Monday, so it answers "have I spent today's budget", not "what have I spent in the last 24 hours". Spend before the boundary does not count against the new period, even though the all-time cost counter keeps climbing.
- **No budget means no metric.** With nothing configured the series is absent rather than zero — the dashboard gauge reads *no budget set*, and the alerts have nothing to fire on. A zero would claim you are comfortably under a limit you never chose.
- **A budget is machine-wide.** It carries only a `period` label, so the dashboard's Tool and Project pickers do not apply to it.
- **It is the same estimate as everything else here.** If `Unpriced requests` is nonzero, this ratio is low by whatever those requests cost.
- **The exporter computes it from SQLite, not from scraped history.** That is why it survives restarting the Docker stack, and why the Grafana gauge and the Alertmanager rule always read one number rather than two approximations of it.

#### Alerts

Once a budget is set, Prometheus evaluates the rules in [`docker/rules.yml`](docker/rules.yml) and Alertmanager shows what is firing at **<http://localhost:9093>**.

| Alert | Fires when | Severity |
| --- | --- | --- |
| `TokensightBudgetWarning` | 80% of the period budget is spent, for 5m | warning |
| `TokensightBudgetExceeded` | The budget is spent, for 2m | critical |
| `TokensightExporterDown` | Prometheus cannot scrape `tokensight watch`, for 5m | critical |
| `TokensightParseStale` | No successful pass over a log directory in 10m | warning |
| `TokensightUnpricedModel` | New requests with no published price, so cost is undercounted | warning |
| `TokensightLogLinesSkipped` | Log lines could not be parsed — usually an upstream format change | warning |

The last four are not decoration. A budget alert that never fires is indistinguishable from being under budget, so the health alerts are what make the budget ones trustworthy.

**By default, alerts go nowhere but the UI.** That is deliberate for a tool whose whole claim is that nothing leaves your machine — notifying Slack means handing a webhook URL your spend pattern. To change that, uncomment one of the receivers in [`docker/alertmanager.yml`](docker/alertmanager.yml), point `route.receiver` at it, and restart:

```bash
docker compose -f docker/docker-compose.yml restart alertmanager
```

### Exported metrics

All metrics are prefixed `tokensight_` and computed from SQLite on every scrape, so counters stay monotonic across restarts.

| Metric | Type | Labels |
| --- | --- | --- |
| `tokensight_tokens_total` | counter | `tool`, `model`, `project`, `type` |
| `tokensight_estimated_cost_usd_total` | counter | `tool`, `model`, `project` |
| `tokensight_session_duration_seconds` | histogram | `tool`, `project` |
| `tokensight_session_cost_usd` | histogram | `tool`, `project` |
| `tokensight_turn_tokens` | histogram | `tool`, `model` |
| `tokensight_active_sessions` | gauge | `tool`, `project` |
| `tokensight_tool_calls_total` | counter | `tool`, `agent_tool` |
| `tokensight_last_successful_parse_timestamp_seconds` | gauge | `tool` |
| `tokensight_log_lines_skipped_total` | counter | `tool`, `reason` |
| `tokensight_unpriced_turns_total` | counter | `tool`, `model` |
| `tokensight_budget_utilization_ratio` | gauge | `period` |

`tokensight_unpriced_turns_total` and the two metrics above it exist so a parser broken by an upstream log-format change doesn't look identical to "no spend".

---

## A note on cost accuracy

### These numbers are not a bill

Every dollar figure TokenSight reports is **estimated value at pay-as-you-go API rates** — what your usage *would* have cost if you had bought it through the Claude API.

**If you use Claude Code through a Claude Pro or Max subscription, you are not charged per token.** You pay a flat subscription fee and your usage is governed by usage limits. TokenSight cannot see how you are billed — nothing in the logs records it — so it prices every token at published API rates regardless. Read the number as the value your subscription covered, not as an amount owed.

The figure is often surprisingly large, and that is expected rather than alarming: agentic coding is dominated by **cache reads**, where the agent re-reads context it already built. Those are the cheapest tokens per unit ($0.50/MTok on Opus 5) but easily 95%+ of the volume, so they add up while costing little each.

### What the estimate covers

Beyond each model's base rates, three surcharges are applied when the logs record them:

- **Fast mode**, on models with a published fast rate.
- **US-only inference** (`inference_geo: "us"`), which adds 10%.
- **Long prompts** on Haiku 5.5, which cost more above 100,000 tokens.

Requests stored by a version that did not record speed or region are priced at the standard rate. Private discounts and batch pricing are not visible in the logs.

If a cost number looks wrong, the pricing table is the first place to check. A model ID with no known rate is never counted as free — it is reported separately, and surfaced through `tokensight_unpriced_turns_total`.

---

## Development

```bash
# Run the full test suite
go test ./...

# Run a single package while iterating
go test ./internal/parser/... -run TestClaudeCode

# Lint and vet
golangci-lint run
go vet ./...
```

Contributions are welcome. Please run `gofmt`, `go vet ./...` and the full test suite before opening a pull request.

---

## License

Released under the **MIT License**. See [LICENSE](LICENSE) for the full text.
