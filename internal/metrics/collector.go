package metrics

import (
	"context"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/pricing"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/prometheus/client_golang/prometheus"
)

// Collect implements prometheus.Collector.
//
// Every read runs inside ONE store.Snapshot, so every series in a response
// describes the same instant. Without that, a `watch` pass committing between
// two of these steps produces a scrape whose cost totals and per-session cost
// histogram disagree — measured at roughly one request's worth of spend on a
// project being written to at the time. Small, transient, and exactly the kind
// of discrepancy that destroys confidence in a cost dashboard.
//
// The first failure aborts the whole scrape by emitting an invalid metric,
// which makes Gather return an error and promhttp answer 500 — so a database
// problem shows up as up=0 rather than as a scrape that published half the
// contract. Partial results are fine in a scan; in a scrape they are a wrong
// total, because PromQL cannot tell an absent series from one that went to zero.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.opts.Timeout)
	defer cancel()

	now := c.opts.Now()

	err := c.st.View(ctx, func(snap *store.Snapshot) error {
		steps := []func(context.Context, *store.Snapshot, chan<- prometheus.Metric, time.Time) error{
			c.collectUsage,
			c.collectSessionDurations,
			c.collectSessionCosts,
			c.collectTurnTokens,
			c.collectActiveSessions,
			c.collectToolCalls,
			c.collectBudget,
			c.collectHealth,
		}
		for _, step := range steps {
			if err := step(ctx, snap, ch, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		ch <- prometheus.NewInvalidMetric(scrapeErrorDesc, err)
	}
}

// collectUsage emits tokens, cost and the unpriced counter, all from the one
// (tool, model, project) aggregate.
//
// Three metrics from a single query because they share a grain: a rate is a
// property of a model, so the finest level at which cost can be computed is
// exactly the label set tokens_total already carries.
func (c *Collector) collectUsage(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, _ time.Time) error {
	rows, err := snap.UsageByModel(ctx)
	if err != nil {
		return err
	}

	// Unpriced requests are labeled (tool, model) while usage is grouped by
	// (tool, model, project), so they are folded back up here.
	type toolModel struct{ tool, model string }
	unpriced := map[toolModel]int64{}

	for _, u := range rows {
		modelLabel := modelLabelValue(u.Model)

		for _, t := range []struct {
			kind string
			n    int64
		}{
			{typeInput, u.Tokens.Input},
			{typeOutput, u.Tokens.Output},
			{typeCacheRead, u.Tokens.CacheRead},
			{typeCacheWrite, u.Tokens.CacheWrite5m + u.Tokens.CacheWrite1h},
		} {
			ch <- prometheus.MustNewConstMetric(tokensDesc, prometheus.CounterValue,
				float64(t.n), u.Tool, modelLabel, u.Project, t.kind)
		}

		rate, priced := pricing.Lookup(u.Model)
		if !priced {
			// No cost series at all for an unpriced model. Emitting 0 would be
			// a claim that these requests were free, which is the one answer
			// that is certainly wrong; the counter below is how the gap is
			// reported instead.
			unpriced[toolModel{u.Tool, modelLabel}] += u.Requests
			continue
		}
		ch <- prometheus.MustNewConstMetric(costDesc, prometheus.CounterValue,
			rate.Cost(u.Tokens), u.Tool, modelLabel, u.Project)
	}

	for k, n := range unpriced {
		ch <- prometheus.MustNewConstMetric(unpricedDesc, prometheus.CounterValue,
			float64(n), k.tool, k.model)
	}
	return nil
}

func (c *Collector) collectSessionDurations(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, _ time.Time) error {
	rows, err := snap.SessionDurations(ctx, SessionDurationBuckets)
	if err != nil {
		return err
	}
	for _, h := range rows {
		ch <- prometheus.MustNewConstHistogram(sessionDurationDesc,
			h.Count, h.Sum, h.Buckets, h.Tool, h.Project)
	}
	return nil
}

// collectSessionCosts builds the per-session cost histogram in Go.
//
// The only histogram that cannot be bucketed in SQL: cost is never stored, so
// the dollar value of a session has to be assembled by pricing each model's
// tokens and summing. Keeping `model` in the grouping matters — a session that
// used both Opus and Haiku would be mispriced by any collapse that picked one
// rate for the whole session.
//
// A session composed entirely of unpriced models contributes a $0 observation
// rather than being dropped, so that the histogram's count stays "sessions that
// used the API". Its _sum is unaffected either way, and the understatement is
// what tokensight_unpriced_turns_total reports.
func (c *Collector) collectSessionCosts(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, _ time.Time) error {
	rows, err := snap.UsageBySessionModel(ctx)
	if err != nil {
		return err
	}

	type sessionKey struct{ session, tool, project string }
	costs := map[sessionKey]float64{}
	for _, r := range rows {
		k := sessionKey{r.SessionID, r.Tool, r.Project}
		if rate, priced := pricing.Lookup(r.Model); priced {
			costs[k] += rate.Cost(r.Tokens)
		} else if _, seen := costs[k]; !seen {
			costs[k] = 0
		}
	}

	type toolProject struct{ tool, project string }
	acc := map[toolProject]*histogram{}
	for k, cost := range costs {
		tp := toolProject{k.tool, k.project}
		h, ok := acc[tp]
		if !ok {
			h = newHistogram(SessionCostBuckets)
			acc[tp] = h
		}
		h.observe(cost)
	}

	for tp, h := range acc {
		count, sum, buckets := h.data()
		ch <- prometheus.MustNewConstHistogram(sessionCostDesc,
			count, sum, buckets, tp.tool, tp.project)
	}
	return nil
}

func (c *Collector) collectTurnTokens(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, _ time.Time) error {
	rows, err := snap.TurnTokens(ctx, TurnTokensBuckets)
	if err != nil {
		return err
	}
	for _, h := range rows {
		ch <- prometheus.MustNewConstHistogram(turnTokensDesc,
			h.Count, h.Sum, h.Buckets, h.Tool, modelLabelValue(h.Model))
	}
	return nil
}

func (c *Collector) collectActiveSessions(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, now time.Time) error {
	rows, err := snap.ActiveSessions(ctx, now.Add(-c.opts.ActiveWindow))
	if err != nil {
		return err
	}
	for _, a := range rows {
		ch <- prometheus.MustNewConstMetric(activeSessionsDesc, prometheus.GaugeValue,
			float64(a.Active), a.Tool, a.Project)
	}
	return nil
}

func (c *Collector) collectToolCalls(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, _ time.Time) error {
	rows, err := snap.ToolCallCounts(ctx)
	if err != nil {
		return err
	}
	for _, t := range rows {
		ch <- prometheus.MustNewConstMetric(toolCallsDesc, prometheus.CounterValue,
			float64(t.Calls), t.Tool, t.AgentTool)
	}
	return nil
}

// collectBudget emits the budget utilization gauge, one series per configured
// period.
//
// Computed here rather than as a PromQL recording rule over
// estimated_cost_usd_total, even though that expression is shorter. Three
// reasons, in order of how much they matter:
//
//  1. The Grafana gauge and the Alertmanager rule must read the SAME number. A
//     rule based on increase(...[24h]) is a rolling window, so it would
//     disagree with any panel showing calendar-day spend — and two things that
//     disagree about whether you are over budget are worth less than either
//     alone.
//  2. A calendar period is not expressible in PromQL. There is no "since local
//     midnight" range selector, and Prometheus has no idea what timezone the
//     user is in.
//  3. Prometheus only holds samples it actually scraped, so a rolling-window
//     rule reports a budget that resets to zero every time the stack restarts.
//     SQLite holds the whole period regardless.
//
// Unpriced models are excluded, exactly as they are from
// estimated_cost_usd_total, so a nonzero tokensight_unpriced_turns_total means
// this ratio reads low too — which is why the dashboard shows them together.
func (c *Collector) collectBudget(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, now time.Time) error {
	periods := []struct {
		label  string
		budget float64
		since  time.Time
	}{
		{periodDaily, c.opts.Budget.DailyUSD, startOfDay(now, c.opts.Location)},
		{periodWeekly, c.opts.Budget.WeeklyUSD, startOfWeek(now, c.opts.Location)},
	}

	for _, p := range periods {
		if p.budget <= 0 {
			// No budget, no series. See metrics.Budget for why this is not a
			// zero.
			continue
		}

		rows, err := snap.UsageSince(ctx, p.since)
		if err != nil {
			return err
		}

		var spend float64
		for _, r := range rows {
			if rate, priced := pricing.Lookup(r.Model); priced {
				spend += rate.Cost(r.Tokens)
			}
		}

		ch <- prometheus.MustNewConstMetric(budgetDesc, prometheus.GaugeValue,
			spend/p.budget, p.label)
	}
	return nil
}

// startOfDay returns midnight at the start of t's day in loc.
//
// time.Date normalizes a midnight that does not exist — some zones skip it
// entirely on a DST spring-forward — to the first valid instant instead of
// failing, which is the behavior a budget window wants.
func startOfDay(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

// startOfWeek returns midnight on the Monday of t's week in loc.
//
// Monday because ISO weeks start there and because a work budget spent over a
// weekend belongs to the week that just ended, not the one starting. AddDate
// goes back through time.Date, so a DST transition inside the week shifts the
// wall clock rather than sliding the boundary by an hour.
func startOfWeek(t time.Time, loc *time.Location) time.Time {
	day := startOfDay(t, loc)
	// time.Weekday is Sunday=0..Saturday=6; this remaps to Monday=0.
	offset := (int(day.Weekday()) + 6) % 7
	return day.AddDate(0, 0, -offset)
}

// skipReasons is the closed set of values for the `reason` label.
//
// Every reason is emitted for every tool, including the zeros. A counter that
// only appears once it is nonzero cannot be alerted on with increase(), and its
// first appearance would read as a jump from nothing rather than from zero.
var skipReasons = []string{
	model.SkipMalformed,
	model.SkipTruncated,
	model.SkipUnknownSchema,
}

func (c *Collector) collectHealth(ctx context.Context, snap *store.Snapshot, ch chan<- prometheus.Metric, now time.Time) error {
	rows, err := snap.ParseHealth(ctx, now.Add(-c.opts.TruncatedAfter))
	if err != nil {
		return err
	}
	for _, h := range rows {
		if !h.LastSuccess.IsZero() {
			ch <- prometheus.MustNewConstMetric(lastParseDesc, prometheus.GaugeValue,
				float64(h.LastSuccess.Unix()), h.Tool)
		}
		for _, reason := range skipReasons {
			ch <- prometheus.MustNewConstMetric(skippedDesc, prometheus.CounterValue,
				float64(h.Skipped[reason]), h.Tool, reason)
		}
	}
	return nil
}

// modelLabelValue maps a stored model ID to its label value.
func modelLabelValue(id string) string {
	if id == "" {
		return unknownModel
	}
	return id
}

// histogram accumulates observations against a fixed bucket list, for the one
// histogram that has to be built in Go.
type histogram struct {
	bounds []float64
	counts []uint64
	count  uint64
	sum    float64
}

func newHistogram(bounds []float64) *histogram {
	return &histogram{bounds: bounds, counts: make([]uint64, len(bounds))}
}

func (h *histogram) observe(v float64) {
	h.count++
	h.sum += v
	// Cumulative buckets: an observation belongs to every bucket whose upper
	// bound it does not exceed. Linear over a handful of bounds, which is
	// cheaper than the branch-heavy alternatives at this size.
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i]++
		}
	}
}

func (h *histogram) data() (uint64, float64, map[float64]uint64) {
	buckets := make(map[float64]uint64, len(h.bounds))
	for i, b := range h.bounds {
		buckets[b] = h.counts[i]
	}
	return h.count, h.sum, buckets
}

var _ prometheus.Collector = (*Collector)(nil)
