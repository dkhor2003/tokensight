package metrics

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/store"
)

// The budget gauge is read against the same fixture as the rest of the
// collector. fixedNow is 2023-11-14 22:13:20 UTC, a Tuesday, and every priced
// request in the fixture lands within the hour before it — $18 of opus plus $5
// of haiku, with the $0 of unpriced opus-99 excluded exactly as it is from
// estimated_cost_usd_total.
const (
	fixtureSpend = 23.0

	budgetKeyDaily  = `tokensight_budget_utilization_ratio{period="daily"}`
	budgetKeyWeekly = `tokensight_budget_utilization_ratio{period="weekly"}`
)

func TestBudgetUtilization(t *testing.T) {
	tests := []struct {
		name   string
		budget config.Budget
		want   map[string]float64
		absent []string
	}{
		{
			name:   "both periods configured",
			budget: config.Budget{DailyUSD: 46, WeeklyUSD: 92},
			// Every fixture request is inside both windows, so the two ratios
			// differ only by their denominator.
			want: map[string]float64{
				budgetKeyDaily:  fixtureSpend / 46,
				budgetKeyWeekly: fixtureSpend / 92,
			},
		},
		{
			name:   "only daily configured",
			budget: config.Budget{DailyUSD: 23},
			want:   map[string]float64{budgetKeyDaily: 1},
			absent: []string{budgetKeyWeekly},
		},
		{
			name:   "only weekly configured",
			budget: config.Budget{WeeklyUSD: 10},
			// Over budget reads above 1 rather than clamping: an alert wants to
			// know by how much, and clamping would make 100% and 300% the same
			// number on the dashboard.
			want:   map[string]float64{budgetKeyWeekly: 2.3},
			absent: []string{budgetKeyDaily},
		},
		{
			name: "no budget exports no series",
			// Not zero. A zero ratio asserts the user is comfortably under a
			// limit they never set, which is the one reading that is certainly
			// wrong; absent lets Grafana say "no budget set" and gives the
			// alert nothing to fire on.
			budget: config.Budget{},
			absent: []string{budgetKeyDaily, budgetKeyWeekly},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// UTC, not the machine's zone: the fixture's timestamps are fixed,
			// so a test that ran in the user's local calendar would pass or
			// fail depending on where it was run and what hour it was run at.
			got := gather(t, seededWith(t, Options{Budget: tt.budget, Location: time.UTC}))

			for key, want := range tt.want {
				v, ok := got[key]
				if !ok {
					t.Fatalf("no such series:\n  %s\nhave:\n%s", key, dumpKeys(got))
				}
				if math.Abs(v-want) > costEpsilon {
					t.Errorf("%s = %v, want %v", key, v, want)
				}
			}
			for _, key := range tt.absent {
				if v, ok := got[key]; ok {
					t.Errorf("%s = %v, want no series at all", key, v)
				}
			}
		})
	}
}

// TestBudgetCountsOnlyTheCurrentPeriod is the property that makes the gauge a
// budget rather than a lifetime total: spend from before the period boundary
// does not count against it, and the daily ratio drops back to zero at
// midnight even though estimated_cost_usd_total never does.
func TestBudgetCountsOnlyTheCurrentPeriod(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// fixedNow is Tuesday 22:13 UTC, so local midnight is 22h13m back and the
	// week began at Monday 00:00, 46h13m back.
	usage := func(id string, ts time.Time, output int64) model.RequestUsage {
		return model.RequestUsage{
			RequestID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Model: "claude-haiku-4-5", Project: "demo", Timestamp: ts,
			OutputTokens: output, // haiku at $5/MTok
		}
	}
	dayStart := time.Date(2023, 11, 14, 0, 0, 0, 0, time.UTC)
	weekStart := time.Date(2023, 11, 13, 0, 0, 0, 0, time.UTC)

	batch := store.Batch{Usage: []model.RequestUsage{
		// $1 today, exactly on the daily boundary. The window is inclusive of
		// its start, so the first request of the day is not silently dropped.
		usage("today_boundary", dayStart, 200_000),
		// $2 later today.
		usage("today", fixedNow.Add(-time.Hour), 400_000),
		// $4 yesterday: inside this week, outside today.
		usage("yesterday", weekStart.Add(12*time.Hour), 800_000),
		// $8 ten days ago: outside both windows, but still in the all-time
		// counter.
		usage("last_week", fixedNow.AddDate(0, 0, -10), 1_600_000),
	}}
	if _, err := st.Insert(ctx, batch); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got := gather(t, NewCollector(st, Options{
		Budget:   config.Budget{DailyUSD: 10, WeeklyUSD: 10},
		Location: time.UTC,
		Now:      func() time.Time { return fixedNow },
	}))

	tests := []struct {
		name string
		key  string
		want float64
	}{
		{"daily counts only today, boundary included", budgetKeyDaily, 3.0 / 10},
		{"weekly counts back to Monday", budgetKeyWeekly, 7.0 / 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if v := got[tt.key]; math.Abs(v-tt.want) > costEpsilon {
				t.Errorf("%s = %v, want %v", tt.key, v, tt.want)
			}
		})
	}

	// The all-time counter is unaffected by any of this — $15 in total.
	const costKey = `tokensight_estimated_cost_usd_total{model="claude-haiku-4-5",project="demo",tool="claude-code"}`
	if v := got[costKey]; math.Abs(v-15) > costEpsilon {
		t.Errorf("%s = %v, want 15: the budget window must not narrow the all-time counter", costKey, v)
	}
}

// TestBudgetUndercountsUnpricedModels states the gap explicitly rather than
// leaving it implied. A model with no rate contributes nothing to the ratio,
// so a user whose spend is entirely on an unknown model sees a budget that
// reads 0% while the money is real. That is the same understatement
// estimated_cost_usd_total carries, and tokensight_unpriced_turns_total is how
// both are meant to be caught — which is why the dashboard shows them side by
// side.
func TestBudgetUndercountsUnpricedModels(t *testing.T) {
	got := gather(t, seededWith(t, Options{
		Budget:   config.Budget{DailyUSD: 100},
		Location: time.UTC,
	}))

	if v := got[budgetKeyDaily]; math.Abs(v-fixtureSpend/100) > costEpsilon {
		t.Errorf("%s = %v, want %v (unpriced requests must not be valued)", budgetKeyDaily, v, fixtureSpend/100)
	}
	if _, ok := got[`tokensight_unpriced_turns_total{model="claude-opus-99",tool="claude-code"}`]; !ok {
		t.Error("budget undercounts with no unpriced counter to explain it")
	}
}

func TestPeriodBoundaries(t *testing.T) {
	utc := time.UTC

	tests := []struct {
		name     string
		now      time.Time
		wantDay  time.Time
		wantWeek time.Time
	}{
		{
			name:     "midweek",
			now:      time.Date(2023, 11, 15, 13, 45, 0, 0, utc), // Wednesday
			wantDay:  time.Date(2023, 11, 15, 0, 0, 0, 0, utc),
			wantWeek: time.Date(2023, 11, 13, 0, 0, 0, 0, utc),
		},
		{
			// The case a Sunday=0 weekday index gets wrong: Sunday belongs to
			// the week that is ending, not the one about to start. A weekend
			// spend spike is part of the week whose budget it consumed.
			name:     "sunday belongs to the week that is ending",
			now:      time.Date(2023, 11, 19, 23, 59, 59, 0, utc), // Sunday
			wantDay:  time.Date(2023, 11, 19, 0, 0, 0, 0, utc),
			wantWeek: time.Date(2023, 11, 13, 0, 0, 0, 0, utc),
		},
		{
			name:     "monday midnight is its own boundary",
			now:      time.Date(2023, 11, 13, 0, 0, 0, 0, utc),
			wantDay:  time.Date(2023, 11, 13, 0, 0, 0, 0, utc),
			wantWeek: time.Date(2023, 11, 13, 0, 0, 0, 0, utc),
		},
		{
			// Crossing a month boundary backwards. AddDate handles it; a
			// hand-rolled day subtraction would not.
			name:     "week reaches back into the previous month",
			now:      time.Date(2023, 12, 2, 9, 0, 0, 0, utc), // Saturday
			wantDay:  time.Date(2023, 12, 2, 0, 0, 0, 0, utc),
			wantWeek: time.Date(2023, 11, 27, 0, 0, 0, 0, utc),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := startOfDay(tt.now, utc); !got.Equal(tt.wantDay) {
				t.Errorf("startOfDay = %v, want %v", got, tt.wantDay)
			}
			if got := startOfWeek(tt.now, utc); !got.Equal(tt.wantWeek) {
				t.Errorf("startOfWeek = %v, want %v", got, tt.wantWeek)
			}
		})
	}
}

// TestPeriodBoundariesAcrossDST covers the reason these are calendar periods
// in a location rather than fixed 24h and 168h subtractions: a DST week is 167
// or 169 hours long, and a budget that slid by an hour twice a year would move
// spend between periods for no reason the user could see.
func TestPeriodBoundariesAcrossDST(t *testing.T) {
	// Skipped rather than failed where the zone database is absent — a minimal
	// build container has no /usr/share/zoneinfo, and that is not a bug in
	// this code.
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no zone database available: %v", err)
	}

	// US DST ended at 02:00 local on Sunday 2023-11-05, making that week 169
	// hours long.
	now := time.Date(2023, 11, 8, 10, 0, 0, 0, loc) // Wednesday after the change

	wantDay := time.Date(2023, 11, 8, 0, 0, 0, 0, loc)
	if got := startOfDay(now, loc); !got.Equal(wantDay) {
		t.Errorf("startOfDay = %v, want %v", got, wantDay)
	}

	// Monday 2023-11-06 at local midnight, which is 169 hours before the
	// following Monday rather than 168.
	wantWeek := time.Date(2023, 11, 6, 0, 0, 0, 0, loc)
	got := startOfWeek(now, loc)
	if !got.Equal(wantWeek) {
		t.Errorf("startOfWeek = %v, want %v", got, wantWeek)
	}
	if h, m, s := got.Clock(); h != 0 || m != 0 || s != 0 {
		t.Errorf("week boundary is %02d:%02d:%02d local, want midnight", h, m, s)
	}
}
