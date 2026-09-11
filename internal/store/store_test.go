package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
)

func TestInsertIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	batch := sampleBatch()

	first, err := st.Insert(ctx, batch)
	if err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if first.TurnsInserted != 3 || first.UsageInserted != 1 || first.ToolCallsInserted != 2 {
		t.Fatalf("first insert = %+v, want 3 turns / 1 usage / 2 tool calls", first)
	}

	// Re-scanning the same logs must change nothing. If this regresses, the
	// Prometheus counters jump on every scan and every cost number inflates.
	second, err := st.Insert(ctx, batch)
	if err != nil {
		t.Fatalf("second insert: %v", err)
	}
	if second.TurnsInserted != 0 || second.UsageInserted != 0 || second.ToolCallsInserted != 0 {
		t.Errorf("re-scan inserted rows: %+v, want all zero", second)
	}

	tests := []struct {
		table string
		want  int64
	}{
		{"turns", 3},
		{"request_usage", 1},
		{"tool_calls", 2},
	}
	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			got, err := st.CountRows(ctx, tt.table)
			if err != nil {
				t.Fatalf("count: %v", err)
			}
			if got != tt.want {
				t.Errorf("%s rows = %d, want %d", tt.table, got, tt.want)
			}
		})
	}
}

// TestUsageStoredOncePerRequest covers the case where three log records share
// one request ID and each repeats the identical usage block. Only one row may
// land, no matter how many records arrive or how often the scan re-runs.
func TestUsageStoredOncePerRequest(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	usage := model.RequestUsage{
		RequestID: "req_01REPEATED", SessionID: "s1", Tool: model.ToolClaudeCode,
		Model: "claude-opus-5", Project: "demo", Timestamp: time.Unix(1_700_000_000, 0),
		InputTokens: 2, OutputTokens: 297, CacheReadTokens: 14188, CacheWrite1hTokens: 7222,
	}
	// The same usage arriving three times, as the log actually presents it.
	res, err := st.Insert(ctx, Batch{Usage: []model.RequestUsage{usage, usage, usage}})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if res.UsageInserted != 1 {
		t.Errorf("usage rows inserted = %d, want 1", res.UsageInserted)
	}

	var total int64
	row := st.DB().QueryRowContext(ctx, `
		SELECT COALESCE(SUM(input_tokens + output_tokens + cache_read_tokens +
		                    cache_write_5m_tokens + cache_write_1h_tokens), 0)
		FROM request_usage`)
	if err := row.Scan(&total); err != nil {
		t.Fatalf("scan total: %v", err)
	}
	if want := usage.TotalTokens(); total != want {
		t.Errorf("stored tokens = %d, want %d (counted once, not per record)", total, want)
	}
}

func TestSummarize(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.Insert(ctx, sampleBatch()); err != nil {
		t.Fatalf("insert: %v", err)
	}

	rows, err := st.Summarize(ctx)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("summary rows = %d, want 1", len(rows))
	}

	got := rows[0]
	tests := []struct {
		field string
		got   int64
		want  int64
	}{
		{"sessions", got.Sessions, 1},
		{"requests", got.Requests, 1},
		{"tool calls", got.ToolCall, 2},
		{"input tokens", got.InputTokens, 2},
		{"output tokens", got.OutputTokens, 297},
		{"cache read", got.CacheReadTokens, 14188},
		{"cache write 1h", got.CacheWrite1hTokens, 7222},
		{"total tokens", got.TotalTokens(), 21709},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %d, want %d", tt.field, tt.got, tt.want)
		}
	}
	if got.Tool != model.ToolClaudeCode || got.Project != "demo" {
		t.Errorf("labels = %s/%s, want claude-code/demo", got.Tool, got.Project)
	}
}

func TestSummarizeEmpty(t *testing.T) {
	rows, err := openTestStore(t).Summarize(context.Background())
	if err != nil {
		t.Fatalf("summarize empty: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
}

// sampleBatch mirrors the real shape: three records for one API request, two
// of which carry a tool call.
func sampleBatch() Batch {
	ts := time.Unix(1_700_000_000, 0)
	turn := func(uuid, role string) model.Turn {
		return model.Turn{
			UUID: uuid, RequestID: "req_01SAMPLE", SessionID: "s1",
			Tool: model.ToolClaudeCode, Model: "claude-opus-5", Project: "demo",
			Role: role, Timestamp: ts,
		}
	}
	return Batch{
		Turns: []model.Turn{turn("u1", "assistant"), turn("u2", "assistant"), turn("u3", "assistant")},
		Usage: []model.RequestUsage{{
			RequestID: "req_01SAMPLE", SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: "claude-opus-5", Project: "demo", Timestamp: ts,
			InputTokens: 2, OutputTokens: 297, CacheReadTokens: 14188, CacheWrite1hTokens: 7222,
		}},
		ToolCalls: []model.ToolCall{
			{ID: "toolu_01A", TurnUUID: "u2", Tool: model.ToolClaudeCode, AgentTool: "Read", Timestamp: ts},
			{ID: "toolu_01B", TurnUUID: "u3", Tool: model.ToolClaudeCode, AgentTool: "Bash", Timestamp: ts},
		},
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()

	// A real file, not :memory: — the WAL and busy_timeout pragmas only mean
	// something on disk, and t.TempDir cleans up for us.
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}
