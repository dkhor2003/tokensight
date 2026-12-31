package store

import (
	"context"
	"fmt"
	"time"

	"github.com/dkhor2003/tokensight/internal/pricing"
)

// usageColumns are the columns every priced query selects after its own labels.
// The first four are a pricing.Request; a query must group by all of them, or
// requests billed at different rates get summed together before pricing.
var usageColumns = fmt.Sprintf(`
	COALESCE(model, ''), speed, inference_geo,
	input_tokens + cache_read_tokens + cache_write_5m_tokens
		+ cache_write_1h_tokens > %d AS long_prompt,
	COUNT(*),
	SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens),
	SUM(cache_write_5m_tokens), SUM(cache_write_1h_tokens)`, pricing.LongPromptTokens)

// Usage is token usage with its estimated cost.
type Usage struct {
	Requests int64          `json:"requests"`
	Tokens   pricing.Tokens `json:"tokens"`

	// CostUSD is an estimate, recomputed on every read. It EXCLUDES the
	// requests counted in UnpricedRequests, so a nonzero UnpricedRequests means
	// this figure undercounts.
	CostUSD          float64 `json:"estimated_value_usd"`
	UnpricedRequests int64   `json:"unpriced_requests"`
}

// Add folds another group into u.
func (u *Usage) Add(o Usage) {
	u.Requests += o.Requests
	u.Tokens.Add(o.Tokens)
	u.CostUSD += o.CostUSD
	u.UnpricedRequests += o.UnpricedRequests
}

// usageGroup is one row of a priced query: requests that share both the query's
// labels and a rate.
type usageGroup struct {
	labels []string
	model  string
	Usage
}

// usageGroups runs a query selecting nLabels text columns then usageColumns, and
// prices each row. Every cost this program reports passes through here, so the
// report, the counters and the budget gauge cannot disagree about a rate.
func (s *Snapshot) usageGroups(ctx context.Context, nLabels int, query string, args ...any) ([]usageGroup, error) {
	rows, err := s.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query usage: %w", err)
	}
	defer rows.Close()

	var out []usageGroup
	for rows.Next() {
		g := usageGroup{labels: make([]string, nLabels)}
		var req pricing.Request
		dest := make([]any, 0, nLabels+10)
		for i := range g.labels {
			dest = append(dest, &g.labels[i])
		}
		dest = append(dest, &req.Model, &req.Speed, &req.InferenceGeo, &req.LongPrompt,
			&g.Requests, &g.Tokens.Input, &g.Tokens.Output, &g.Tokens.CacheRead,
			&g.Tokens.CacheWrite5m, &g.Tokens.CacheWrite1h)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan usage: %w", err)
		}

		g.model = req.Model
		cost, priced := pricing.Cost(req, g.Tokens)
		if priced {
			g.CostUSD = cost
		} else {
			// Not zero-rated: calling these requests free is the one answer
			// that is certainly wrong.
			g.UnpricedRequests = g.Requests
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage: %w", err)
	}
	return out, nil
}

// ModelUsage is usage per (tool, model, project), the label set of
// tokensight_tokens_total and tokensight_estimated_cost_usd_total.
type ModelUsage struct {
	Tool    string
	Model   string // empty when the record carried no model ID
	Project string
	Usage
}

// UsageByModel returns usage grouped by tool, model and project.
//
// It reads `request_usage` and not `turns`: one API request writes several
// records that repeat the same usage block, so a turn-grained sum inflates
// tokens by about 1.83x on a real log tree.
func (s *Snapshot) UsageByModel(ctx context.Context) ([]ModelUsage, error) {
	// ORDER BY because "scan twice, diff the output" is the idempotency check
	// this project leans on, and because the fold below needs it.
	groups, err := s.usageGroups(ctx, 2, `
		SELECT tool, project, `+usageColumns+`
		FROM request_usage
		GROUP BY tool, project, model, speed, inference_geo, long_prompt
		ORDER BY tool, COALESCE(model, ''), project`)
	if err != nil {
		return nil, err
	}

	var out []ModelUsage
	for _, g := range groups {
		m := ModelUsage{Tool: g.labels[0], Model: g.model, Project: g.labels[1]}
		if n := len(out); n == 0 || out[n-1].Tool != m.Tool || out[n-1].Model != m.Model || out[n-1].Project != m.Project {
			out = append(out, m)
		}
		out[len(out)-1].Add(g.Usage)
	}
	return out, nil
}

// UsageByModel is Snapshot.UsageByModel for callers that need only this one
// aggregate; a caller reading several must use View so they share a snapshot.
func (s *Store) UsageByModel(ctx context.Context) ([]ModelUsage, error) {
	var out []ModelUsage
	err := s.View(ctx, func(snap *Snapshot) error {
		var err error
		out, err = snap.UsageByModel(ctx)
		return err
	})
	return out, err
}

// SessionCost is one session's estimated cost.
type SessionCost struct {
	Tool    string
	Project string
	CostUSD float64
}

// SessionCosts returns the estimated cost of every session.
//
// A session made only of unpriced requests is returned at $0 rather than
// dropped, so a histogram's count stays "sessions that used the API".
//
// Cost of growth: the only scrape query whose result set scales with history,
// at O(sessions x rates) rows. If that stops being cheap, this is the query to
// put behind a rollup table.
func (s *Snapshot) SessionCosts(ctx context.Context) ([]SessionCost, error) {
	groups, err := s.usageGroups(ctx, 3, `
		SELECT session_id, tool, project, `+usageColumns+`
		FROM request_usage
		GROUP BY session_id, tool, project, model, speed, inference_geo, long_prompt
		ORDER BY tool, project, session_id`)
	if err != nil {
		return nil, err
	}

	var out []SessionCost
	prev := ""
	for _, g := range groups {
		c := SessionCost{Tool: g.labels[1], Project: g.labels[2]}
		if n := len(out); n == 0 || prev != g.labels[0] || out[n-1].Tool != c.Tool || out[n-1].Project != c.Project {
			out = append(out, c)
			prev = g.labels[0]
		}
		out[len(out)-1].CostUSD += g.CostUSD
	}
	return out, nil
}

// usageSinceQuery is a named variable so the query-plan test asserts against the
// statement that actually runs.
//
// The unary plus in `GROUP BY +model` is not a typo. It stops SQLite from
// satisfying the GROUP BY with idx_usage_model, a scan of all history measured
// at 100ms against 1.5ms for the ts range seek at 400k rows. It is a hint, not a
// correctness requirement.
var usageSinceQuery = `
	SELECT ` + usageColumns + `
	FROM request_usage
	WHERE ts >= ?
	GROUP BY +model, speed, inference_geo, long_prompt`

// UsageSince returns total usage for requests at or after `since`, inclusive.
//
// `since` is an instant, not a date: the caller decides where a local calendar
// day begins. Timestamps are stored as UTC unix seconds, so no timezone
// arithmetic happens in SQL.
func (s *Snapshot) UsageSince(ctx context.Context, since time.Time) (Usage, error) {
	var total Usage
	groups, err := s.usageGroups(ctx, 0, usageSinceQuery, since.UTC().Unix())
	for _, g := range groups {
		total.Add(g.Usage)
	}
	return total, err
}
