// Package model holds the normalized structs that every log parser produces
// and every consumer (store, metrics, report) reads. Parsers translate their
// tool's native JSONL into these types; nothing downstream should ever see a
// tool-specific field.
package model

import "time"

// Tool identifiers. These are the values of the `tool` metric label.
const (
	ToolClaudeCode = "claude-code"
	ToolCodex      = "codex"
)

// ProjectUnknown is the project of a record that carried no working directory.
const ProjectUnknown = "unknown"

// Skip reasons. Closed set — these become the `reason` label on
// tokensight_log_lines_skipped_total, so they must never carry an error
// string or any other unbounded value.
const (
	SkipMalformed     = "malformed"
	SkipTruncated     = "truncated"
	SkipUnknownSchema = "unknown_schema"
)

// Turn is one record in a session log: a user message, an assistant message,
// or anything else that occupies a line and carries a timestamp.
//
// One assistant *request* can produce several Turns — Claude Code writes one
// record per content block — so a Turn is NOT the unit of billing. Token
// counts live on RequestUsage, keyed by RequestID. See the one-request-many-
// records gotcha in CLAUDE.md.
type Turn struct {
	UUID        string // globally unique per record; the scan dedupe key
	RequestID   string // empty for non-assistant records
	SessionID   string
	Tool        string
	Model       string // empty for user records
	Project     string // basename of cwd, never a full path; the store files it under the session's first
	Role        string // "user" | "assistant"
	IsSidechain bool   // subagent turn; still billable
	Timestamp   time.Time
}

// RequestUsage is the billable unit: one API request, counted once no matter
// how many log records repeat its usage block.
//
// Cache writes are split by TTL because providers price the two tiers
// differently. tokensight_tokens_total currently merges them into a single
// cache_write series, but the split is stored because it cannot be recovered
// once discarded.
type RequestUsage struct {
	RequestID string
	SessionID string
	Tool      string
	Model     string
	Project   string
	Timestamp time.Time

	// Both change the price. Empty when the log predates them.
	Speed        string // "standard" | "fast"
	InferenceGeo string // "global" | "us"

	InputTokens        int64
	OutputTokens       int64
	CacheReadTokens    int64
	CacheWrite5mTokens int64
	CacheWrite1hTokens int64
}

// TotalTokens is every token attributed to the request, for report summaries.
func (u RequestUsage) TotalTokens() int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens +
		u.CacheWrite5mTokens + u.CacheWrite1hTokens
}

// ToolCall is a single agent tool invocation (Bash, Edit, Read...).
//
// Unlike usage, tool calls really are per-record — and a single record can
// hold several when the agent calls tools in parallel, so they get their own
// rows keyed by the provider's tool-use ID rather than a column on Turn.
type ToolCall struct {
	ID        string // provider tool-use ID, e.g. "toolu_01GLFe..."; PK
	TurnUUID  string
	Tool      string // the coding tool the session belongs to
	AgentTool string // the tool the agent invoked
	Timestamp time.Time
}
