// Package store is the only package that opens a SQLite connection. Every
// read and write goes through here so that pragmas, transactions and the
// idempotency guarantees live in one place.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	st := &Store{db: db}
	if err := st.migrate(context.Background(), path); err != nil {
		db.Close()
		return nil, err
	}
	return st, nil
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

	// File, when set, records that this file has been parsed — its size and
	// mtime for change detection, its skipped-line counts for the health
	// metrics.
	//
	// It travels with the rows rather than being written separately so the two
	// commit atomically. Written after the rows and it could be lost on a
	// crash, costing only a redundant re-parse; written before, or in its own
	// transaction, a crash in between would leave the file marked done with its
	// rows missing — and change detection would never look at it again.
	File *FileState

	// Overwrite replaces rows that already exist instead of keeping them. Set
	// when a newer parser re-reads a file, which is the only time the same key
	// can legitimately carry different values.
	//
	// shortcut: a row the newer parser no longer produces is left behind;
	// delete by file if a parser fix ever needs to remove rows.
	Overwrite bool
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
// Unless b.Overwrite is set, every statement is INSERT ... ON CONFLICT DO NOTHING against a primary key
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

	projects, err := sessionProjects(ctx, tx, b)
	if err != nil {
		return res, err
	}

	turnStmt, err := prepareInsert(ctx, tx, b.Overwrite, "turns",
		"uuid", "request_id", "session_id", "tool", "model", "project", "role", "is_sidechain", "ts")
	if err != nil {
		return res, fmt.Errorf("prepare turns insert: %w", err)
	}
	defer turnStmt.Close()

	for _, t := range b.Turns {
		n, err := turnStmt.exec(ctx,
			t.UUID, nullStr(t.RequestID), t.SessionID, t.Tool, nullStr(t.Model),
			projectFor(projects, t.SessionID, t.Project), t.Role,
			boolInt(t.IsSidechain), t.Timestamp.UTC().Unix())
		if err != nil {
			return res, fmt.Errorf("insert turn %s: %w", t.UUID, err)
		}
		res.TurnsInserted += n
	}

	usageStmt, err := prepareInsert(ctx, tx, b.Overwrite, "request_usage",
		"request_id", "session_id", "tool", "model", "project", "ts",
		"input_tokens", "output_tokens", "cache_read_tokens",
		"cache_write_5m_tokens", "cache_write_1h_tokens",
		"speed", "inference_geo")
	if err != nil {
		return res, fmt.Errorf("prepare usage insert: %w", err)
	}
	defer usageStmt.Close()

	for _, u := range b.Usage {
		n, err := usageStmt.exec(ctx,
			u.RequestID, u.SessionID, u.Tool, nullStr(u.Model),
			projectFor(projects, u.SessionID, u.Project),
			u.Timestamp.UTC().Unix(), u.InputTokens, u.OutputTokens,
			u.CacheReadTokens, u.CacheWrite5mTokens, u.CacheWrite1hTokens,
			u.Speed, u.InferenceGeo)
		if err != nil {
			return res, fmt.Errorf("insert usage %s: %w", u.RequestID, err)
		}
		res.UsageInserted += n
	}

	callStmt, err := prepareInsert(ctx, tx, b.Overwrite, "tool_calls",
		"id", "turn_uuid", "tool", "ts", "agent_tool")
	if err != nil {
		return res, fmt.Errorf("prepare tool_calls insert: %w", err)
	}
	defer callStmt.Close()

	for _, c := range b.ToolCalls {
		n, err := callStmt.exec(ctx,
			c.ID, c.TurnUUID, c.Tool, c.Timestamp.UTC().Unix(), c.AgentTool)
		if err != nil {
			return res, fmt.Errorf("insert tool call %s: %w", c.ID, err)
		}
		res.ToolCallsInserted += n
	}

	if b.File != nil {
		if err := upsertFileState(ctx, tx, *b.File); err != nil {
			return res, err
		}
	}

	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// insertStmt inserts a row, optionally replacing the one already there.
type insertStmt struct {
	insert  *sql.Stmt
	replace *sql.Stmt // nil unless overwriting
}

// prepareInsert builds the statements for one table. cols[0] is the primary
// key; table and column names are constants in this file, never input.
func prepareInsert(ctx context.Context, tx *sql.Tx, overwrite bool, table string, cols ...string) (*insertStmt, error) {
	query := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (?" +
		strings.Repeat(", ?", len(cols)-1) + ") ON CONFLICT (" + cols[0] + ") DO "

	var s insertStmt
	var err error
	if s.insert, err = tx.PrepareContext(ctx, query+"NOTHING"); err != nil {
		return nil, err
	}
	if overwrite {
		set := make([]string, 0, len(cols)-1)
		for _, c := range cols[1:] {
			set = append(set, c+" = excluded."+c)
		}
		if s.replace, err = tx.PrepareContext(ctx, query+"UPDATE SET "+strings.Join(set, ", ")); err != nil {
			s.insert.Close()
			return nil, err
		}
	}
	return &s, nil
}

// exec returns the number of NEW rows. A replaced row counts as zero, so an
// upgrade's re-read is not reported to the user as new activity.
func (s *insertStmt) exec(ctx context.Context, args ...any) (int64, error) {
	r, err := s.insert.ExecContext(ctx, args...)
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 && s.replace != nil {
		_, err = s.replace.ExecContext(ctx, args...)
	}
	return n, err
}

func (s *insertStmt) Close() {
	s.insert.Close()
	if s.replace != nil {
		s.replace.Close()
	}
}

// sessionProjects maps each session in the batch to the project it started in.
//
// A record's own working directory follows the agent's `cd`, so taking it at
// face value scatters one session over several projects. Resolved here rather
// than in a parser because a session can span files (subagent logs), and only
// the store sees the ones already read. On a tie the batch wins, so that a newer
// parser can correct a project name.
func sessionProjects(ctx context.Context, tx *sql.Tx, b Batch) (map[string]string, error) {
	type start struct {
		ts      int64
		project string
	}
	first := map[string]start{}
	for _, t := range b.Turns {
		ts := t.Timestamp.UTC().Unix()
		if s, ok := first[t.SessionID]; t.Project != model.ProjectUnknown && (!ok || ts < s.ts) {
			first[t.SessionID] = start{ts, t.Project}
		}
	}

	out := make(map[string]string, len(first))
	for id, s := range first {
		var stored start
		err := tx.QueryRowContext(ctx, `
			SELECT ts, project FROM turns
			WHERE session_id = ? AND project <> ?
			ORDER BY ts, rowid LIMIT 1`, id, model.ProjectUnknown).Scan(&stored.ts, &stored.project)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("look up project of session %s: %w", id, err)
		}
		if err == nil && stored.ts < s.ts {
			s = stored
		}
		out[id] = s.project
	}
	return out, nil
}

// projectFor returns the session's project, or the record's own when the batch
// says nothing better.
func projectFor(projects map[string]string, sessionID, own string) string {
	if p, ok := projects[sessionID]; ok {
		return p
	}
	return own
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
