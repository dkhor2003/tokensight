// Package metrics exposes the stored usage data as Prometheus metrics.
//
// Everything here is computed from SQLite at scrape time. Nothing is
// accumulated in memory between scrapes, which is what makes the counters
// monotonic across restarts: they are a function of the database, not of how
// long this process has been running. It also means a re-scan that
// double-counted would show up here as a counter that jumps, rather than being
// hidden behind in-process state.
//
// The metric names below are the contract the Grafana dashboards in
// docker/grafana/provisioning/ are built against. Renaming one is a breaking
// change that has to touch both.
package metrics

import (
	"net/http"
	"time"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Token type label values on tokensight_tokens_total.
//
// Cache writes are split by TTL in storage but merged into one series here:
// the label can widen later without a schema change, and the data behind it is
// already there. Cache READS stay separate from writes because providers price
// them roughly an order of magnitude apart — blending them would make
// estimated_cost_usd_total systematically wrong.
const (
	typeInput      = "input"
	typeOutput     = "output"
	typeCacheRead  = "cache_read"
	typeCacheWrite = "cache_write"
)

// unknownModel is the `model` label value for usage whose log record carried
// no model ID.
//
// An empty label value is indistinguishable from an absent label in
// Prometheus, which would quietly merge these series into whatever a recording
// rule aggregated next. A named bucket keeps them visible — and they should be
// visible, because they are exactly the requests tokensight_unpriced_turns_total
// is reporting.
const unknownModel = "unknown"

// Histogram buckets.
//
// Explicit, because the client library's defaults are HTTP-latency shaped
// (5ms-10s) and would put every observation here in the +Inf bucket: coding
// sessions run for hours and single requests burn six-figure token counts.
var (
	// 30s to 8h. The low end separates a one-question session from a real
	// working session; the high end is where a session left running overnight
	// shows up.
	SessionDurationBuckets = []float64{30, 60, 300, 900, 1800, 3600, 7200, 14400, 28800}

	// A cent to $100. Dense at the bottom because most sessions are cheap and
	// the interesting question is which ones are not.
	SessionCostBuckets = []float64{0.01, 0.05, 0.10, 0.50, 1, 2.5, 5, 10, 25, 50, 100}

	// 1k to 1M tokens per request. A long agent session with a large cached
	// prefix routinely sits in the 100k-500k range, so the spread runs well
	// past what a chat-shaped workload would need.
	TurnTokensBuckets = []float64{1000, 5000, 10000, 25000, 50000, 100000, 250000, 500000, 1000000}
)

// Metric descriptors. Declared once at package level so Describe and Collect
// cannot drift apart on label order.
var (
	tokensDesc = prometheus.NewDesc(
		"tokensight_tokens_total",
		"Tokens consumed, counted once per API request rather than once per log record.",
		[]string{"tool", "model", "project", "type"}, nil)

	costDesc = prometheus.NewDesc(
		"tokensight_estimated_cost_usd_total",
		"Estimated value in USD at standard pay-as-you-go API rates. NOT a bill: a Pro or Max subscription is a flat fee, not per-token billing. Excludes models with no rate in internal/pricing; see tokensight_unpriced_turns_total.",
		[]string{"tool", "model", "project"}, nil)

	sessionDurationDesc = prometheus.NewDesc(
		"tokensight_session_duration_seconds",
		"Wall-clock duration of each session, from its first record to its last.",
		[]string{"tool", "project"}, nil)

	activeSessionsDesc = prometheus.NewDesc(
		"tokensight_active_sessions",
		"Sessions with a record inside the configured activity window.",
		[]string{"tool", "project"}, nil)

	sessionCostDesc = prometheus.NewDesc(
		"tokensight_session_cost_usd",
		"Estimated value of each session in USD at API rates, not an amount owed. Exists so cost-per-session is answerable without a high-cardinality session ID label.",
		[]string{"tool", "project"}, nil)

	turnTokensDesc = prometheus.NewDesc(
		"tokensight_turn_tokens",
		"Total tokens per API request.",
		[]string{"tool", "model"}, nil)

	lastParseDesc = prometheus.NewDesc(
		"tokensight_last_successful_parse_timestamp_seconds",
		"Unix time of the last error-free pass over this tool's log directory. Goes stale when the parser breaks; a broken parser otherwise looks exactly like no spend.",
		[]string{"tool"}, nil)

	skippedDesc = prometheus.NewDesc(
		"tokensight_log_lines_skipped_total",
		"Log lines that could not be stored, by reason.",
		[]string{"tool", "reason"}, nil)

	unpricedDesc = prometheus.NewDesc(
		"tokensight_unpriced_turns_total",
		"API requests whose model ID has no rate in internal/pricing. Nonzero means tokensight_estimated_cost_usd_total is undercounting.",
		[]string{"tool", "model"}, nil)

	budgetRatioDesc = prometheus.NewDesc(
		"tokensight_budget_utilization_ratio",
		"Current calendar-period spend over the configured budget. Alert on this rather than on rate(tokensight_estimated_cost_usd_total), so the gauge and the alert read one number. Absent when no budget is configured for the period; understates while tokensight_unpriced_turns_total is nonzero.",
		[]string{"period"}, nil)

	budgetUSDDesc = prometheus.NewDesc(
		"tokensight_budget_usd",
		"The configured budget for the period, in USD. A constant echo of the configuration, so a panel can render dollars spent of dollars budgeted and an alert can name the limit it tripped.",
		[]string{"period"}, nil)

	toolCallsDesc = prometheus.NewDesc(
		"tokensight_tool_calls_total",
		"Agent tool invocations, by the tool the agent called.",
		[]string{"tool", "agent_tool"}, nil)

	// Never exposed as a series. It carries the error that failed a scrape, so
	// that a SQLite failure surfaces as up=0 rather than as a partial scrape.
	scrapeErrorDesc = prometheus.NewDesc(
		"tokensight_scrape_error",
		"Internal: reports a failure to read the database during a scrape.",
		nil, nil)
)

// Options configures the collector.
type Options struct {
	// ActiveWindow is how recently a session must have produced a record to
	// count toward tokensight_active_sessions. Default 15 minutes: long enough
	// to survive thinking, reading and a coffee, short enough that yesterday's
	// session is not reported as live.
	ActiveWindow time.Duration

	// TruncatedAfter is how long a file must sit unchanged, while still ending
	// mid-record, before that partial line is reported as reason="truncated".
	// Below this it is assumed to be a session currently being appended to,
	// which is normal and not worth a metric that flaps. Default 5 minutes.
	TruncatedAfter time.Duration

	// Budget is the spending guardrail behind
	// tokensight_budget_utilization_ratio. The zero value means no budget is
	// configured, in which case neither budget series is exported and the
	// scrape does not query for period spend at all.
	//
	// Held here rather than read from the environment at scrape time so that
	// every scrape in a process reports the same limit: a budget that changed
	// underneath a running exporter would show up as a ratio that jumped with
	// no change in spend.
	Budget budget.Budget

	// Timeout bounds the database work for one scrape. A scrape blocked behind
	// a long write should fail and show up as up=0, not pile up connections
	// against a pool that holds exactly one. Default 10 seconds.
	Timeout time.Duration

	// Now overrides the clock, for tests.
	Now func() time.Time
}

func (o Options) withDefaults() Options {
	if o.ActiveWindow <= 0 {
		o.ActiveWindow = 15 * time.Minute
	}
	if o.TruncatedAfter <= 0 {
		o.TruncatedAfter = 5 * time.Minute
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Collector reads the store on every scrape and emits const metrics.
type Collector struct {
	st   *store.Store
	opts Options
}

// NewCollector returns a collector reading st.
func NewCollector(st *store.Store, opts Options) *Collector {
	return &Collector{st: st, opts: opts.withDefaults()}
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		tokensDesc, costDesc, sessionDurationDesc, activeSessionsDesc,
		sessionCostDesc, turnTokensDesc, lastParseDesc, skippedDesc,
		unpricedDesc, toolCallsDesc, budgetRatioDesc, budgetUSDDesc,
	} {
		ch <- d
	}
}

// NewRegistry returns a registry holding the tokensight collector plus the
// standard Go and process collectors.
//
// A fresh registry rather than prometheus.DefaultRegisterer: the default one is
// global mutable state that any imported package can add to, and this exporter's
// output is a documented contract. The go_ and process_ series are included
// deliberately — they answer "is the exporter itself healthy", and their names
// cannot collide with the tokensight_ prefix.
func NewRegistry(st *store.Store, opts Options) (*prometheus.Registry, error) {
	reg := prometheus.NewPedanticRegistry()
	for _, c := range []prometheus.Collector{
		NewCollector(st, opts),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Handler returns the /metrics HTTP handler.
//
// Default error handling, which means a failed scrape returns 500 and
// Prometheus records up=0. That is deliberate: a partial scrape that published
// tokens but not cost would be read by PromQL as a real drop in spend, and a
// wrong total is worse than a visibly absent one.
func Handler(st *store.Store, opts Options) (http.Handler, error) {
	reg, err := NewRegistry(st, opts)
	if err != nil {
		return nil, err
	}
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}), nil
}
