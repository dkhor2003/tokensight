package metrics

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/store"
)

// The budget fixture is anchored in UTC and to an explicit calendar date, not
// to an offset from time.Now(): the periods under test are calendar days and
// weeks in a timezone, so a fixture built from relative offsets would land in
// a different period depending on the hour and zone the test ran in.
//
// budgetNow is a Thursday 14:00 UTC, which puts the day boundary at
// 2026-09-17 00:00 and the week boundary at Monday 2026-09-14 00:00.
//
//	today 10:00       opus-5     1M output  -> $25  in day and week
//	Tuesday 09:00     haiku-4-5  1M output  ->  $5  in week only
//	last Thursday     opus-5     1M output  -> $25  in neither
//	today 11:00       opus-99    500k out   -> unpriced, in day and week
var (
	budgetNow = time.Date(2026, 9, 17, 14, 0, 0, 0, time.UTC)
	utcBudget = budget.Budget{DailyUSD: 50, WeeklyUSD: 100, Loc: time.UTC}
)

const (
	budgetDaySpend  = 25.0 // $25 of a $50 daily budget  -> 0.5
	budgetWeekSpend = 30.0 // $30 of a $100 weekly budget -> 0.3
)

func seededForBudget(t *testing.T, b budget.Budget) *Collector {
	t.Helper()
	st := openTestStore(t)

	usage := func(id, modelID string, ts time.Time, output int64) model.RequestUsage {
		return model.RequestUsage{
			RequestID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: modelID, Project: "demo", Timestamp: ts, OutputTokens: output,
		}
	}
	batch := store.Batch{Usage: []model.RequestUsage{
		usage("r1", "claude-opus-5", time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC), 1_000_000),
		usage("r2", "claude-haiku-4-5", time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC), 1_000_000),
		usage("r3", "claude-opus-5", time.Date(2026, 9, 10, 9, 0, 0, 0, time.UTC), 1_000_000),
		usage("r4", "claude-opus-99", time.Date(2026, 9, 17, 11, 0, 0, 0, time.UTC), 500_000),
	}}
	if _, err := st.Insert(context.Background(), batch); err != nil {
		t.Fatalf("seed: %v", err)
	}

	return NewCollector(st, Options{
		Budget: b,
		Now:    func() time.Time { return budgetNow },
	})
}

func TestBudgetMetrics(t *testing.T) {
	tests := []struct {
		name string
		b    budget.Budget
		want map[string]float64
		// absent lists series that must NOT be exported. An unset period has
		// to produce no series at all: a ratio over a zero budget is +Inf or
		// NaN, which an alert rule reads as a permanent breach.
		absent []string
	}{
		{
			name: "both periods",
			b:    utcBudget,
			want: map[string]float64{
				`tokensight_budget_utilization_ratio{period="daily"}`:  budgetDaySpend / 50,
				`tokensight_budget_utilization_ratio{period="weekly"}`: budgetWeekSpend / 100,
				`tokensight_budget_usd{period="daily"}`:                50,
				`tokensight_budget_usd{period="weekly"}`:               100,
			},
		},
		{
			name: "daily only",
			b:    budget.Budget{DailyUSD: 25, Loc: time.UTC},
			want: map[string]float64{
				// Exactly at budget: the gauge reads 1.0 and the alert rule's
				// >= threshold fires. Spending precisely the budget has used
				// all of it.
				`tokensight_budget_utilization_ratio{period="daily"}`: 1,
				`tokensight_budget_usd{period="daily"}`:               25,
			},
			absent: []string{
				`tokensight_budget_utilization_ratio{period="weekly"}`,
				`tokensight_budget_usd{period="weekly"}`,
			},
		},
		{
			name: "over budget is reported as over, not clamped",
			b:    budget.Budget{DailyUSD: 10, Loc: time.UTC},
			want: map[string]float64{
				`tokensight_budget_utilization_ratio{period="daily"}`: 2.5,
			},
		},
		{
			// No budget configured: the feature is entirely absent from the
			// scrape rather than reporting zeros, which would read as "you
			// have a budget and you are well under it".
			name: "no budget configured exports nothing",
			b:    budget.Budget{Loc: time.UTC},
			absent: []string{
				`tokensight_budget_utilization_ratio{period="daily"}`,
				`tokensight_budget_utilization_ratio{period="weekly"}`,
				`tokensight_budget_usd{period="daily"}`,
				`tokensight_budget_usd{period="weekly"}`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := gather(t, seededForBudget(t, tt.b))

			for series, want := range tt.want {
				v, ok := got[series]
				if !ok {
					t.Fatalf("missing series %s; got:\n%s", series, dumpKeys(got))
				}
				if math.Abs(v-want) > costEpsilon {
					t.Errorf("%s = %v, want %v", series, v, want)
				}
			}
			for _, series := range tt.absent {
				if v, ok := got[series]; ok {
					t.Errorf("%s = %v, want no series at all", series, v)
				}
			}
		})
	}
}

// TestBudgetRatioMatchesReportedSpend checks the gauge against the same
// number the CLI prints, computed by the same store call `report` makes.
//
// The two are meant to be one quantity: the CLI line exists so a user can
// verify the guardrail before letting Alertmanager page them on it, and that
// only works if it cannot drift from the gauge.
func TestBudgetRatioMatchesReportedSpend(t *testing.T) {
	c := seededForBudget(t, utcBudget)
	got := gather(t, c)

	statuses, err := c.st.BudgetStatus(context.Background(), utcBudget, budgetNow)
	if err != nil {
		t.Fatalf("BudgetStatus: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("got %d statuses, want 2", len(statuses))
	}

	for _, s := range statuses {
		series := `tokensight_budget_utilization_ratio{period="` + string(s.Period) + `"}`
		if math.Abs(got[series]-s.Ratio()) > costEpsilon {
			t.Errorf("%s: gauge %v, report %v", s.Period, got[series], s.Ratio())
		}
		if s.UnpricedRequests == 0 {
			t.Errorf("%s: fixture should carry an unpriced request, so that the "+
				"understatement the ratio inherits is covered", s.Period)
		}
	}
}
