package budget

import (
	"testing"
	"time"
)

// mustLoad keeps the table below readable. A zone missing from the test
// machine's tzdata is a skip, not a failure: the boundary logic is what is
// under test, not the presence of a zoneinfo database.
func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("load %s: %v", name, err)
	}
	return loc
}

func TestStart(t *testing.T) {
	utc := time.UTC

	tests := []struct {
		name   string
		zone   string // "" means UTC
		period Period
		now    time.Time
		want   time.Time
	}{
		{
			name:   "daily truncates to local midnight",
			period: Daily,
			now:    time.Date(2026, 9, 17, 14, 32, 9, 0, utc),
			want:   time.Date(2026, 9, 17, 0, 0, 0, 0, utc),
		},
		{
			name:   "daily at midnight is already the boundary",
			period: Daily,
			now:    time.Date(2026, 9, 17, 0, 0, 0, 0, utc),
			want:   time.Date(2026, 9, 17, 0, 0, 0, 0, utc),
		},
		{
			name:   "weekly on a Thursday walks back to Monday",
			period: Weekly,
			now:    time.Date(2026, 9, 17, 14, 32, 9, 0, utc), // Thursday
			want:   time.Date(2026, 9, 14, 0, 0, 0, 0, utc),
		},
		{
			// The case a Sunday-start week gets wrong: Go's Weekday puts
			// Sunday at 0, so an unshifted truncation would jump forward a day
			// and report a week that has not started yet.
			name:   "weekly on a Sunday walks back six days",
			period: Weekly,
			now:    time.Date(2026, 9, 20, 23, 59, 59, 0, utc), // Sunday
			want:   time.Date(2026, 9, 14, 0, 0, 0, 0, utc),
		},
		{
			name:   "weekly on a Monday is that Monday",
			period: Weekly,
			now:    time.Date(2026, 9, 14, 8, 0, 0, 0, utc), // Monday
			want:   time.Date(2026, 9, 14, 0, 0, 0, 0, utc),
		},
		{
			// The period is the calendar day, not 86400 seconds: a
			// spring-forward day is 23 hours long and still starts at
			// midnight.
			name:   "daily across a spring-forward boundary",
			zone:   "America/New_York",
			period: Daily,
			now:    time.Date(2026, 3, 8, 12, 0, 0, 0, utc), // 07:00 EST -> EDT day
		},
		{
			name:   "weekly in a zone far from UTC",
			zone:   "Pacific/Auckland",
			period: Weekly,
			now:    time.Date(2026, 9, 20, 11, 0, 0, 0, utc), // Sunday 23:00 NZST
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc := utc
			if tt.zone != "" {
				loc = mustLoad(t, tt.zone)
			}
			b := Budget{Loc: loc}
			got := b.Start(tt.period, tt.now)

			if !tt.want.IsZero() && !got.Equal(tt.want) {
				t.Errorf("Start(%s) = %s, want %s", tt.period, got, tt.want)
			}

			// Invariants that hold in every zone, which is what makes the two
			// tzdata cases above assertable without hardcoding an offset.
			if got.After(tt.now) {
				t.Errorf("Start(%s) = %s is after now %s", tt.period, got, tt.now)
			}
			local := got.In(loc)
			if h, m, s := local.Clock(); h != 0 || m != 0 || s != 0 {
				// Only a zone that skips midnight outright may land off zero,
				// and none of the fixtures above does.
				t.Errorf("Start(%s) local clock = %02d:%02d:%02d, want midnight", tt.period, h, m, s)
			}
			if tt.period == Weekly && local.Weekday() != time.Monday {
				t.Errorf("Start(weekly) = %s, want a Monday", local)
			}
		})
	}
}

// TestStartWeeklyPrecedesDaily is the invariant the store query depends on:
// the weekly window contains the daily one, so one range scan from the start
// of the week can serve both. If this ever fails, the daily totals stop being
// a subset of the weekly ones and the two gauges start contradicting.
func TestStartWeeklyPrecedesDaily(t *testing.T) {
	b := Budget{Loc: time.UTC}
	for d := 0; d < 400; d++ {
		now := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC).AddDate(0, 0, d)
		day, week := b.Start(Daily, now), b.Start(Weekly, now)
		if week.After(day) {
			t.Fatalf("on %s: weekly start %s is after daily start %s", now, week, day)
		}
		if now.Sub(week) > 7*24*time.Hour {
			t.Fatalf("on %s: weekly start %s is more than a week back", now, week)
		}
	}
}

func TestParseUSD(t *testing.T) {
	tests := []struct {
		in      string
		want    float64
		wantErr bool
	}{
		{in: "", want: 0},
		{in: "20", want: 20},
		{in: "12.50", want: 12.5},
		{in: "0", want: 0},
		// A typo must fail loudly. Parsing to zero would disarm the guardrail
		// while the user believed it was set, and an unset budget exports no
		// series — so the mistake would be invisible on the dashboard.
		{in: "20 USD", wantErr: true},
		{in: "$20", wantErr: true},
		{in: "-5", wantErr: true},
		{in: "NaN", wantErr: true},
		{in: "Inf", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseUSD(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseUSD(%q) = %v, want error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseUSD(%q): %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("ParseUSD(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestConfiguredAndRatio(t *testing.T) {
	tests := []struct {
		name           string
		b              Budget
		wantConfigured bool
		wantDailySet   bool
	}{
		{name: "zero value is unconfigured", b: Budget{}},
		{name: "daily only", b: Budget{DailyUSD: 20}, wantConfigured: true, wantDailySet: true},
		{name: "weekly only", b: Budget{WeeklyUSD: 100}, wantConfigured: true},
		{name: "both", b: Budget{DailyUSD: 20, WeeklyUSD: 100}, wantConfigured: true, wantDailySet: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.b.Configured(); got != tt.wantConfigured {
				t.Errorf("Configured() = %v, want %v", got, tt.wantConfigured)
			}
			if got := tt.b.IsSet(Daily); got != tt.wantDailySet {
				t.Errorf("IsSet(daily) = %v, want %v", got, tt.wantDailySet)
			}
		})
	}

	// An unset limit must not divide: +Inf or NaN would read as a permanent
	// breach to an alert rule, and Prometheus drops NaN series outright.
	if got := (Status{SpentUSD: 5}).Ratio(); got != 0 {
		t.Errorf("Ratio() with no limit = %v, want 0", got)
	}
	// Not clamped: 140% and 400% over are different facts.
	if got := (Status{SpentUSD: 28, LimitUSD: 20}).Ratio(); got != 1.4 {
		t.Errorf("Ratio() = %v, want 1.4", got)
	}
}
