package store

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/model"
)

// The budget fixture, anchored in UTC so the period boundaries are the same
// wherever this test runs. `now` is a Thursday afternoon, which puts the daily
// boundary at 2026-09-17 00:00 and the weekly one at Monday 2026-09-14 00:00.
//
//	r1  today 10:00      opus-5     1M output  -> $25   in day, in week
//	r2  Tuesday 09:00    haiku-4-5  1M output  ->  $5   in week only
//	r3  last Thursday    opus-5     1M output  -> $25   in neither
//	r4  today 11:00      opus-99    500k out   -> unpriced, in day and week
//	r5  yesterday 23:59  haiku-4-5  1M output  ->  $5   in week only, and the
//	                                                    row nearest the daily
//	                                                    boundary from below
var (
	budgetNow = time.Date(2026, 9, 17, 14, 0, 0, 0, time.UTC)
	utcBudget = budget.Budget{DailyUSD: 50, WeeklyUSD: 100, Loc: time.UTC}
)

func budgetFixture() Batch {
	usage := func(id, modelID string, ts time.Time, output int64) model.RequestUsage {
		return model.RequestUsage{
			RequestID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: modelID, Project: "demo", Timestamp: ts, OutputTokens: output,
		}
	}
	return Batch{
		Usage: []model.RequestUsage{
			usage("r1", "claude-opus-5", time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC), 1_000_000),
			usage("r2", "claude-haiku-4-5", time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC), 1_000_000),
			usage("r3", "claude-opus-5", time.Date(2026, 9, 10, 9, 0, 0, 0, time.UTC), 1_000_000),
			usage("r4", "claude-opus-99", time.Date(2026, 9, 17, 11, 0, 0, 0, time.UTC), 500_000),
			usage("r5", "claude-haiku-4-5", time.Date(2026, 9, 16, 23, 59, 0, 0, time.UTC), 1_000_000),
		},
	}
}

func TestBudgetStatus(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if _, err := st.Insert(ctx, budgetFixture()); err != nil {
		t.Fatalf("insert: %v", err)
	}

	tests := []struct {
		name         string
		b            budget.Budget
		wantPeriods  []budget.Period
		wantSpent    map[budget.Period]float64
		wantUnpriced map[budget.Period]int64
		wantRatio    map[budget.Period]float64
	}{
		{
			name:        "both periods configured",
			b:           utcBudget,
			wantPeriods: []budget.Period{budget.Daily, budget.Weekly},
			// Daily excludes r5 by one minute and r3 by a week; weekly picks
			// up both haiku rows but still excludes last Thursday.
			wantSpent:    map[budget.Period]float64{budget.Daily: 25, budget.Weekly: 35},
			wantUnpriced: map[budget.Period]int64{budget.Daily: 1, budget.Weekly: 1},
			wantRatio:    map[budget.Period]float64{budget.Daily: 0.5, budget.Weekly: 0.35},
		},
		{
			name:         "only the configured period is returned",
			b:            budget.Budget{WeeklyUSD: 70, Loc: time.UTC},
			wantPeriods:  []budget.Period{budget.Weekly},
			wantSpent:    map[budget.Period]float64{budget.Weekly: 35},
			wantUnpriced: map[budget.Period]int64{budget.Weekly: 1},
			wantRatio:    map[budget.Period]float64{budget.Weekly: 0.5},
		},
		{
			// No budget, no rows, no query. A user who never set a budget
			// pays nothing for the feature on every scrape.
			name:        "unconfigured budget returns nothing",
			b:           budget.Budget{Loc: time.UTC},
			wantPeriods: nil,
		},
		{
			// Over budget is reported as over, never clamped: the gauge has to
			// be able to distinguish 140% from 400%.
			name:         "over budget is not clamped",
			b:            budget.Budget{DailyUSD: 10, Loc: time.UTC},
			wantPeriods:  []budget.Period{budget.Daily},
			wantSpent:    map[budget.Period]float64{budget.Daily: 25},
			wantUnpriced: map[budget.Period]int64{budget.Daily: 1},
			wantRatio:    map[budget.Period]float64{budget.Daily: 2.5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.BudgetStatus(ctx, tt.b, budgetNow)
			if err != nil {
				t.Fatalf("BudgetStatus: %v", err)
			}
			if len(got) != len(tt.wantPeriods) {
				t.Fatalf("got %d periods (%+v), want %d", len(got), got, len(tt.wantPeriods))
			}
			for i, want := range tt.wantPeriods {
				s := got[i]
				if s.Period != want {
					t.Fatalf("period[%d] = %q, want %q", i, s.Period, want)
				}
				if math.Abs(s.SpentUSD-tt.wantSpent[want]) > costEpsilon {
					t.Errorf("%s spent = %v, want %v", want, s.SpentUSD, tt.wantSpent[want])
				}
				if s.UnpricedRequests != tt.wantUnpriced[want] {
					t.Errorf("%s unpriced = %d, want %d", want, s.UnpricedRequests, tt.wantUnpriced[want])
				}
				if math.Abs(s.Ratio()-tt.wantRatio[want]) > costEpsilon {
					t.Errorf("%s ratio = %v, want %v", want, s.Ratio(), tt.wantRatio[want])
				}
				if wantStart := tt.b.Start(want, budgetNow); !s.Start.Equal(wantStart) {
					t.Errorf("%s start = %s, want %s", want, s.Start, wantStart)
				}
			}
		})
	}
}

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
