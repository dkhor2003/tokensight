package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
)

// TestMigrateExistingDatabase opens a database written before migrations
// existed: split sessions must be repaired, a backup kept, and a second open
// must do nothing.
func TestMigrateExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schemaSQL + `
		INSERT INTO turns (uuid, session_id, tool, project, role, ts) VALUES
			('u1', 's1', 'claude-code', 'unknown', 'user', 1),
			('u2', 's1', 'claude-code', 'repo', 'user', 2),
			('u3', 's1', 'claude-code', 'docker', 'assistant', 3),
			('u4', 's2', 'claude-code', 'docker', 'assistant', 4);
		INSERT INTO request_usage (request_id, session_id, tool, project, ts) VALUES
			('r1', 's1', 'claude-code', 'docker', 3),
			('r2', 's2', 'claude-code', 'docker', 4);`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	for range 2 {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		for _, tt := range []struct{ table, session, want string }{
			{"turns", "s1", "repo"}, {"request_usage", "s1", "repo"},
			{"turns", "s2", "docker"}, {"request_usage", "s2", "docker"},
		} {
			if got := projectsOf(ctx, t, st, tt.table, tt.session); got != tt.want {
				t.Errorf("%s projects of %s = %q, want %q", tt.table, tt.session, got, tt.want)
			}
		}
		st.Close()
	}

	backup, err := sql.Open("sqlite", path+".v0.bak")
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var project string
	if err := backup.QueryRow(`SELECT project FROM request_usage WHERE request_id = 'r1'`).Scan(&project); err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if project != "docker" {
		t.Errorf("backup project = %q, want the original %q", project, "docker")
	}
	if left, _ := filepath.Glob(path + "*.tmp"); len(left) != 0 {
		t.Errorf("temporary backups left behind: %v", left)
	}
}

// A new database has nothing to lose, so it must not litter a backup file.
func TestMigrateNewDatabaseMakesNoBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := os.Stat(path + ".v0.bak"); !os.IsNotExist(err) {
		t.Errorf("backup of an empty database exists (err = %v)", err)
	}
}

// TestInsertKeepsSessionInOneProject covers the two ways a later record can
// name a different directory: a cd within a file, and a second file.
func TestInsertKeepsSessionInOneProject(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	turn := func(id, project string, ts int64) model.Turn {
		return model.Turn{UUID: id, SessionID: "s1", Tool: model.ToolClaudeCode,
			Project: project, Role: "user", Timestamp: time.Unix(ts, 0)}
	}
	for _, turns := range [][]model.Turn{
		{turn("u1", "repo", 1), turn("u2", "docker", 2)},
		{turn("u3", "docs", 3)},
	} {
		if _, err := st.Insert(ctx, Batch{Turns: turns}); err != nil {
			t.Fatal(err)
		}
	}
	if got := projectsOf(ctx, t, st, "turns", "s1"); got != "repo" {
		t.Errorf("projects = %q, want repo", got)
	}
}

// TestInsertOverwrite: a newer parser's values replace stored ones, a normal
// re-scan's do not, and neither is reported as new activity.
func TestInsertOverwrite(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if _, err := st.Insert(ctx, sampleBatch()); err != nil {
		t.Fatal(err)
	}
	b := sampleBatch()
	b.Usage[0].OutputTokens = 999

	for _, tt := range []struct {
		overwrite bool
		want      int64
	}{{false, 297}, {true, 999}} {
		b.Overwrite = tt.overwrite
		res, err := st.Insert(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		if res != (InsertResult{}) {
			t.Errorf("overwrite=%v reported new rows: %+v", tt.overwrite, res)
		}
		var got int64
		if err := st.db.QueryRow(`SELECT SUM(output_tokens) FROM request_usage`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("overwrite=%v: output tokens = %d, want %d", tt.overwrite, got, tt.want)
		}
	}
}

func projectsOf(ctx context.Context, t *testing.T, st *Store, table, session string) string {
	t.Helper()
	var got string
	if err := st.db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(DISTINCT project) FROM `+table+
		` WHERE session_id = ?`, session).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}
