// Package store is the only package that opens a SQLite connection. Every
// read and write goes through here so that pragmas, transactions and the
// idempotency guarantees live in one place.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"

	_ "modernc.org/sqlite" // pure-Go driver; keeps CGO_ENABLED=0 builds working
)

//go:embed schema.sql
var schemaSQL string

// Store wraps the database handle.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the SQLite database at path and applies the
// schema. Parent directories are created.
//
// WAL is enabled so a long-running `watch` holding the database open does not
// block a concurrent `scan`, and busy_timeout gives the loser of a write race
// five seconds to retry instead of failing instantly with SQLITE_BUSY.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir %s: %w", dir, err)
		}
	}

	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}

	// modernc's driver is not safe to use from many connections against one
	// file for writes; one connection plus busy_timeout keeps writes serial
	// and avoids "database is locked" under concurrent scan/watch.
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(context.Background(), schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for packages in this repo that need raw reads
// (metrics). Writes should still go through the methods here.
func (s *Store) DB() *sql.DB { return s.db }

// Batch is one parsed file's worth of rows, ready to insert.
type Batch struct {
	Turns     []model.Turn
	Usage     []model.RequestUsage
	ToolCalls []model.ToolCall
}

// InsertResult reports what a batch actually changed, which is how `scan`
// distinguishes a first run from a re-scan.
type InsertResult struct {
	TurnsInserted     int64
	UsageInserted     int64
	ToolCallsInserted int64
}

// Insert writes a batch in a single transaction.
//
// Every statement is INSERT ... ON CONFLICT DO NOTHING against a primary key
// that is stable across runs (record UUID, request ID, tool-use ID), so
// re-scanning the same logs inserts zero rows rather than double-counting.
// A partially-written file is therefore safe to re-read: rows already stored
// are skipped and only the newly-appended tail lands.
func (s *Store) Insert(ctx context.Context, b Batch) (InsertResult, error) {
	var res InsertResult

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful Commit

	turnStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO turns (uuid, request_id, session_id, tool, model, project, role, is_sidechain, ts)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (uuid) DO NOTHING`)
	if err != nil {
		return res, fmt.Errorf("prepare turns insert: %w", err)
	}
	defer turnStmt.Close()

	for _, t := range b.Turns {
		r, err := turnStmt.ExecContext(ctx,
			t.UUID, nullStr(t.RequestID), t.SessionID, t.Tool, nullStr(t.Model),
			t.Project, t.Role, boolInt(t.IsSidechain), t.Timestamp.UTC().Unix())
		if err != nil {
			return res, fmt.Errorf("insert turn %s: %w", t.UUID, err)
		}
		n, _ := r.RowsAffected()
		res.TurnsInserted += n
	}

	usageStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO request_usage (
			request_id, session_id, tool, model, project, ts,
			input_tokens, output_tokens, cache_read_tokens,
			cache_write_5m_tokens, cache_write_1h_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (request_id) DO NOTHING`)
	if err != nil {
		return res, fmt.Errorf("prepare usage insert: %w", err)
	}
	defer usageStmt.Close()

	for _, u := range b.Usage {
		r, err := usageStmt.ExecContext(ctx,
			u.RequestID, u.SessionID, u.Tool, nullStr(u.Model), u.Project,
			u.Timestamp.UTC().Unix(), u.InputTokens, u.OutputTokens,
			u.CacheReadTokens, u.CacheWrite5mTokens, u.CacheWrite1hTokens)
		if err != nil {
			return res, fmt.Errorf("insert usage %s: %w", u.RequestID, err)
		}
		n, _ := r.RowsAffected()
		res.UsageInserted += n
	}

	callStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO tool_calls (id, turn_uuid, tool, ts, agent_tool)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (id) DO NOTHING`)
	if err != nil {
		return res, fmt.Errorf("prepare tool_calls insert: %w", err)
	}
	defer callStmt.Close()

	for _, c := range b.ToolCalls {
		r, err := callStmt.ExecContext(ctx,
			c.ID, c.TurnUUID, c.Tool, c.Timestamp.UTC().Unix(), c.AgentTool)
		if err != nil {
			return res, fmt.Errorf("insert tool call %s: %w", c.ID, err)
		}
		n, _ := r.RowsAffected()
		res.ToolCallsInserted += n
	}

	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// ProjectSummary is one row of the `report` table.
type ProjectSummary struct {
	Tool     string
	Project  string
	Sessions int64
	Requests int64
	ToolCall int64

	InputTokens        int64
	OutputTokens       int64
	CacheReadTokens    int64
	CacheWrite5mTokens int64
	CacheWrite1hTokens int64

	FirstSeen time.Time
	LastSeen  time.Time
}

// TotalTokens sums every token type in the row.
func (p ProjectSummary) TotalTokens() int64 {
	return p.InputTokens + p.OutputTokens + p.CacheReadTokens +
		p.CacheWrite5mTokens + p.CacheWrite1hTokens
}

// Summarize returns per-(tool, project) totals.
//
// Tradeoff: three small aggregates joined in Go rather than one wide query
// with correlated subqueries. Session and tool-call counts live at different
// grains from usage, so a single join would fan rows out and inflate the
// token sums — the classic way this kind of report goes quietly wrong. Three
// indexed scans over a local SQLite file is the cheaper mistake.
func (s *Store) Summarize(ctx context.Context) ([]ProjectSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tool, project,
		       COUNT(*)                        AS requests,
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_5m_tokens), 0),
		       COALESCE(SUM(cache_write_1h_tokens), 0),
		       MIN(ts), MAX(ts)
		FROM request_usage
		GROUP BY tool, project`)
	if err != nil {
		return nil, fmt.Errorf("query usage summary: %w", err)
	}
	defer rows.Close()

	byKey := map[string]*ProjectSummary{}
	var order []string
	for rows.Next() {
		var p ProjectSummary
		var first, last int64
		if err := rows.Scan(&p.Tool, &p.Project, &p.Requests,
			&p.InputTokens, &p.OutputTokens, &p.CacheReadTokens,
			&p.CacheWrite5mTokens, &p.CacheWrite1hTokens, &first, &last); err != nil {
			return nil, fmt.Errorf("scan usage summary: %w", err)
		}
		p.FirstSeen = time.Unix(first, 0).UTC()
		p.LastSeen = time.Unix(last, 0).UTC()
		k := p.Tool + "\x00" + p.Project
		byKey[k] = &p
		order = append(order, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage summary: %w", err)
	}

	// Distinct sessions per (tool, project) — from turns, because a session
	// with no assistant request still happened.
	sessRows, err := s.db.QueryContext(ctx, `
		SELECT tool, project, COUNT(DISTINCT session_id)
		FROM turns GROUP BY tool, project`)
	if err != nil {
		return nil, fmt.Errorf("query session counts: %w", err)
	}
	defer sessRows.Close()
	for sessRows.Next() {
		var tool, project string
		var n int64
		if err := sessRows.Scan(&tool, &project, &n); err != nil {
			return nil, fmt.Errorf("scan session counts: %w", err)
		}
		k := tool + "\x00" + project
		if p, ok := byKey[k]; ok {
			p.Sessions = n
		} else {
			byKey[k] = &ProjectSummary{Tool: tool, Project: project, Sessions: n}
			order = append(order, k)
		}
	}
	if err := sessRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session counts: %w", err)
	}

	// Tool calls join through turns to reach project; tool_calls itself
	// carries only `tool`, since project would be a third denormalized column
	// serving nothing but this one report row.
	callRows, err := s.db.QueryContext(ctx, `
		SELECT t.tool, t.project, COUNT(*)
		FROM tool_calls c JOIN turns t ON t.uuid = c.turn_uuid
		GROUP BY t.tool, t.project`)
	if err != nil {
		return nil, fmt.Errorf("query tool call counts: %w", err)
	}
	defer callRows.Close()
	for callRows.Next() {
		var tool, project string
		var n int64
		if err := callRows.Scan(&tool, &project, &n); err != nil {
			return nil, fmt.Errorf("scan tool call counts: %w", err)
		}
		if p, ok := byKey[tool+"\x00"+project]; ok {
			p.ToolCall = n
		}
	}
	if err := callRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tool call counts: %w", err)
	}

	out := make([]ProjectSummary, 0, len(order))
	seen := map[string]bool{}
	for _, k := range order {
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, *byKey[k])
	}
	return out, nil
}

// CountRows returns the row count of a known table, for tests and `scan`
// output. The table name is validated against a whitelist because it cannot
// be a bound parameter.
func (s *Store) CountRows(ctx context.Context, table string) (int64, error) {
	switch table {
	case "turns", "request_usage", "tool_calls":
	default:
		return 0, fmt.Errorf("unknown table %q", table)
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		return 0, fmt.Errorf("count %s: %w", table, err)
	}
	return n, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
