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

// TestUsageInPeriodsDailyIsSubsetOfWeekly guards the assumption that lets one
// range scan serve both windows. Daily totals that were not a subset of the
// weekly ones would let the two gauges contradict each other — the daily one
// reading over budget while the weekly one, which contains it, read lower.
func TestUsageInPeriodsDailyIsSubsetOfWeekly(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if _, err := st.Insert(ctx, budgetFixture()); err != nil {
		t.Fatalf("insert: %v", err)
	}

	dayStart := utcBudget.Start(budget.Daily, budgetNow)
	weekStart := utcBudget.Start(budget.Weekly, budgetNow)

	err := st.View(ctx, func(snap *Snapshot) error {
		rows, err := snap.UsageInPeriods(ctx, dayStart, weekStart)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			t.Fatal("no rows in the current week")
		}
		for _, r := range rows {
			if r.DailyRequests > r.WeeklyRequests {
				t.Errorf("model %q: %d daily requests exceeds %d weekly",
					r.Model, r.DailyRequests, r.WeeklyRequests)
			}
			if r.Daily.Output > r.Weekly.Output {
				t.Errorf("model %q: daily output %d exceeds weekly %d",
					r.Model, r.Daily.Output, r.Weekly.Output)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("view: %v", err)
	}
}

// TestBudgetQueryUsesTimeIndex asserts the budget query reads a bounded slice
// of history rather than scanning all of it.
//
// Nothing else in the suite would notice the difference, because the numbers
// come out identical either way — only the per-scrape cost changes, and it
// changes by 35x at 200k requests. The query carries an INDEXED BY hint
// precisely because SQLite does NOT choose this plan on its own: idx_usage_model
// delivers rows pre-sorted for the GROUP BY, so the planner prefers scanning
// every row of history to sorting a week of them.
func TestBudgetQueryUsesTimeIndex(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if _, err := st.Insert(ctx, budgetFixture()); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// The real query text, not a paraphrase: a plan test that explains a
	// simplified query proves nothing about the one that actually runs.
	day := utcBudget.Start(budget.Daily, budgetNow).Unix()
	week := utcBudget.Start(budget.Weekly, budgetNow).Unix()

	var plan string
	rows, err := st.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+usageInPeriodsQuery,
		day, day, day, day, day, day, week)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate plan: %v", err)
	}

	// SEARCH, not SCAN: a SCAN of idx_usage_ts would still touch every row
	// ever stored, which is the thing being guarded against.
	if !strings.Contains(plan, "SEARCH") || !strings.Contains(plan, "idx_usage_ts") {
		t.Errorf("budget query does not range-scan idx_usage_ts; plan was:\n%s", plan)
	}
}
