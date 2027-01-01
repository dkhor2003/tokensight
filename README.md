# TokenSight

A local-first CLI that turns your AI coding tool session logs into trustworthy cost, token and usage metrics — built for developers who run Claude Code (and soon Codex) daily and want to know where their spend is going before the bill arrives.

Everything runs on your machine. Logs are parsed into a local SQLite database, exposed as Prometheus metrics, and visualized in a pre-provisioned Grafana dashboard. **No data ever leaves your computer.**

---

## Example Dashboard

![TokenSight Grafana dashboard showing budget gauges, all-time totals, and usage broken down by model, project, token type and agent tool](docs/images/dashboard.png)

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
| `notify` — cross-platform desktop notifications | ✅ Available |
| Codex log parsing | 🚧 Planned |

---

## Architecture

```mermaid
flowchart TB
    logs[("Claude Code logs<br/>~/.claude/projects/**/*.jsonl")]

    subgraph host["Your machine: one static binary"]
        direction TB
        cmd["cmd/tokensight<br/>scan · watch · report · notify"]
        watch["internal/watch<br/>re-scan every 15s, serve HTTP"]
        scan["internal/scan<br/>find changed files, one transaction each"]
        parser["internal/parser<br/>one parser per tool"]
        store["internal/store<br/>all SQLite access, migrations"]
        pricing["internal/pricing<br/>rate table, computes every cost"]
        metrics["internal/metrics<br/>/metrics, rebuilt on every scrape"]
        budget["internal/budget<br/>limits, day and week boundaries"]
        notify["internal/notify<br/>desktop notifications"]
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
    cmd -->|notify| notify
    watch --> scan
    watch --> metrics
    scan -->|raw lines| parser
    logs -->|read only| scan
    scan -->|parsed rows| store
    metrics -->|one snapshot per scrape| store
    store --> pricing
    store --> budget
    store <--> db
    prom -->|"scrapes 127.0.0.1:9477"| metrics
    graf -->|queries| prom
    prom -->|firing alerts| am
    notify -->|polls| am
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
| **Operating system** | Linux, macOS, or Windows | Log directories are resolved from your home directory, so no paths are hardcoded. Desktop notifications are the one exception — [not supported on macOS](#desktop-notifications). |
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

The binary is then at `./bin/tokensight`, which is **not** on your `PATH` — every `tokensight ...` command below assumes you have installed it. Copy it somewhere on your `PATH`:

```bash
# No sudo needed, and already on PATH on most distros:
mkdir -p ~/.local/bin && install -m 0755 bin/tokensight ~/.local/bin/

# Or system-wide:
sudo install -m 0755 bin/tokensight /usr/local/bin/
```

`install` copies rather than moves, so `./bin/tokensight` stays put for a quick rebuild-and-test loop. Re-run the copy after each `go build` to update the installed copy — otherwise `tokensight` keeps running the older binary, which is a confusing way to discover that a fix "did not work".

If `tokensight: command not found` persists, `~/.local/bin` is not on your `PATH`. Add it:

```bash
echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.bashrc && source ~/.bashrc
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
| `TOKENSIGHT_DAILY_BUDGET_USD` | _(unset)_ | Daily spending budget in USD. See [Budgets and alerts](#5-budgets-and-alerts). |
| `TOKENSIGHT_WEEKLY_BUDGET_USD` | _(unset)_ | Weekly spending budget in USD. |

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

A malformed budget **is** an error, unlike a missing path: falling back to "no budget" would leave you believing a guardrail was armed when it was not, and an unset budget exports no metric at all — so the mistake would be invisible on the dashboard that exists to catch it.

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
tokensight watch --daily-budget 20 --weekly-budget 100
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
| Alertmanager | <http://localhost:9093> | Firing budget and health alerts. Notifies nobody until you configure a receiver. |

These ports, and the exporter's own, bind to `127.0.0.1` by default, so nothing is reachable from your network.

```bash
docker compose -f docker/docker-compose.yml down    # stop
docker compose -f docker/docker-compose.yml down -v # stop and discard scraped history
```

#### Reading the rows of the dashboard

The dashboard mixes three different time semantics, which the row headings spell out, because the counters and Prometheus disagree about how much history exists:

- **Budget** reads the current calendar period — today, and this week — computed by the exporter from SQLite. It is blank unless you have [set a budget](#5-budgets-and-alerts), and it ignores the time picker and the Tool/Project pickers.
- **Totals, Breakdown and Distributions** read the counters directly. Because every counter is recomputed from SQLite on each scrape, these are **all-time** figures covering your entire log history, and they populate on the very first scrape. They ignore the time picker, and they should agree with `tokensight report`.
- **Trend** uses `rate()` and `increase()` over what Prometheus has actually scraped. These follow the time picker, and they are **empty on a fresh stack** until a few scrape intervals have gone by. That is not a bug — Prometheus only holds samples it collected itself, and it cannot retroactively ingest the months of history already in SQLite.

The headline **Estimated usage value at API rates** panel is not a bill — see [A note on cost accuracy](#a-note-on-cost-accuracy) before reading anything into the number, especially on a Pro or Max subscription.

**Exporter health** is the row that keeps the rest honest. A parser broken by an upstream log-format change produces a flat, plausible-looking dashboard that is indistinguishable from a quiet week. If `Unpriced requests` is above zero your spend is undercounted; if `Last successful parse` is climbing, nothing is being ingested at all.

### 5. Budgets and alerts

Set a budget and TokenSight tracks spend against it, on the dashboard and as an alert. Nothing is tracked until you set one.

```bash
# Flags, for a single run
tokensight watch --daily-budget 20 --weekly-budget 100

# Or environment variables, for every command
export TOKENSIGHT_DAILY_BUDGET_USD=20
export TOKENSIGHT_WEEKLY_BUDGET_USD=100
```

`tokensight report` prints the same number the dashboard gauge shows, so you can sanity-check the guardrail before letting it page you:

```
Budget — calendar periods in local time, recomputed at this moment:
  daily   since 2026-09-17 00:00 CDT  $5.01 of $20.00   25%
  weekly  since 2026-09-14 00:00 CDT  $5.01 of $100.00  5%
```

**Periods are calendar periods in your local timezone**, not rolling windows: the daily budget runs midnight to midnight and the weekly one from Monday 00:00. A rolling 24-hour window would keep an alert lit for a full day after one expensive afternoon; a calendar period resets, so a breach resolves on its own.

#### What fires

Rules live in [`docker/alerts.yml`](docker/alerts.yml) and are evaluated by Prometheus.

| Alert | Fires when | Severity |
| --- | --- | --- |
| `TokensightDailyBudgetWarning` | Daily spend reaches 80% of budget | warning |
| `TokensightDailyBudgetExceeded` | Daily spend reaches 100% | critical |
| `TokensightWeeklyBudgetExceeded` | Weekly spend reaches 100% | critical |
| `TokensightExporterDown` | Prometheus cannot scrape `tokensight watch` | warning |
| `TokensightParseStale` | No successful parse for 30 minutes | warning |
| `TokensightUnpricedRequests` | Any request uses a model with no price | info |
| `TokensightLogLinesSkipped` | Log lines could not be parsed, usually an upstream format change | warning |

The last four are not padding. A parser broken by an upstream log-format change reports no spend, which produces a budget ratio of `0.0` and a permanently green dashboard — the same picture as a quiet week. Those rules are what tell the two apart.

Every budget rule reads `tokensight_budget_utilization_ratio` rather than recomputing a threshold from `rate(tokensight_estimated_cost_usd_total)`, so the gauge, the CLI and the alert cannot drift apart into an argument about which one is right.

#### Getting notified

**By default, nothing is sent anywhere.** Alerts are visible at <http://localhost:9093> and on the dashboard's "Firing alerts" panel, and that is all — a local-first cost tool should not mail your project names and dollar figures to a third party because an example was live in a checked-in config.

To actually be notified, uncomment one of the receivers in [`docker/alertmanager.yml`](docker/alertmanager.yml), point `route.receiver` at it, and restart:

```bash
docker compose -f docker/docker-compose.yml restart alertmanager
```

#### Desktop notifications

`tokensight notify` polls Alertmanager and pops a native notification when an alert starts or stops firing. It needs the Docker stack running, since Alertmanager is what decides an alert is firing.

```bash
tokensight notify                      # terminal 3 — leave running
tokensight notify --once               # check the setup and exit
```

It polls rather than receiving webhooks. A webhook would need a listening socket reachable from the containers, and since containers reach the host at the Docker bridge address rather than `127.0.0.1`, that socket could not be loopback-only — an open port that renders arbitrary POST bodies as desktop popups is a bad trade on a laptop that joins public wifi. Polling is outbound-only and inherits Alertmanager's grouping and inhibit rules for free.

| Platform | Mechanism | Status |
| --- | --- | --- |
| **WSL → Windows** | `powershell.exe` toast, else `notify-send`/`gdbus` | ✅ Verified. Needs working interop — see below. |
| **Windows** | PowerShell toast | ✅ Supported. Ships with the OS; nothing to install. |
| **Linux** | `notify-send`, else `gdbus` | ✅ Supported. Needs a notification daemon and a desktop session. |
| **macOS** | — | ❌ **Not supported.** See below. |
| Anything else | `--notify-command` | Whatever you name. |

**macOS is not supported.** The code contains an `osascript` path, but it is unverified on real hardware and — more importantly — it cannot be made trustworthy: `osascript` exits successfully even when notifications are turned off for Script Editor in System Settings, so the startup probe would report a working notifier while nothing ever appears on screen. That is precisely the silent failure this feature exists to prevent, so macOS is documented as unsupported rather than shipped as a maybe. Use `--notify-command` with `terminal-notifier`, or `--terminal`, on a Mac.

**Linux needs two things**, and they are separate packages on Debian and Ubuntu: a client and a daemon.

```bash
sudo apt install libnotify-bin dunst     # Debian/Ubuntu
sudo dnf install libnotify dunst         # Fedora
```

A GNOME or KDE desktop session already runs a daemon, so `libnotify-bin` alone is usually enough there. If `notify-send` is missing but a daemon is running, `gdbus` is used instead — it arrives with glib, which any graphical session already depends on. A headless or SSH session has no desktop to draw on and will fall back to the terminal, which is the correct outcome rather than a bug.

**Windows needs nothing installed.** The toast borrows the AppID that Windows PowerShell registers for itself. On an image that does not register it (some Server SKUs), tokensight registers a single user-scoped key instead — no admin, no installer:

```powershell
# To remove it:
Remove-Item -Path 'HKCU:\SOFTWARE\Classes\AppUserModelId\TokenSight' -Recurse
```

**The mechanism is proved, not assumed.** At startup it sends a real test notification. If that fails it says which mechanism failed and why, then falls back to printing alerts in the terminal — because a notifier that exits 0 and displays nothing is the same silence this whole feature exists to break. On a WSL box with no notification daemon and broken interop, that looks like:

```
desktop notifications: powershell-toast unavailable: fork/exec .../powershell.exe: exec format error
desktop notifications: notify-send unavailable: exit status 1: GDBus.Error:org.freedesktop.DBus.Error.ServiceUnknown: ...
desktop notifications: none available, falling back to this terminal.
[ALERT] Daily budget exceeded (1169%) — Estimated spend since local midnight has passed the daily budget.
```

Use `--probe=false` to skip the startup notification, or `--terminal` to skip desktop delivery entirely.

**WSL note.** Windows toasts from WSL need interop working. If the probe reports `exec format error`, the `WSLInterop` binfmt registration is missing — `systemd=true` drops it on some builds even when `/etc/wsl.conf` enables interop:

```bash
sudo sh -c 'echo ":WSLInterop:M::MZ::/init:PF" > /usr/lib/binfmt.d/WSLInterop.conf'
sudo systemctl restart systemd-binfmt
```

**Custom mechanism.** Repeat `--notify-command` once per argument. Placeholders are substituted *within* an argument and the result is never re-split, so alert text containing spaces, quotes or shell metacharacters stays a single argument and can never become a command:

```bash
tokensight notify \
  --notify-command dunstify \
  --notify-command -u --notify-command '{{.Urgency}}' \
  --notify-command '{{.Title}}' --notify-command '{{.Body}}'
```

Available placeholders: `{{.Title}}`, `{{.Body}}`, `{{.Severity}}`, `{{.Urgency}}`.

**Critical alerts persist.** A budget breach (`severity: critical`) asks for a toast that stays on screen until you dismiss it — `scenario="reminder"` on Windows, urgency `critical` on Linux, which most libnotify daemons render with no timeout. Warnings and info stay transient, so the sticky ones keep meaning something. Prove the exact path a breach takes without waiting for one:

```bash
tokensight notify --once --test-severity critical
```

**What a native toast will and will not interrupt.** These are real OS notifications, so they appear over Chrome, VS Code or anything else that has focus. Two limits are the operating system's, not this tool's:

- **Windows** suppresses toasts under Focus Assist / Do Not Disturb, and the default automatic rule turns it on **when playing a game in full screen**. If you want budget alerts during games, turn that rule off in Settings → System → Notifications → Turn on do not disturb automatically.
Exclusive-fullscreen applications can suppress notifications entirely on every platform. If an alert must never be missed in that situation, pair the desktop notifier with a second receiver in `docker/alertmanager.yml` that reaches a different device.

**One notification per transition**, not per poll — a notifier that re-announced the same breach every 15 seconds is one you would mute within a day. Restarting re-announces whatever is firing at that moment, exactly once, because the state is in memory rather than in the database. Silencing an alert in Alertmanager stops notifications without claiming it resolved.

#### Testing the rules

The alert expressions are PromQL, so the Go test suite cannot reach them. They have their own unit tests:

```bash
docker run --rm -v "$PWD/docker:/etc/prometheus:ro" --entrypoint promtool \
  prom/prometheus:v2.55.1 test rules /etc/prometheus/alerts_test.yml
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
| `tokensight_budget_usd` | gauge | `period` |

`tokensight_last_successful_parse_timestamp_seconds`, `tokensight_log_lines_skipped_total` and `tokensight_unpriced_turns_total` exist so a parser broken by an upstream log-format change doesn't look identical to "no spend".

The two budget series carry only `period` (`daily` or `weekly`) — the budget is machine-wide, not per project — and are **absent entirely** when no budget is configured, rather than reporting zero.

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
