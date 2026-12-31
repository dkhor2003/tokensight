package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/store"
)

// TestRunIsIdempotent is the end-to-end version of the guarantee: scan the
// same tree twice, get the same database. This is what `scan` promises on its
// help text, and the property a user checks by running it twice.
//
// The re-scan runs with Full set, so the file really is re-parsed and the
// dedupe keys are what produce zero inserts. An incremental re-scan would pass
// this test by never opening the file, which proves something weaker.
func TestRunIsIdempotent(t *testing.T) {
	ctx := context.Background()
	cfg, st := testEnv(t, "../parser/testdata/claude-code/session.jsonl")

	first, err := Run(ctx, cfg, st, Options{})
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

	second, err := Run(ctx, cfg, st, Options{Full: true})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	cc2 := toolReport(t, second, model.ToolClaudeCode)
	if cc2.FilesScanned != 1 {
		t.Fatalf("--full re-scan parsed %d file(s), want 1", cc2.FilesScanned)
	}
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

// TestRunCorrectsRowsFromOlderParser: a parser fix must reach rows an older
// version already stored, on a --full pass as well as a normal one.
func TestRunCorrectsRowsFromOlderParser(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			ctx := context.Background()
			cfg, st := testEnv(t, "../parser/testdata/claude-code/session.jsonl")
			if _, err := Run(ctx, cfg, st, Options{}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB().Exec(`UPDATE request_usage SET speed = 'wrong';
				UPDATE scan_files SET parser_version = 0`); err != nil {
				t.Fatal(err)
			}
			if _, err := Run(ctx, cfg, st, Options{Full: full}); err != nil {
				t.Fatal(err)
			}
			var wrong int
			if err := st.DB().QueryRow(`SELECT COUNT(*) FROM request_usage WHERE speed = 'wrong'`).Scan(&wrong); err != nil {
				t.Fatal(err)
			}
			if wrong != 0 {
				t.Errorf("%d row(s) kept the older parser's value", wrong)
			}
		})
	}
}

// TestRunMissingLogDir: a tool that isn't installed is a normal state, not an
// error. It must be reported rather than silently looking like zero spend.
func TestRunMissingLogDir(t *testing.T) {
	cfg, st := testEnv(t)
	cfg.LogDirs[model.ToolClaudeCode] = filepath.Join(t.TempDir(), "does-not-exist")

	rep, err := Run(context.Background(), cfg, st, Options{})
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

	if _, err := Run(ctx, cfg, st, Options{}); err == nil {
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

// TestRunSkipsUnchangedFiles is what makes `watch` affordable: a pass over a
// tree where nothing moved must not re-read any of it.
func TestRunSkipsUnchangedFiles(t *testing.T) {
	ctx := context.Background()
	cfg, st := testEnv(t, "../parser/testdata/claude-code/session.jsonl")

	if _, err := Run(ctx, cfg, st, Options{}); err != nil {
		t.Fatalf("first run: %v", err)
	}

	second, err := Run(ctx, cfg, st, Options{})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	cc := toolReport(t, second, model.ToolClaudeCode)

	if cc.FilesScanned != 0 {
		t.Errorf("files re-parsed = %d, want 0 (nothing changed)", cc.FilesScanned)
	}
	if cc.FilesUnchanged != 1 {
		t.Errorf("files skipped = %d, want 1", cc.FilesUnchanged)
	}
}

// TestRunRereadsAppendedFile is the live-session case end to end: a log file
// whose last line is still being written, then completed.
//
// The partial line must not be stored while it is incomplete (a half-written
// record is not a record), and the following pass must pick it up without
// duplicating anything that came before it — which is only true because the
// whole file is re-read and the UUIDs dedupe.
func TestRunRereadsAppendedFile(t *testing.T) {
	ctx := context.Background()
	cfg, st := testEnv(t)

	logPath := filepath.Join(cfg.LogDir(model.ToolClaudeCode), "project-a", "live.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	complete := assistantRecord("aaaa-1", "req_1", 100)
	partial := assistantRecord("aaaa-2", "req_2", 200)

	// A file mid-append: one complete line, then a record cut off before its
	// newline, exactly as a reader sees a session that is still running.
	truncated := partial[:len(partial)/2]
	if err := os.WriteFile(logPath, []byte(complete+"\n"+truncated), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	first, err := Run(ctx, cfg, st, Options{})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	cc := toolReport(t, first, model.ToolClaudeCode)
	if cc.PartialTails != 1 {
		t.Errorf("partial tails = %d, want 1", cc.PartialTails)
	}
	if cc.Inserted.UsageInserted != 1 {
		t.Errorf("usage rows = %d, want 1 (the partial record is not one)", cc.Inserted.UsageInserted)
	}
	if n := count(t, st, "request_usage"); n != 1 {
		t.Fatalf("stored requests = %d, want 1", n)
	}

	// The session writes the rest of the line.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("reopen log: %v", err)
	}
	if _, err := f.WriteString(partial[len(partial)/2:] + "\n"); err != nil {
		t.Fatalf("append: %v", err)
	}
	f.Close()

	second, err := Run(ctx, cfg, st, Options{})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	cc2 := toolReport(t, second, model.ToolClaudeCode)
	if cc2.FilesScanned != 1 {
		t.Fatalf("grown file was not re-read: scanned %d", cc2.FilesScanned)
	}
	if cc2.PartialTails != 0 {
		t.Errorf("partial tails = %d, want 0 once the line is complete", cc2.PartialTails)
	}
	// One new request, and crucially not a second copy of the first.
	if cc2.Inserted.UsageInserted != 1 {
		t.Errorf("new usage rows = %d, want 1", cc2.Inserted.UsageInserted)
	}
	if n := count(t, st, "request_usage"); n != 2 {
		t.Errorf("stored requests = %d, want 2", n)
	}
	if n := count(t, st, "turns"); n != 2 {
		t.Errorf("stored turns = %d, want 2 (the re-read must not duplicate)", n)
	}
}

// TestRunRecordsParseState covers the state the health metrics read: what was
// parsed, and whether the pass itself completed.
func TestRunRecordsParseState(t *testing.T) {
	ctx := context.Background()
	cfg, st := testEnv(t, "../parser/testdata/claude-code/malformed.jsonl")

	before := time.Now().Add(-time.Second)
	if _, err := Run(ctx, cfg, st, Options{}); err != nil {
		t.Fatalf("run: %v", err)
	}

	states, err := st.FileStates(ctx, model.ToolClaudeCode)
	if err != nil {
		t.Fatalf("file states: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("recorded file states = %d, want 1", len(states))
	}
	for path, fs := range states {
		// Ground truth from the fixture, which the parser tests pin
		// independently: one unparseable line, two records that cannot be
		// stored, and a final line still being appended.
		if fs.SkippedMalformed != 1 {
			t.Errorf("%s: malformed = %d, want 1", path, fs.SkippedMalformed)
		}
		if fs.SkippedUnknownSchema != 2 {
			t.Errorf("%s: unknown schema = %d, want 2", path, fs.SkippedUnknownSchema)
		}
		if !fs.PartialTail {
			t.Errorf("%s: PartialTail = false, want true", path)
		}
		if fs.ParserVersion == 0 {
			t.Errorf("%s: parser version not recorded", path)
		}
	}

	health, err := st.ParseHealth(ctx, time.Now())
	if err != nil {
		t.Fatalf("parse health: %v", err)
	}
	if len(health) != 1 {
		t.Fatalf("health rows = %d, want 1", len(health))
	}
	if health[0].LastSuccess.Before(before) {
		t.Errorf("last successful pass = %v, want at or after %v", health[0].LastSuccess, before)
	}
}

// TestRunMissingLogDirRecordsNoParsePass: a tool that isn't installed must not
// get a last_successful_parse timestamp. A series that ticks forever for a
// tool with no logs is worse than no series — it claims a parser is healthy
// when it has never run.
func TestRunMissingLogDirRecordsNoParsePass(t *testing.T) {
	ctx := context.Background()
	cfg, st := testEnv(t)
	cfg.LogDirs[model.ToolClaudeCode] = filepath.Join(t.TempDir(), "does-not-exist")

	if _, err := Run(ctx, cfg, st, Options{}); err != nil {
		t.Fatalf("run: %v", err)
	}

	health, err := st.ParseHealth(ctx, time.Now())
	if err != nil {
		t.Fatalf("parse health: %v", err)
	}
	if len(health) != 0 {
		t.Errorf("health rows = %+v, want none for an absent log dir", health)
	}
}

// assistantRecord builds one Claude Code assistant log line.
func assistantRecord(uuid, requestID string, outputTokens int) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"requestId":%q,`+
		`"sessionId":"s-live","timestamp":"2025-01-01T00:00:00Z","cwd":"/home/dev/demo",`+
		`"message":{"model":"claude-opus-5","usage":{"input_tokens":1,"output_tokens":%d},`+
		`"content":[{"type":"text","text":"hi"}]}}`, uuid, requestID, outputTokens)
}

func count(t *testing.T, st *store.Store, table string) int64 {
	t.Helper()
	n, err := st.CountRows(context.Background(), table)
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}
