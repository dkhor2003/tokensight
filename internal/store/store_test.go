package store

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
)

// costEpsilon is the tolerance for dollar comparisons. Rates like 6.25 and
// 0.50 are not exact in binary and cost is an estimate, so bit equality would
// be testing float64 rather than this package.
const costEpsilon = 1e-9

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

	sum, err := st.Summarize(ctx, SummaryOptions{})
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(sum.Rows) != 1 {
		t.Fatalf("summary rows = %d, want 1", len(sum.Rows))
	}
	if len(sum.Unpriced) != 0 {
		t.Errorf("unpriced = %+v, want none (claude-opus-5 is in the table)", sum.Unpriced)
	}

	got := sum.Rows[0]
	tests := []struct {
		field string
		got   int64
		want  int64
	}{
		{"sessions", got.Sessions, 1},
		{"requests", got.Requests, 1},
		{"tool calls", got.ToolCalls, 2},
		{"input tokens", got.Tokens.Input, 2},
		{"output tokens", got.Tokens.Output, 297},
		{"cache read", got.Tokens.CacheRead, 14188},
		{"cache write 1h", got.Tokens.CacheWrite1h, 7222},
		{"total tokens", got.TotalTokens(), 21709},
		{"unpriced requests", got.UnpricedRequests, 0},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %d, want %d", tt.field, tt.got, tt.want)
		}
	}
	if got.Tool != model.ToolClaudeCode || got.Key != "demo" {
		t.Errorf("labels = %s/%s, want claude-code/demo", got.Tool, got.Key)
	}

	// Opus 5: $5/$25 in and out, $0.50 cache read, $10 1h cache write.
	wantCost := (2*5.0 + 297*25.0 + 14188*0.50 + 7222*10.0) / 1e6
	if math.Abs(got.CostUSD-wantCost) > costEpsilon {
		t.Errorf("cost = %v, want %v", got.CostUSD, wantCost)
	}
}

// TestSummarizeCostIsRecomputedNotStored is the guarantee that makes deriving
// cost at read time worth it: nothing in SQLite holds a dollar figure, so a
// corrected rate takes effect without a backfill.
func TestSummarizeCostIsRecomputedNotStored(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.Insert(ctx, sampleBatch()); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// Close the rows before touching the store again: Open pins the pool to a
	// single connection, so an open result set holds the only one and any
	// further query blocks until it is released rather than failing.
	names := func() []string {
		rows, err := st.DB().QueryContext(ctx, `SELECT * FROM request_usage LIMIT 0`)
		if err != nil {
			t.Fatalf("describe request_usage: %v", err)
		}
		defer rows.Close()
		names, err := rows.Columns()
		if err != nil {
			t.Fatalf("columns: %v", err)
		}
		return names
	}()

	if len(names) == 0 {
		t.Fatal("request_usage reported no columns")
	}
	for _, n := range names {
		if strings.Contains(n, "cost") || strings.Contains(n, "usd") {
			t.Errorf("request_usage has a persisted cost column %q; "+
				"ON CONFLICT DO NOTHING would freeze a stale rate into it", n)
		}
	}

	// Two calls over unchanged rows must agree, since both recompute from the
	// same table and the same static rates.
	first, err := st.Summarize(ctx, SummaryOptions{})
	if err != nil {
		t.Fatalf("first summarize: %v", err)
	}
	second, err := st.Summarize(ctx, SummaryOptions{})
	if err != nil {
		t.Fatalf("second summarize: %v", err)
	}
	if first.Total.CostUSD != second.Total.CostUSD {
		t.Errorf("cost changed between calls: %v then %v",
			first.Total.CostUSD, second.Total.CostUSD)
	}
}

// TestSummarizeUnpricedModel covers the milestone requirement directly: an
// unknown model ID must not fail, must not be priced as free, and must be
// named so the undercount is visible.
func TestSummarizeUnpricedModel(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	ts := time.Unix(1_700_000_000, 0)
	priced := model.RequestUsage{
		RequestID: "req_priced", SessionID: "s1", Tool: model.ToolClaudeCode,
		Model: "claude-opus-5", Project: "demo", Timestamp: ts,
		OutputTokens: 1_000_000,
	}
	unknown := model.RequestUsage{
		RequestID: "req_unknown", SessionID: "s1", Tool: model.ToolClaudeCode,
		Model: "claude-opus-99", Project: "demo", Timestamp: ts,
		OutputTokens: 500_000,
	}
	noModel := model.RequestUsage{
		RequestID: "req_nomodel", SessionID: "s1", Tool: model.ToolClaudeCode,
		Model: "", Project: "demo", Timestamp: ts,
		OutputTokens: 250_000,
	}
	if _, err := st.Insert(ctx, Batch{
		Usage: []model.RequestUsage{priced, unknown, noModel},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	sum, err := st.Summarize(ctx, SummaryOptions{})
	if err != nil {
		t.Fatalf("summarize must not fail on an unknown model: %v", err)
	}
	if len(sum.Rows) != 1 {
		t.Fatalf("summary rows = %d, want 1", len(sum.Rows))
	}
	got := sum.Rows[0]

	// Tokens are ground truth and include every request regardless of price.
	if want := int64(1_750_000); got.TotalTokens() != want {
		t.Errorf("total tokens = %d, want %d", got.TotalTokens(), want)
	}
	// Cost counts only the priced request: 1M output tokens at $25/MTok.
	if math.Abs(got.CostUSD-25.0) > costEpsilon {
		t.Errorf("cost = %v, want 25 (unpriced requests excluded, not zero-rated)", got.CostUSD)
	}
	if got.UnpricedRequests != 2 {
		t.Errorf("unpriced requests = %d, want 2", got.UnpricedRequests)
	}

	wantUnpriced := map[string]int64{"claude-opus-99": 1, "": 1}
	if len(sum.Unpriced) != len(wantUnpriced) {
		t.Fatalf("unpriced models = %+v, want %d entries", sum.Unpriced, len(wantUnpriced))
	}
	for _, m := range sum.Unpriced {
		want, ok := wantUnpriced[m.Model]
		if !ok {
			t.Errorf("unexpected unpriced model %q", m.Model)
			continue
		}
		if m.Requests != want {
			t.Errorf("unpriced %q requests = %d, want %d", m.Model, m.Requests, want)
		}
	}
}

// TestUsageByModelSplitsByModel guards the grain the metrics collector reads:
// two models in one project must stay two rows, since cost depends on which.
func TestUsageByModelSplitsByModel(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	ts := time.Unix(1_700_000_000, 0)
	usage := func(id, modelID string, out int64) model.RequestUsage {
		return model.RequestUsage{
			RequestID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: modelID, Project: "demo", Timestamp: ts, OutputTokens: out,
		}
	}
	if _, err := st.Insert(ctx, Batch{Usage: []model.RequestUsage{
		usage("r1", "claude-opus-5", 1_000_000),
		usage("r2", "claude-haiku-4-5", 1_000_000),
		usage("r3", "claude-haiku-4-5", 1_000_000),
	}}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	rows, err := st.UsageByModel(ctx)
	if err != nil {
		t.Fatalf("usage by model: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (one per model)", len(rows))
	}

	// ORDER BY tool, model, project — haiku sorts before opus.
	if rows[0].Model != "claude-haiku-4-5" || rows[0].Requests != 2 {
		t.Errorf("row 0 = %s/%d requests, want claude-haiku-4-5/2", rows[0].Model, rows[0].Requests)
	}
	if rows[1].Model != "claude-opus-5" || rows[1].Requests != 1 {
		t.Errorf("row 1 = %s/%d requests, want claude-opus-5/1", rows[1].Model, rows[1].Requests)
	}

	// 2M Haiku output at $5/MTok plus 1M Opus output at $25/MTok. Blending
	// the two models into one row would have priced all 3M tokens at a single
	// rate — $15 at Haiku's, $75 at Opus's, neither of them right.
	sum, err := st.Summarize(ctx, SummaryOptions{})
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if want := 2*5.0 + 1*25.0; math.Abs(sum.Total.CostUSD-want) > costEpsilon {
		t.Errorf("total cost = %v, want %v", sum.Total.CostUSD, want)
	}
}

func TestSummarizeEmpty(t *testing.T) {
	sum, err := openTestStore(t).Summarize(context.Background(), SummaryOptions{})
	if err != nil {
		t.Fatalf("summarize empty: %v", err)
	}
	if len(sum.Rows) != 0 {
		t.Errorf("rows = %d, want 0", len(sum.Rows))
	}
	if len(sum.Unpriced) != 0 {
		t.Errorf("unpriced = %d, want 0", len(sum.Unpriced))
	}
	if sum.Total.CostUSD != 0 {
		t.Errorf("cost = %v, want 0", sum.Total.CostUSD)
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
