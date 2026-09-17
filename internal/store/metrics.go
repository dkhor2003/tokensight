package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/pricing"
)

// Snapshot is a consistent read view of the database.
//
// Every read for one report or one scrape goes through a single Snapshot, and
// therefore a single SQLite read transaction. Without it each query runs in its
// own implicit transaction, so a scan committing between two of them yields a
// response that mixes pre- and post-commit data — observed in practice as
// tokensight_estimated_cost_usd_total and tokensight_session_cost_usd_sum
// disagreeing by one request's worth of spend on a project that was being
// written to at that moment. Small and self-correcting, but this tool exists to
// produce numbers worth alerting on.
//
// In WAL mode a reader does not block a writer, so holding the snapshot costs
// the writer nothing beyond the connection itself.
type Snapshot struct {
	q *sql.Tx
}

// View runs fn against a consistent read view.
//
// Every read inside fn MUST go through the Snapshot. The pool is pinned to one
// connection, which the transaction holds for the duration — a call back to a
// *Store method inside fn would wait for a connection that cannot be released
// until fn returns.
func (s *Store) View(ctx context.Context, fn func(*Snapshot) error) error {
	// DEFERRED (SQLite's default): the read snapshot is taken at the first
	// query rather than at BEGIN, so an idle transaction never pins an old WAL
	// frame.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin read transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only; nothing to commit

	return fn(&Snapshot{q: tx})
}

// HistogramData is one label set's worth of observations, already bucketed.
//
// Buckets are cumulative and keyed by upper bound — the shape
// prometheus.MustNewConstHistogram takes — because nothing here is
// accumulated in memory between scrapes. Every histogram is rebuilt from
// SQLite on every scrape, so a restart cannot lose observations and a re-scan
// cannot duplicate them.
type HistogramData struct {
	Count   uint64
	Sum     float64
	Buckets map[float64]uint64
}

// ToolProjectHistogram is a histogram carrying the (tool, project) label set.
type ToolProjectHistogram struct {
	Tool    string
	Project string
	HistogramData
}

// ToolModelHistogram is a histogram carrying the (tool, model) label set.
type ToolModelHistogram struct {
	Tool  string
	Model string // empty when the log carried no model ID
	HistogramData
}

// SessionDurations returns session wall-clock durations bucketed per
// (tool, project).
//
// Bucketed in SQL rather than in Go: SQLite returns one row per label set no
// matter how many sessions are stored, so the cost of a scrape stays flat as
// history grows. The inner GROUP BY includes tool and project alongside
// session_id so a session that somehow spans two projects splits into two
// observations instead of silently taking whichever project SQLite picked.
//
// Duration is MAX(ts) - MIN(ts) over the session's records, so a session with
// a single record contributes a legitimate zero rather than being dropped.
func (s *Snapshot) SessionDurations(ctx context.Context, bounds []float64) ([]ToolProjectHistogram, error) {
	sel, args := bucketColumns("dur", bounds)
	query := `
		SELECT tool, project, COUNT(*), COALESCE(SUM(dur), 0)` + sel + `
		FROM (
			SELECT tool, project, MAX(ts) - MIN(ts) AS dur
			FROM turns
			GROUP BY session_id, tool, project
		)
		GROUP BY tool, project
		ORDER BY tool, project`

	rows, err := s.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query session durations: %w", err)
	}
	defer rows.Close()

	var out []ToolProjectHistogram
	for rows.Next() {
		h := ToolProjectHistogram{}
		if err := scanHistogramRow(rows, bounds, &h.HistogramData, &h.Tool, &h.Project); err != nil {
			return nil, fmt.Errorf("scan session durations: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session durations: %w", err)
	}
	return out, nil
}

// TurnTokens returns per-request token totals bucketed per (tool, model).
//
// This is the histogram that must be bucketed in SQL. `request_usage` is the
// table that grows without bound, so pulling one row per API request into Go
// on every scrape would turn /metrics into a full scan over months of history;
// as written it returns one row per (tool, model) regardless.
//
// Despite the metric name (tokensight_turn_tokens, fixed by the dashboard
// contract) the observation is one API REQUEST, not one log record. Records
// repeat their request's usage block, so a per-record histogram would show a
// distribution roughly 1.83x too dense at every bucket.
func (s *Snapshot) TurnTokens(ctx context.Context, bounds []float64) ([]ToolModelHistogram, error) {
	sel, args := bucketColumns("total", bounds)
	query := `
		SELECT tool, COALESCE(model, ''), COUNT(*), COALESCE(SUM(total), 0)` + sel + `
		FROM (
			SELECT tool, model,
			       input_tokens + output_tokens + cache_read_tokens +
			       cache_write_5m_tokens + cache_write_1h_tokens AS total
			FROM request_usage
		)
		GROUP BY tool, model
		ORDER BY tool, model`

	rows, err := s.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query turn tokens: %w", err)
	}
	defer rows.Close()

	var out []ToolModelHistogram
	for rows.Next() {
		h := ToolModelHistogram{}
		if err := scanHistogramRow(rows, bounds, &h.HistogramData, &h.Tool, &h.Model); err != nil {
			return nil, fmt.Errorf("scan turn tokens: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate turn tokens: %w", err)
	}
	return out, nil
}

// SessionModelUsage is one session's token usage on one model.
type SessionModelUsage struct {
	SessionID string
	Tool      string
	Project   string
	Model     string // empty when the log carried no model ID

	Tokens pricing.Tokens
}

// UsageBySessionModel returns token totals grouped by session AND model.
//
// This is the one metric query that cannot be bucketed in SQL: cost is never
// stored, so the dollar value of a session has to be assembled in Go by
// pricing each model's tokens and summing. The grouping must therefore keep
// `model` — collapsing a session to a single row would force every token in it
// through one rate, and a session that used both Opus and Haiku would be
// mispriced in whichever direction the collapse chose.
//
// Cost of growth: this is the only scrape query whose result set scales with
// history, at O(sessions x models) rows. On a local log tree that is thousands
// of rows, which is cheap; if it stops being cheap, this is the query to put
// behind a per-session rollup table rather than the ones above.
func (s *Snapshot) UsageBySessionModel(ctx context.Context) ([]SessionModelUsage, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT session_id, tool, project, COALESCE(model, ''),
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_5m_tokens), 0),
		       COALESCE(SUM(cache_write_1h_tokens), 0)
		FROM request_usage
		GROUP BY session_id, tool, project, model
		ORDER BY tool, project, session_id, model`)
	if err != nil {
		return nil, fmt.Errorf("query usage by session: %w", err)
	}
	defer rows.Close()

	var out []SessionModelUsage
	for rows.Next() {
		var u SessionModelUsage
		if err := rows.Scan(&u.SessionID, &u.Tool, &u.Project, &u.Model,
			&u.Tokens.Input, &u.Tokens.Output, &u.Tokens.CacheRead,
			&u.Tokens.CacheWrite5m, &u.Tokens.CacheWrite1h); err != nil {
			return nil, fmt.Errorf("scan usage by session: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage by session: %w", err)
	}
	return out, nil
}

// ActiveSessionCount is the number of sessions recently active in a project.
type ActiveSessionCount struct {
	Tool    string
	Project string
	Active  int64
}

// ActiveSessions counts distinct sessions with a record at or after `since`,
// for every (tool, project) the database knows about.
//
// Every known project is returned, including those with zero active sessions.
// Emitting an explicit 0 keeps the gauge's series alive while a project is
// idle; dropping the series instead would leave a gap in Grafana that looks
// identical to the exporter having gone away.
//
// Activity is measured from the stored record timestamp, not from log file
// mtimes, so this gauge cannot disagree with the token and cost metrics about
// what has been ingested.
func (s *Snapshot) ActiveSessions(ctx context.Context, since time.Time) ([]ActiveSessionCount, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT tool, project,
		       COUNT(DISTINCT CASE WHEN ts >= ? THEN session_id END)
		FROM turns
		GROUP BY tool, project
		ORDER BY tool, project`, since.UTC().Unix())
	if err != nil {
		return nil, fmt.Errorf("query active sessions: %w", err)
	}
	defer rows.Close()

	var out []ActiveSessionCount
	for rows.Next() {
		var a ActiveSessionCount
		if err := rows.Scan(&a.Tool, &a.Project, &a.Active); err != nil {
			return nil, fmt.Errorf("scan active sessions: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active sessions: %w", err)
	}
	return out, nil
}

// ToolCallCount is the number of invocations of one agent tool.
type ToolCallCount struct {
	Tool      string // the coding tool the session belongs to
	AgentTool string // the tool the agent invoked (Bash, Edit, Read...)
	Calls     int64
}

// ToolCallCounts returns agent tool invocation counts per (tool, agent_tool).
//
// Reads `tool_calls`, never `turns`: unlike usage, tool calls really are one
// per invocation, and a single record can carry several parallel ones.
func (s *Snapshot) ToolCallCounts(ctx context.Context) ([]ToolCallCount, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT tool, agent_tool, COUNT(*)
		FROM tool_calls
		GROUP BY tool, agent_tool
		ORDER BY tool, agent_tool`)
	if err != nil {
		return nil, fmt.Errorf("query tool calls: %w", err)
	}
	defer rows.Close()

	var out []ToolCallCount
	for rows.Next() {
		var c ToolCallCount
		if err := rows.Scan(&c.Tool, &c.AgentTool, &c.Calls); err != nil {
			return nil, fmt.Errorf("scan tool calls: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tool calls: %w", err)
	}
	return out, nil
}

// ParseHealth is the exporter-health picture for one tool.
type ParseHealth struct {
	Tool string

	// LastSuccess is when a full pass over this tool's log dir last completed
	// without error. Zero when no pass ever has.
	LastSuccess time.Time

	// Skipped counts dropped lines by closed-set reason. Reasons with no
	// occurrences are absent; the caller fills them in as zero so the series
	// exist from the first scrape.
	Skipped map[string]int64
}

// ParseHealth returns per-tool parse liveness and skipped-line counts.
//
// `truncatedBefore` is the cutoff that turns a partial trailing line into a
// reported truncation: a file that ends mid-record but was modified after this
// instant is simply being appended to right now, which is the normal state of
// every live session and not something to alarm on. Only a file that stopped
// changing while still ending mid-record has a line that will never complete.
func (s *Snapshot) ParseHealth(ctx context.Context, truncatedBefore time.Time) ([]ParseHealth, error) {
	byTool := map[string]*ParseHealth{}
	get := func(tool string) *ParseHealth {
		if h, ok := byTool[tool]; ok {
			return h
		}
		h := &ParseHealth{Tool: tool, Skipped: map[string]int64{}}
		byTool[tool] = h
		return h
	}

	passRows, err := s.q.QueryContext(ctx, `SELECT tool, last_ok FROM parse_state`)
	if err != nil {
		return nil, fmt.Errorf("query parse_state: %w", err)
	}
	if err := func() error {
		defer passRows.Close()
		for passRows.Next() {
			var tool string
			var lastOK int64
			if err := passRows.Scan(&tool, &lastOK); err != nil {
				return fmt.Errorf("scan parse_state: %w", err)
			}
			get(tool).LastSuccess = time.Unix(lastOK, 0).UTC()
		}
		return passRows.Err()
	}(); err != nil {
		return nil, err
	}

	// Separate query rather than a join: the two tables are populated at
	// different moments (per pass vs per file) and a tool can legitimately
	// appear in one and not the other — a first pass that found no files still
	// succeeded, and a file parsed by an older build predates its pass row.
	skipRows, err := s.q.QueryContext(ctx, `
		SELECT tool,
		       COALESCE(SUM(skipped_malformed), 0),
		       COALESCE(SUM(skipped_unknown_schema), 0),
		       COALESCE(SUM(CASE WHEN partial_tail = 1 AND mtime < ? THEN 1 ELSE 0 END), 0)
		FROM scan_files
		GROUP BY tool`, truncatedBefore.UTC().Unix())
	if err != nil {
		return nil, fmt.Errorf("query scan_files health: %w", err)
	}
	if err := func() error {
		defer skipRows.Close()
		for skipRows.Next() {
			var tool string
			var malformed, unknown, truncated int64
			if err := skipRows.Scan(&tool, &malformed, &unknown, &truncated); err != nil {
				return fmt.Errorf("scan scan_files health: %w", err)
			}
			h := get(tool)
			h.Skipped[model.SkipMalformed] = malformed
			h.Skipped[model.SkipUnknownSchema] = unknown
			h.Skipped[model.SkipTruncated] = truncated
		}
		return skipRows.Err()
	}(); err != nil {
		return nil, err
	}

	tools := make([]string, 0, len(byTool))
	for tool := range byTool {
		tools = append(tools, tool)
	}
	sort.Strings(tools)

	out := make([]ParseHealth, 0, len(tools))
	for _, tool := range tools {
		out = append(out, *byTool[tool])
	}
	return out, nil
}

// bucketColumns builds the cumulative bucket columns for a histogram query and
// the arguments that go with them.
//
// The bounds are bound parameters, not formatted into the SQL — `expr` is the
// only interpolated piece and it is a package-internal column expression, never
// anything derived from input.
func bucketColumns(expr string, bounds []float64) (string, []any) {
	var sb strings.Builder
	args := make([]any, 0, len(bounds))
	for _, b := range bounds {
		sb.WriteString(",\n\t\t       SUM(CASE WHEN " + expr + " <= ? THEN 1 ELSE 0 END)")
		args = append(args, b)
	}
	return sb.String(), args
}

// scanHistogramRow reads a bucketed aggregate row: the label columns, then
// count and sum, then one cumulative counter per bound.
func scanHistogramRow(rows *sql.Rows, bounds []float64, h *HistogramData, labels ...*string) error {
	dest := make([]any, 0, len(labels)+2+len(bounds))
	for _, l := range labels {
		dest = append(dest, l)
	}
	var count int64
	var sum float64
	dest = append(dest, &count, &sum)

	counts := make([]int64, len(bounds))
	for i := range counts {
		dest = append(dest, &counts[i])
	}

	if err := rows.Scan(dest...); err != nil {
		return err
	}

	h.Count = uint64(count)
	h.Sum = sum
	h.Buckets = make(map[float64]uint64, len(bounds))
	for i, b := range bounds {
		h.Buckets[b] = uint64(counts[i])
	}
	return nil
}

// ParseHealth returns per-tool parse liveness and skipped-line counts.
//
// Convenience wrapper; a caller reading several aggregates must use View so
// they share a snapshot.
func (s *Store) ParseHealth(ctx context.Context, truncatedBefore time.Time) ([]ParseHealth, error) {
	var out []ParseHealth
	err := s.View(ctx, func(snap *Snapshot) error {
		var err error
		out, err = snap.ParseHealth(ctx, truncatedBefore)
		return err
	})
	return out, err
}

// PeriodUsage is one model's token usage inside the current budget periods.
//
// Both windows come back on one row because the weekly window contains the
// daily one: the query below is a single range scan from the start of the
// week, with the day's totals picked out by conditional sums. Two queries
// would scan the week's rows twice and — worse — could straddle midnight and
// report a daily total that is not a subset of the weekly one.
type PeriodUsage struct {
	Model string // empty when the log carried no model ID

	Daily          pricing.Tokens
	DailyRequests  int64
	Weekly         pricing.Tokens
	WeeklyRequests int64
}

// usageInPeriodsQuery is the budget query, named so the plan test can EXPLAIN
// the exact text that runs rather than a paraphrase of it.
//
// INDEXED BY is a deliberate override of the query planner, and the only one
// in this package. Left to itself SQLite scans all of idx_usage_model, because
// that index already delivers rows in GROUP BY order and saves it a sort — a
// trade that is right for a query reading all of history and badly wrong for
// one reading a week of it. Measured on a synthetic 200k-request database
// (about a year of heavy use): 88.9ms for the planner's choice against 2.56ms
// with the range scan, and the first number grows with total history while the
// second stays flat at one week's rows.
//
// The cost of the hint is that this query fails outright if idx_usage_ts is
// missing, instead of quietly running 35x slower on every scrape. That is the
// direction the failure should point.
const usageInPeriodsQuery = `
		SELECT COALESCE(model, ''),
		       COALESCE(SUM(CASE WHEN ts >= ? THEN input_tokens          ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN ts >= ? THEN output_tokens         ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN ts >= ? THEN cache_read_tokens     ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN ts >= ? THEN cache_write_5m_tokens ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN ts >= ? THEN cache_write_1h_tokens ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN ts >= ? THEN 1                     ELSE 0 END), 0),
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_5m_tokens), 0),
		       COALESCE(SUM(cache_write_1h_tokens), 0),
		       COUNT(*)
		FROM request_usage INDEXED BY idx_usage_ts
		WHERE ts >= ?
		GROUP BY model
		ORDER BY model`

// UsageInPeriods returns per-model token totals for the current day and week.
//
// Grouped by model and nothing else: the budget is machine-wide, so tool and
// project would only add rows to sum back up in Go. Model has to stay, because
// a rate is a property of the model and cost cannot be computed above that
// grain.
//
// Cost of growth: this runs on every scrape and reads only a bounded slice of
// history — one week — so its cost is flat in total history rather than linear
// in it. That holds only because of idx_usage_ts (schema v3) and the INDEXED
// BY hint below; idx_usage_tool_project_ts cannot serve a filter on ts alone,
// since ts is its third column.
func (s *Snapshot) UsageInPeriods(ctx context.Context, dayStart, weekStart time.Time) ([]PeriodUsage, error) {
	from := weekStart
	if dayStart.Before(from) {
		from = dayStart
	}

	day := dayStart.UTC().Unix()
	rows, err := s.q.QueryContext(ctx, usageInPeriodsQuery,
		day, day, day, day, day, day, from.UTC().Unix())
	if err != nil {
		return nil, fmt.Errorf("query usage in periods: %w", err)
	}
	defer rows.Close()

	var out []PeriodUsage
	for rows.Next() {
		var u PeriodUsage
		if err := rows.Scan(&u.Model,
			&u.Daily.Input, &u.Daily.Output, &u.Daily.CacheRead,
			&u.Daily.CacheWrite5m, &u.Daily.CacheWrite1h, &u.DailyRequests,
			&u.Weekly.Input, &u.Weekly.Output, &u.Weekly.CacheRead,
			&u.Weekly.CacheWrite5m, &u.Weekly.CacheWrite1h, &u.WeeklyRequests); err != nil {
			return nil, fmt.Errorf("scan usage in periods: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage in periods: %w", err)
	}
	return out, nil
}

// BudgetStatus returns period-to-date spend against each configured limit.
//
// Only periods with a limit are returned, and an unconfigured budget does not
// touch the database at all — a user who never set one pays nothing for the
// feature on every scrape.
//
// One query regardless of which periods are configured: a daily-only budget
// reads a week of rows it does not need, which is a week of rows — bounded,
// and cheaper than a second query shape to maintain and test.
//
// Spend is priced here rather than in SQL for the same reason as everywhere
// else in this package: cost is not a column. Unpriced models contribute
// their requests to Status.UnpricedRequests and no dollars, so the ratio
// understates rather than inventing a rate — an alert that fires late is
// recoverable, one calibrated against a made-up number is not.
func (s *Snapshot) BudgetStatus(ctx context.Context, b budget.Budget, now time.Time) ([]budget.Status, error) {
	if !b.Configured() {
		return nil, nil
	}

	dayStart := b.Start(budget.Daily, now)
	weekStart := b.Start(budget.Weekly, now)

	rows, err := s.UsageInPeriods(ctx, dayStart, weekStart)
	if err != nil {
		return nil, err
	}

	out := make([]budget.Status, 0, len(budget.Periods()))
	for _, p := range budget.Periods() {
		if !b.IsSet(p) {
			continue
		}
		st := budget.Status{Period: p, Start: b.Start(p, now), LimitUSD: b.Limit(p)}

		for _, u := range rows {
			tokens, requests := u.Weekly, u.WeeklyRequests
			if p == budget.Daily {
				tokens, requests = u.Daily, u.DailyRequests
			}
			if requests == 0 {
				continue
			}
			rate, priced := pricing.Lookup(u.Model)
			if !priced {
				st.UnpricedRequests += requests
				continue
			}
			st.SpentUSD += rate.Cost(tokens)
		}
		out = append(out, st)
	}
	return out, nil
}

// BudgetStatus returns period-to-date spend against each configured limit,
// read from a single consistent snapshot.
func (s *Store) BudgetStatus(ctx context.Context, b budget.Budget, now time.Time) ([]budget.Status, error) {
	var out []budget.Status
	err := s.View(ctx, func(snap *Snapshot) error {
		var err error
		out, err = snap.BudgetStatus(ctx, b, now)
		return err
	})
	return out, err
}
