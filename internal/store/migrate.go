package store

import (
	"context"
	"fmt"
	"os"
)

// migrations run once each, in order, after schema.sql. PRAGMA user_version
// records how many have been applied, so entries are append-only: never edit or
// reorder one that has shipped.
//
// They live here and not in schema.sql because that file runs on every Open,
// where a repeated ALTER TABLE ADD COLUMN is an error.
var migrations = []string{
	// 1: file every record under the project its session started in. The parser
	// used to take each record's own working directory, so `cd docker` turned
	// one session into two projects. Mirrors sessionProjects.
	`CREATE TEMP TABLE session_project AS
		SELECT session_id, project FROM (
			SELECT session_id, project,
			       ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY ts, rowid) AS n
			FROM turns WHERE project <> 'unknown')
		WHERE n = 1;
	CREATE UNIQUE INDEX temp.idx_session_project ON session_project (session_id);
	UPDATE turns SET project = sp.project
		FROM session_project sp
		WHERE sp.session_id = turns.session_id AND turns.project <> sp.project;
	UPDATE request_usage SET project = sp.project
		FROM session_project sp
		WHERE sp.session_id = request_usage.session_id AND request_usage.project <> sp.project;
	DROP TABLE session_project;`,

	// 2: what else decides a request's price, plus the index behind the budget
	// gauge.
	//
	// The index covers every column usageSinceQuery reads, because a plain (ts)
	// index is ignored by the planner. Measured on 400k rows over a one-day
	// window: 100ms without covering, 1.5ms with. The cost is a database larger
	// by roughly the size of request_usage, paid to keep a scrape proportional
	// to the budget window instead of to all history.
	//
	// DROP first: development builds created a narrower idx_usage_ts.
	`ALTER TABLE request_usage ADD COLUMN speed TEXT NOT NULL DEFAULT '';
	ALTER TABLE request_usage ADD COLUMN inference_geo TEXT NOT NULL DEFAULT '';
	DROP INDEX IF EXISTS idx_usage_ts;
	CREATE INDEX idx_usage_ts ON request_usage (
		ts, model, speed, inference_geo, input_tokens, output_tokens,
		cache_read_tokens, cache_write_5m_tokens, cache_write_1h_tokens);`,
}

// migrate applies pending migrations in one transaction, first copying a
// database that holds data to <path>.v<version>.bak. The logs behind older rows
// are usually gone by now, so the database cannot be rebuilt from them.
func (s *Store) migrate(ctx context.Context, path string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer conn.Close() //nolint:errcheck // returns the connection to the pool

	version := func() (v int, err error) {
		err = conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
		return v, err
	}
	from, err := version()
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if from >= len(migrations) {
		return nil
	}

	var hasData bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM turns) OR EXISTS (SELECT 1 FROM request_usage)").Scan(&hasData); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	backup := fmt.Sprintf("%s.v%d.bak", path, from)
	partial := fmt.Sprintf("%s.%d.tmp", backup, os.Getpid())
	if hasData {
		// VACUUM INTO, not a file copy: a copy would miss rows still in the WAL.
		// It cannot run inside a transaction, hence the re-check below.
		defer os.Remove(partial) //nolint:errcheck // gone already on success
		if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", partial); err != nil {
			return fmt.Errorf("back up database before migrating: %w", err)
		}
	}

	// IMMEDIATE takes the write lock up front, so a `scan` and a `watch`
	// starting together cannot both apply the same migration.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("lock database for migration: %w", err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck // no-op after COMMIT

	now, err := version()
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if now != from {
		return nil // another process migrated while we were backing up
	}
	if hasData {
		if err := os.Rename(partial, backup); err != nil {
			return fmt.Errorf("save database backup: %w", err)
		}
	}
	for i, m := range migrations[from:] {
		if _, err := conn.ExecContext(ctx, m); err != nil {
			return fmt.Errorf("apply migration %d: %w", from+i+1, err)
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}
