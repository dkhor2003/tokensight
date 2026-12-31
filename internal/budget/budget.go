// Package budget defines the spending limit and the calendar periods it is
// measured over.
//
// Deliberately free of SQLite and of Prometheus: the period boundaries are
// read by `report`, by the /metrics collector and (through the alert rules)
// by Alertmanager, and all three have to agree on when "today" started. A
// gauge and an alert that disagree about the boundary is the exact failure
// this milestone exists to prevent, so the boundary is computed in one place.
//
// Cost is never stored (see internal/pricing), so period-to-date spend is
// recomputed from request_usage every time it is asked for. Correcting a
// stale rate therefore corrects the budget ratio retroactively, with no
// backfill and no stored number to migrate.
package budget

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

// Period is the `period` label value on tokensight_budget_utilization_ratio.
// Closed set — it is a metric label, so it can never carry anything derived
// from input.
type Period string

const (
	Daily  Period = "daily"
	Weekly Period = "weekly"
)

// Periods is every period, in the order metrics and reports emit them.
func Periods() []Period { return []Period{Daily, Weekly} }

// Budget is the configured spending limit, in USD per calendar period.
//
// Zero means "not configured", not "a budget of $0". The distinction matters
// downstream: an unset period emits no series at all, because a ratio of
// spend/0 is either +Inf or NaN and both would be read by an alert rule as a
// permanent breach.
type Budget struct {
	DailyUSD  float64
	WeeklyUSD float64

	// Loc is the timezone whose midnight starts a period. Nil means
	// time.Local, which is what the user means by "today" — `watch` runs on
	// the host precisely so it can see the host's logs and the host's clock.
	// Overridable for tests, which must not depend on where they run.
	Loc *time.Location
}

// Limit returns the configured limit for a period, or 0 when it is unset.
func (b Budget) Limit(p Period) float64 {
	switch p {
	case Daily:
		return b.DailyUSD
	case Weekly:
		return b.WeeklyUSD
	default:
		return 0
	}
}

// IsSet reports whether this period has a usable limit.
func (b Budget) IsSet(p Period) bool { return b.Limit(p) > 0 }

// Configured reports whether any period has a limit. When false, nothing
// queries the database for period spend and no budget series is exported.
func (b Budget) Configured() bool {
	for _, p := range Periods() {
		if b.IsSet(p) {
			return true
		}
	}
	return false
}

func (b Budget) location() *time.Location {
	if b.Loc == nil {
		return time.Local
	}
	return b.Loc
}

// Start returns the instant the current period began, as of now.
//
// Calendar boundaries in local time, not a rolling window: "my daily budget
// is $20" means midnight to midnight, and a period that resets is a period
// whose alert resolves on its own instead of staying lit for 24 hours after
// one expensive afternoon. The cost of that choice is a gauge that sawtooths,
// and a spike at 23:55 landing in a different period from one at 00:05.
//
// The week starts Monday. time.Weekday counts from Sunday, so the shift below
// re-bases it; an ISO-style Monday start is what a working week means to the
// person reading the dashboard.
//
// DST: time.Date normalizes a wall-clock midnight that does not exist (a
// spring-forward zone that skips 00:00) to the following valid instant, so a
// period is never anchored to a time that never happened. It also means a
// day is 23 or 25 hours twice a year, which is correct — the budget is for
// the calendar day, not for 86400 seconds.
func (b Budget) Start(p Period, now time.Time) time.Time {
	loc := b.location()
	t := now.In(loc)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)

	if p == Weekly {
		daysSinceMonday := (int(day.Weekday()) + 6) % 7
		return day.AddDate(0, 0, -daysSinceMonday)
	}
	return day
}

// Status is period-to-date spend against the limit, as of one instant.
type Status struct {
	Period   Period
	Start    time.Time
	LimitUSD float64

	// SpentUSD is an estimate at published API rates, and EXCLUDES requests
	// whose model has no rate in internal/pricing. A nonzero
	// UnpricedRequests means the ratio below is low — which is why the
	// dashboard carries tokensight_unpriced_turns_total next to the gauge
	// rather than leaving the reader to assume the guardrail is complete.
	SpentUSD         float64
	UnpricedRequests int64
}

// Ratio is spend over limit — the value of
// tokensight_budget_utilization_ratio.
//
// Not clamped at 1: going 40% over budget and going 400% over are different
// facts, and the gauge should be able to say which. An unset limit returns 0
// rather than dividing, but callers should not be emitting a series for a
// period they never configured.
func (s Status) Ratio() float64 {
	if s.LimitUSD <= 0 {
		return 0
	}
	return s.SpentUSD / s.LimitUSD
}

// ParseUSD reads a budget amount from a flag or environment variable.
//
// An empty string is "unset" and yields 0. Everything else must be a finite,
// non-negative number: a typo'd budget that silently parsed as "no budget"
// would leave the guardrail disabled while the user believed it was armed,
// which is worse than refusing to start.
func ParseUSD(s string) (float64, error) {
	if s == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %q as a USD amount: %w", s, err)
	}
	if err := CheckUSD(v); err != nil {
		return 0, fmt.Errorf("parse %q as a USD amount: %w", s, err)
	}
	return v, nil
}

// CheckUSD rejects amounts that would silently disarm the budget. Flags need it
// too: they are parsed by the flag library, which accepts "NaN".
func CheckUSD(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("not a finite number")
	}
	if v < 0 {
		return errors.New("must not be negative")
	}
	return nil
}
