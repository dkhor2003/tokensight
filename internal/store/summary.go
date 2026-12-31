package store

import (
	"context"
	"database/sql/driver"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

// Values for SummaryOptions.By.
const (
	ByProject = "project"
	ByModel   = "model"
	ByDay     = "day"
	BySession = "session"
)

// summaryKeys maps each grouping to its SQL expression, which must be valid
// over both `turns` and `request_usage`. Also the whitelist: By is user input
// and is never interpolated itself.
var summaryKeys = map[string]string{
	ByProject: `project`,
	ByModel:   `COALESCE(model, '')`,
	ByDay:     `local_day(ts)`,
	BySession: `project || '/' || session_id`,
}

// local_day is a Go function because this driver's own 'localtime' modifier does
// not follow time.Local, which is what the budget gauge uses to find midnight.
func init() {
	sqlite.MustRegisterScalarFunction("local_day", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			ts, ok := args[0].(int64)
			if !ok {
				return nil, fmt.Errorf("local_day: want unix seconds, got %T", args[0])
			}
			return time.Unix(ts, 0).Format(time.DateOnly), nil
		})
}

// SummaryOptions selects what a summary covers. The zero value is all history,
// by project.
type SummaryOptions struct {
	By    string
	Since time.Time
}

// SummaryRow is one row of the report.
type SummaryRow struct {
	Tool      string `json:"tool"`
	Key       string `json:"key"` // project, model, day or project/session, per SummaryOptions.By
	Sessions  int64  `json:"sessions"`
	ToolCalls int64  `json:"tool_calls"`
	Usage
}

// TotalTokens sums every token type in the row.
func (r SummaryRow) TotalTokens() int64 {
	return r.Tokens.Input + r.Tokens.Output + r.Tokens.CacheRead +
		r.Tokens.CacheWrite5m + r.Tokens.CacheWrite1h
}

// UnpricedModel is a model with requests that internal/pricing has no rate for.
//
// The count is requests, not log records, even though the metric built on it is
// named tokensight_unpriced_turns_total — the name is the Grafana contract, but
// counting records would inflate it by ~1.83x.
type UnpricedModel struct {
	Tool     string `json:"tool"`
	Model    string `json:"model"` // empty means the log carried no model ID at all
	Requests int64  `json:"requests"`
}

// Summary is everything `report` prints.
type Summary struct {
	Rows  []SummaryRow `json:"rows"`
	Total SummaryRow   `json:"total"`

	// Unpriced is empty when every stored request has a rate. Anything here
	// means the cost figures are low by an unknown amount.
	Unpriced []UnpricedModel `json:"unpriced"`
}

// Summarize returns usage, session and tool-call totals for each group.
//
// Tradeoff: separate small aggregates joined in Go rather than one wide query.
// Session and tool-call counts live at different grains from usage, so a single
// join would fan rows out and inflate the token sums.
//
// A Snapshot method because those aggregates must describe the same instant
// even while a `watch` is writing.
func (s *Snapshot) Summarize(ctx context.Context, opts SummaryOptions) (Summary, error) {
	// Non-nil so that JSON output says [] rather than null.
	sum := Summary{Rows: []SummaryRow{}, Unpriced: []UnpricedModel{}}

	if opts.By == "" {
		opts.By = ByProject
	}
	key, ok := summaryKeys[opts.By]
	if !ok {
		return sum, fmt.Errorf("cannot group by %q: want project, model, day or session", opts.By)
	}
	since := opts.Since.Unix() // the zero time is before every record

	groups, err := s.usageGroups(ctx, 2, `
		SELECT tool, `+key+` AS k, `+usageColumns+`
		FROM request_usage WHERE ts >= ?
		GROUP BY tool, k, model, speed, inference_geo, long_prompt
		ORDER BY tool, k, COALESCE(model, '')`, since)
	if err != nil {
		return sum, err
	}

	type id struct{ tool, key string }
	index := map[id]int{} // position in sum.Rows
	row := func(tool, key string) *SummaryRow {
		i, ok := index[id{tool, key}]
		if !ok {
			i = len(sum.Rows)
			index[id{tool, key}] = i
			sum.Rows = append(sum.Rows, SummaryRow{Tool: tool, Key: key})
		}
		return &sum.Rows[i]
	}
	unpriced := map[id]int{} // position in sum.Unpriced

	for _, g := range groups {
		row(g.labels[0], g.labels[1]).Add(g.Usage)
		sum.Total.Add(g.Usage)
		if g.UnpricedRequests > 0 {
			k := id{g.labels[0], g.model}
			i, ok := unpriced[k]
			if !ok {
				i = len(sum.Unpriced)
				unpriced[k] = i
				sum.Unpriced = append(sum.Unpriced, UnpricedModel{Tool: k.tool, Model: k.key})
			}
			sum.Unpriced[i].Requests += g.UnpricedRequests
		}
	}

	// Sessions come from turns, because one with no API request still happened.
	// By model that would list user messages, which have none, as a model.
	sessions := "turns"
	if opts.By == ByModel {
		sessions = "request_usage"
	}
	if err := s.counts(ctx, `
		SELECT tool, `+key+` AS k, COUNT(DISTINCT session_id)
		FROM `+sessions+` WHERE ts >= ?
		GROUP BY tool, k ORDER BY tool, k`, since, func(tool, key string, n int64) {
		row(tool, key).Sessions = n
	}); err != nil {
		return sum, err
	}

	// Through turns, since tool_calls carries only `tool`.
	if err := s.counts(ctx, `
		SELECT t.tool, t.k, COUNT(*)
		FROM (SELECT uuid, tool, `+key+` AS k FROM turns WHERE ts >= ?) t
		JOIN tool_calls c ON c.turn_uuid = t.uuid
		GROUP BY t.tool, t.k ORDER BY t.tool, t.k`, since, func(tool, key string, n int64) {
		row(tool, key).ToolCalls = n
		sum.Total.ToolCalls += n
	}); err != nil {
		return sum, err
	}

	// Counted on its own: a session that spans two days or two models is in two
	// rows, so adding the rows up would count it twice.
	if err := s.q.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT session_id) FROM turns WHERE ts >= ?`, since).Scan(&sum.Total.Sessions); err != nil {
		return sum, fmt.Errorf("count sessions: %w", err)
	}
	return sum, nil
}

// counts runs a (tool, key, count) query.
func (s *Snapshot) counts(ctx context.Context, query string, since int64, fn func(tool, key string, n int64)) error {
	rows, err := s.q.QueryContext(ctx, query, since)
	if err != nil {
		return fmt.Errorf("query counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var tool, key string
		var n int64
		if err := rows.Scan(&tool, &key, &n); err != nil {
			return fmt.Errorf("scan counts: %w", err)
		}
		fn(tool, key, n)
	}
	return rows.Err()
}

// Summarize is Snapshot.Summarize in a snapshot of its own.
func (s *Store) Summarize(ctx context.Context, opts SummaryOptions) (Summary, error) {
	var sum Summary
	err := s.View(ctx, func(snap *Snapshot) error {
		var err error
		sum, err = snap.Summarize(ctx, opts)
		return err
	})
	return sum, err
}
