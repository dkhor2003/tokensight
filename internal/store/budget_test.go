package store

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
)

// TestUsageSinceWindow covers the boundary semantics the budget gauge depends
// on: the window includes its own start instant, so the first request after
// midnight counts toward today rather than falling into a gap between periods.
func TestUsageSinceWindow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	base := time.Unix(1_700_000_000, 0).UTC()
	usage := func(id string, ts time.Time, output int64) model.RequestUsage {
		return model.RequestUsage{
			RequestID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: "claude-haiku-4-5", Project: "demo", Timestamp: ts,
			OutputTokens: output,
		}
	}
	if _, err := st.Insert(ctx, Batch{Usage: []model.RequestUsage{
		usage("before", base.Add(-time.Second), 100),
		usage("exactly_at", base, 200),
		usage("after", base.Add(time.Second), 400),
	}}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	tests := []struct {
		name  string
		since time.Time
		want  int64
	}{
		{"start is inclusive", base, 600},
		{"one second earlier takes everything", base.Add(-time.Second), 700},
		{"one second later drops the boundary row", base.Add(time.Second), 400},
		{"a window with no rows returns none", base.Add(time.Hour), 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var total int64
			err := st.View(ctx, func(snap *Snapshot) error {
				u, err := snap.UsageSince(ctx, tt.since)
				total = u.Tokens.Output
				return err
			})
			if err != nil {
				t.Fatalf("usage since: %v", err)
			}
			if total != tt.want {
				t.Errorf("output tokens since %v = %d, want %d", tt.since, total, tt.want)
			}
		})
	}
}

// TestUsageSincePricesEachRate: requests that differ in model, speed, region or
// prompt length must be priced apart, not summed and priced at one rate.
func TestUsageSincePricesEachRate(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	base := time.Unix(1_700_000_000, 0).UTC()
	req := func(id, modelID, speed, geo string, in, out int64) model.RequestUsage {
		return model.RequestUsage{RequestID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: modelID, Project: "demo", Timestamp: base,
			Speed: speed, InferenceGeo: geo, InputTokens: in, OutputTokens: out}
	}
	if _, err := st.Insert(ctx, Batch{Usage: []model.RequestUsage{
		req("a", "claude-opus-5-6", "standard", "global", 0, 1_000_000), // $20
		req("b", "claude-opus-5-6", "fast", "global", 0, 1_000_000),     // $40
		req("c", "claude-opus-5-6", "", "us", 0, 1_000_000),             // $22
		req("d", "claude-haiku-5-5", "", "", 100_000, 1_000_000),        // $0.51, at the threshold
		req("e", "claude-haiku-5-5", "", "", 200_000, 1_000_000),        // $2.60, over it
		req("f", "claude-haiku-5-5", "fast", "", 0, 1_000_000),          // no published fast rate
	}}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	var got Usage
	if err := st.View(ctx, func(snap *Snapshot) (err error) {
		got, err = snap.UsageSince(ctx, base)
		return err
	}); err != nil {
		t.Fatalf("usage since: %v", err)
	}
	if want := 20 + 40 + 22 + 0.51 + 2.60; math.Abs(got.CostUSD-want) > costEpsilon {
		t.Errorf("cost = %v, want %v", got.CostUSD, want)
	}
	if got.UnpricedRequests != 1 {
		t.Errorf("unpriced = %d, want 1", got.UnpricedRequests)
	}
}

// TestUsageSinceSeeksTheTimestampIndex is the cost-of-growth guard for the
// budget gauge. /metrics is scraped every 15 seconds forever, and this is the
// one scrape query whose filter is a bare timestamp, so the difference between
// a range seek and a scan of every row is the difference between a scrape that
// costs the same next year and one that does not.
//
// Measured on a synthetic 400k-row table, a one-day window: 1.5ms for the seek
// below, 100ms for the plan SQLite picks on its own. Both numbers are per
// query, and a scrape with both budgets configured runs two.
//
// The plan is pinned rather than merely checked for "an index", because the
// wrong plan here also uses an index — idx_usage_model, scanned end to end.
// Any of three edits breaks the seek: dropping idx_usage_ts, narrowing it so it
// stops covering the summed columns, or removing the unary plus from
// `GROUP BY +model`. None of them would fail any other test in this package.
func TestUsageSinceSeeksTheTimestampIndex(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	rows, err := st.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+usageSinceQuery, 0)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()

	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate plan: %v", err)
	}

	joined := strings.Join(plan, "\n  ")
	// SEARCH means a seek into a range. SCAN means every row — which is what
	// this test exists to catch, index or no index.
	if !strings.Contains(joined, "SEARCH") || !strings.Contains(joined, "idx_usage_ts") {
		t.Errorf("budget window does not seek idx_usage_ts; plan was:\n  %s\n\n"+
			"every scrape would then read all of request_usage rather than the "+
			"current period. Check the covering index in migrate.go and the "+
			"unary plus in GROUP BY +model.", joined)
	}
	if strings.Contains(joined, "idx_usage_model") {
		t.Errorf("planner fell back to idx_usage_model (a full index scan); plan was:\n  %s", joined)
	}
}
