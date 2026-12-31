package config

import (
	"strings"
	"testing"

	"github.com/dkhor2003/tokensight/internal/budget"
)

func TestBudgetFromEnv(t *testing.T) {
	tests := []struct {
		name       string
		daily      string
		weekly     string
		want       budget.Budget
		wantErrOn  string // substring the error must name, "" when none expected
		expectFail bool
	}{
		{
			name: "unset means no budget",
			want: budget.Budget{},
		},
		{
			name:   "both periods",
			daily:  "20",
			weekly: "100.50",
			want:   budget.Budget{DailyUSD: 20, WeeklyUSD: 100.50},
		},
		{
			name:  "one period alone is valid",
			daily: "5",
			want:  budget.Budget{DailyUSD: 5},
		},
		{
			// An explicit zero disables the gauge, the same as leaving it
			// unset. There is no budget of $0 — every ratio against it would
			// be +Inf.
			name:  "zero disables",
			daily: "0",
			want:  budget.Budget{},
		},
		{
			// Not a fallback to "no budget". The quiet version of this is the
			// worst failure available here: the user believes they are covered,
			// the series is silently missing, and nothing ever fires.
			name:       "a typo is an error, not a silent no-budget",
			daily:      "20 USD",
			wantErrOn:  EnvDailyBudget,
			expectFail: true,
		},
		{
			name:       "negative is an error",
			weekly:     "-1",
			wantErrOn:  EnvWeeklyBudget,
			expectFail: true,
		},
		{
			// ParseFloat accepts "NaN", and NaN < 0 is false.
			name:       "NaN is an error, not a budget that never alerts",
			daily:      "NaN",
			wantErrOn:  EnvDailyBudget,
			expectFail: true,
		},
		{
			name:       "infinity is an error",
			weekly:     "Inf",
			wantErrOn:  EnvWeeklyBudget,
			expectFail: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvDailyBudget, tt.daily)
			t.Setenv(EnvWeeklyBudget, tt.weekly)

			cfg, err := Load()
			if tt.expectFail {
				if err == nil {
					t.Fatalf("Load succeeded, want an error naming %s", tt.wantErrOn)
				}
				if !strings.Contains(err.Error(), tt.wantErrOn) {
					t.Errorf("error %q does not name the offending variable %s", err, tt.wantErrOn)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Budget != tt.want {
				t.Errorf("budget = %+v, want %+v", cfg.Budget, tt.want)
			}
		})
	}
}
