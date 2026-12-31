-- tokensight schema — v1
--
-- No migration framework. Schema changes are additive ALTER TABLE statements
-- appended to this file under a new version comment.
--
-- The central design constraint: a log record and a billable API request are
-- DIFFERENT GRAINS. Claude Code writes one record per content block and
-- repeats the full usage object on every one of them, so summing usage per
-- record overcounts (measured 1.83x on a real ~/.claude/projects tree).
-- Records live in `turns`, billing lives in `request_usage`, and the primary
-- keys below are what make a re-scan a no-op instead of a double-count.

-- One row per log record.
CREATE TABLE IF NOT EXISTS turns (
    uuid         TEXT PRIMARY KEY,
    request_id   TEXT,                      -- NULL for non-assistant records
    session_id   TEXT    NOT NULL,
    tool         TEXT    NOT NULL,
    model        TEXT,                      -- NULL for user records
    project      TEXT    NOT NULL,
    role         TEXT    NOT NULL,
    is_sidechain INTEGER NOT NULL DEFAULT 0,
    ts           INTEGER NOT NULL           -- unix seconds, UTC
);

CREATE INDEX IF NOT EXISTS idx_turns_session ON turns (session_id);
CREATE INDEX IF NOT EXISTS idx_turns_tool_project_ts ON turns (tool, project, ts);

-- One row per API request. This is the only table token totals come from.
--
-- request_id is the PRIMARY KEY rather than a plain column: it turns "count
-- usage once per request" from a rule someone has to remember into something
-- the database enforces, for re-scans and for the several log records that
-- each repeat the same usage block.
CREATE TABLE IF NOT EXISTS request_usage (
    request_id            TEXT PRIMARY KEY,
    session_id            TEXT    NOT NULL,
    tool                  TEXT    NOT NULL,
    model                 TEXT,
    project               TEXT    NOT NULL,
    ts                    INTEGER NOT NULL,
    input_tokens          INTEGER NOT NULL DEFAULT 0,
    output_tokens         INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
    cache_write_5m_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_usage_tool_project_ts ON request_usage (tool, project, ts);
CREATE INDEX IF NOT EXISTS idx_usage_model ON request_usage (model);

-- One row per agent tool invocation.
--
-- Separate table, not a column on turns: an assistant record can hold several
-- parallel tool_use blocks (observed: 4 Reads in one record), so a single
-- agent_tool column would silently drop all but the first. The provider's
-- tool-use ID is globally unique, which makes re-scan idempotency free.
CREATE TABLE IF NOT EXISTS tool_calls (
    id         TEXT PRIMARY KEY,            -- e.g. "toolu_01GLFe..."
    turn_uuid  TEXT    NOT NULL,
    tool       TEXT    NOT NULL,            -- denormalized from turns: the
    ts         INTEGER NOT NULL,            -- metrics query filters on both,
    agent_tool TEXT    NOT NULL             -- and a join per scrape is not
);                                          -- worth saving two small columns.

CREATE INDEX IF NOT EXISTS idx_tool_calls_tool_agent ON tool_calls (tool, agent_tool);
CREATE INDEX IF NOT EXISTS idx_tool_calls_turn ON tool_calls (turn_uuid);

-- tokensight schema — v2
--
-- Exporter health. The three tables above answer "what did the logs say"; the
-- two below answer "did we actually read them recently, and what could we not
-- read" — which is the difference between a flat dashboard that means no spend
-- and one that means the parser broke.

-- One row per log file we have parsed.
--
-- Two jobs. It is the source of tokensight_log_lines_skipped_total, and it is
-- what lets `watch` re-parse only files that changed instead of re-reading
-- months of history every poll.
--
-- UPSERT semantics are REPLACE, not accumulate: re-parsing a file re-observes
-- the same bad lines, so adding would inflate the skip counter on every pass.
-- The consequence is that the counter is not strictly monotonic — deleting or
-- rotating away a log file lowers the sum, which Prometheus reads as a counter
-- reset. That is the same shape as a process restart, which every counter here
-- already survives, and it is the cheaper trade against double-counting.
--
-- `path` is a column and never a metric label: it is high-cardinality and
-- leaks the user's filesystem layout.
CREATE TABLE IF NOT EXISTS scan_files (
    path                   TEXT PRIMARY KEY,
    tool                   TEXT    NOT NULL,
    size                   INTEGER NOT NULL,  -- as of the moment BEFORE parsing
    mtime                  INTEGER NOT NULL,  -- likewise; see store.Batch.File
    parsed_at              INTEGER NOT NULL,  -- diagnostic only, not a metric
    parser_version         INTEGER NOT NULL DEFAULT 1,
    skipped_malformed      INTEGER NOT NULL DEFAULT 0,
    skipped_unknown_schema INTEGER NOT NULL DEFAULT 0,
    partial_tail           INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_scan_files_tool ON scan_files (tool);

-- One row per tool: when a full pass over its log dir last completed without
-- error.
--
-- Separate from scan_files.parsed_at on purpose. Once `watch` skips unchanged
-- files, an idle hour parses no files at all, so MAX(parsed_at) would go stale
-- while the exporter is perfectly healthy — and
-- tokensight_last_successful_parse_timestamp_seconds would report a broken
-- parser every time the user stopped typing. This column tracks liveness of
-- the pass, not of any one file.
CREATE TABLE IF NOT EXISTS parse_state (
    tool    TEXT PRIMARY KEY,
    last_ok INTEGER NOT NULL
);

-- tokensight schema — v3
--
-- The budget gauge asks a question none of the indexes above can answer: total
-- spend since a wall-clock instant, across every tool and project. The existing
-- idx_usage_tool_project_ts leads with `tool`, so a bare `ts >= ?` filter cannot
-- seek into it.
--
-- Covering, not just (ts). Measured on a synthetic 400k-row request_usage (about
-- a year of heavy use) querying a one-day window:
--
--   plain (ts) index          100.8 ms  -- planner ignores it, full index scan
--   covering index below        1.5 ms  -- range seek, no table lookups
--
-- The plain version loses because SQLite prefers idx_usage_model, which
-- satisfies GROUP BY model without a sort, over a ts range that then needs one.
-- Including the grouped and summed columns makes the range seek cheap enough to
-- win outright, and the query pairs this with `GROUP BY +model` so the planner
-- is not tempted back — see usageSinceQuery in internal/store/metrics.go.
--
-- The cost is real: this index duplicates most of the widest table here, so
-- expect the database file to grow by roughly the size of request_usage. That
-- buys a scrape whose cost tracks the size of the budget window (at most seven
-- days) instead of all history, on a /metrics endpoint scraped every 15
-- seconds forever.
CREATE INDEX IF NOT EXISTS idx_usage_ts ON request_usage (
    ts,
    model,
    input_tokens,
    output_tokens,
    cache_read_tokens,
    cache_write_5m_tokens,
    cache_write_1h_tokens
);
