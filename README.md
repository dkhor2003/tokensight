# TokenSight

## Problem
People running Claude Code, Codex, Cursor, etc. daily have no unified, cross-tool view of spend and usage, and no way to catch a runaway session before it blows past budget. A couple of local-first tools already exist for single tools (Codex-only, or Claude Code + Codex combined) — the gap is cross-tool aggregation, budget guardrails, and team rollups.


## Usefulness
Parses local log/session files from multiple AI coding tools, normalizes into SQLite, and gives real-time cost/token visibility. The Grafana layer is a natural fit here since usage is genuinely time-series data — token burn rate, cost per session, cost per project — and alerting (via Prometheus Alertmanager) can actually notify you before you overspend, which is something none of the existing single-tool dashboards do.

## Differentiation
Differentiation: Existing tools are single-vendor (Codex-only, or Claude+Codex). Cross-tool normalization (Claude Code, Codex, and ideally Cursor) plus active alerting (not just passive dashboards) plus optional team-level rollup for shared API keys is unclaimed territory.

## Metrics
Metrics worth tracking:
- tokens_total (counter, labeled by tool, model, project, and type: input/output/cached)
- estimated_cost_usd_total (counter, same label set)
- session_duration_seconds (histogram)
- active_sessions (gauge, real-time)
- Alertmanager rule: estimated_cost_usd_total rate exceeding a configurable weekly/daily threshold

## Tech Stack:
- Language: Go
- Storage: SQLite, with a normalized schema (sessions, messages/turns, tool_source) so cross-tool queries are easy
- Log sources: ~/.claude/projects/**/*.jsonl, ~/.codex/sessions/**/*.jsonl (both JSONL formats already documented by existing tools — you'd follow the same parsing conventions), plus Cursor's local storage if you want to be first to cover it
- Metrics exposure: /metrics endpoint updated on a short poll interval (watch the log dirs for new files/append events, e.g. via watchdog in Python)
- Docker Compose services: prometheus, grafana, and this one specifically benefits from alertmanager for the budget-guardrail feature — genuinely useful and differentiating, not just decorative.
```yaml
# docker-compose.yml (shared shape across all three projects)
services:
  prometheus:
    image: prom/prometheus
    volumes:
      - ./prometheus.yml:/etc/prometheus/prometheus.yml
    ports:
      - "9090:9090"
    extra_hosts:
      - "host.docker.internal:host-gateway"  # lets Prometheus scrape the host's /metrics endpoint

  grafana:
    image: grafana/grafana
    volumes:
      - ./grafana/provisioning:/etc/grafana/provisioning  # pre-baked datasource + dashboard JSON
    ports:
      - "3000:3000"
    depends_on:
      - prometheus
```

With `prometheus.yml` pointing its scrape target at host.docker.internal:<your-tool's-port>.