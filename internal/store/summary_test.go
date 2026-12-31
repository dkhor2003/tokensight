package store

import (
	"context"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
)

// TestSummarizeGroupings runs one session that spans two local days and two
// models, the case where adding rows up would double-count it.
func TestSummarizeGroupings(t *testing.T) {
	// A zone whose midnight is not UTC's, on both sides of a DST change.
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no timezone data: %v", err)
	}
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })

	ctx := context.Background()
	st := openTestStore(t)
	day1 := time.Date(2026, 3, 7, 23, 30, 0, 0, loc) // standard time
	day2 := time.Date(2026, 3, 8, 23, 30, 0, 0, loc) // daylight time

	var b Batch
	for i, r := range []struct {
		model string
		ts    time.Time
	}{{"claude-opus-5", day1}, {"claude-haiku-4-5", day2}} {
		id := string(rune('a' + i))
		b.Turns = append(b.Turns, model.Turn{UUID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: r.model, Project: "demo", Role: "assistant", Timestamp: r.ts})
		b.Usage = append(b.Usage, model.RequestUsage{RequestID: id, SessionID: "s1",
			Tool: model.ToolClaudeCode, Model: r.model, Project: "demo", Timestamp: r.ts, OutputTokens: 10})
		b.ToolCalls = append(b.ToolCalls, model.ToolCall{ID: id, TurnUUID: id,
			Tool: model.ToolClaudeCode, AgentTool: "Bash", Timestamp: r.ts})
	}
	if _, err := st.Insert(ctx, b); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		opts SummaryOptions
		want []string // row keys
	}{
		{"project is the default", SummaryOptions{}, []string{"demo"}},
		{"model", SummaryOptions{By: ByModel}, []string{"claude-haiku-4-5", "claude-opus-5"}},
		{"day is a local calendar day", SummaryOptions{By: ByDay}, []string{"2026-03-07", "2026-03-08"}},
		{"session", SummaryOptions{By: BySession}, []string{"demo/s1"}},
		{"since drops earlier requests", SummaryOptions{By: ByModel, Since: day2}, []string{"claude-haiku-4-5"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sum, err := st.Summarize(ctx, tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(sum.Rows) != len(tt.want) {
				t.Fatalf("rows = %+v, want keys %v", sum.Rows, tt.want)
			}
			var requests, calls int64
			for i, r := range sum.Rows {
				if r.Key != tt.want[i] || r.Sessions != 1 {
					t.Errorf("row %d = %s with %d sessions, want %s with 1", i, r.Key, r.Sessions, tt.want[i])
				}
				requests += r.Requests
				calls += r.ToolCalls
			}
			if sum.Total.Sessions != 1 {
				t.Errorf("total sessions = %d, want 1", sum.Total.Sessions)
			}
			if sum.Total.Requests != requests || sum.Total.ToolCalls != calls {
				t.Errorf("total = %+v, want the sum of the rows", sum.Total)
			}
		})
	}

	if _, err := st.Summarize(ctx, SummaryOptions{By: "tool; DROP TABLE turns"}); err == nil {
		t.Error("an unknown grouping was accepted")
	}
}
