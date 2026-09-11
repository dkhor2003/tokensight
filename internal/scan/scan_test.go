package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/store"
)

// TestRunIsIdempotent is the end-to-end version of the guarantee: scan the
// same tree twice, get the same database. This is what `scan` promises on its
// help text, and the property a user checks by running it twice.
func TestRunIsIdempotent(t *testing.T) {
	ctx := context.Background()
	cfg, st := testEnv(t, "../parser/testdata/claude-code/session.jsonl")

	first, err := Run(ctx, cfg, st)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	cc := toolReport(t, first, model.ToolClaudeCode)
	if cc.FilesScanned != 1 {
		t.Fatalf("files scanned = %d, want 1", cc.FilesScanned)
	}
	if cc.Inserted.UsageInserted != 2 {
		t.Fatalf("usage rows = %d, want 2", cc.Inserted.UsageInserted)
	}

	before := counts(t, st)

	second, err := Run(ctx, cfg, st)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	cc2 := toolReport(t, second, model.ToolClaudeCode)
	if cc2.Inserted.TurnsInserted != 0 || cc2.Inserted.UsageInserted != 0 || cc2.Inserted.ToolCallsInserted != 0 {
		t.Errorf("re-scan inserted %+v, want all zero", cc2.Inserted)
	}

	after := counts(t, st)
	for table, n := range before {
		if after[table] != n {
			t.Errorf("%s: %d rows before re-scan, %d after", table, n, after[table])
		}
	}
}

// TestRunMissingLogDir: a tool that isn't installed is a normal state, not an
// error. It must be reported rather than silently looking like zero spend.
func TestRunMissingLogDir(t *testing.T) {
	cfg, st := testEnv(t)
	cfg.LogDirs[model.ToolClaudeCode] = filepath.Join(t.TempDir(), "does-not-exist")

	rep, err := Run(context.Background(), cfg, st)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	cc := toolReport(t, rep, model.ToolClaudeCode)
	if !cc.DirMissing {
		t.Error("DirMissing = false, want true for an absent log dir")
	}
	if len(cc.Errs) != 0 {
		t.Errorf("errors = %v, want none", cc.Errs)
	}
}

func TestRunCanceledContext(t *testing.T) {
	cfg, st := testEnv(t, "../parser/testdata/claude-code/session.jsonl")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := Run(ctx, cfg, st); err == nil {
		t.Error("Run with a canceled context returned nil, want context.Canceled")
	}
}

// testEnv builds a config pointing at a temp log dir seeded with the given
// fixtures, plus a temp database.
func testEnv(t *testing.T, fixtures ...string) (*config.Config, *store.Store) {
	t.Helper()

	logDir := t.TempDir()
	for _, src := range fixtures {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read fixture %s: %v", src, err)
		}
		dst := filepath.Join(logDir, "project-a", filepath.Base(src))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{LogDirs: map[string]string{
		model.ToolClaudeCode: logDir,
		model.ToolCodex:      filepath.Join(t.TempDir(), "no-codex"),
	}}
	return cfg, st
}

func toolReport(t *testing.T, rep Report, tool string) ToolReport {
	t.Helper()
	for _, tr := range rep.Tools {
		if tr.Tool == tool {
			return tr
		}
	}
	t.Fatalf("no report for tool %s", tool)
	return ToolReport{}
}

func counts(t *testing.T, st *store.Store) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, table := range []string{"turns", "request_usage", "tool_calls"} {
		n, err := st.CountRows(context.Background(), table)
		if err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table] = n
	}
	return out
}
