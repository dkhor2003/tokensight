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
