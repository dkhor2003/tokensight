package store

import (
	"context"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
)

// TestFileStateUnchanged pins the change-detection rule that `watch` leans on.
// A false negative here costs a redundant re-parse; a false positive loses log
// data permanently, so the version case matters as much as the size one.
func TestFileStateUnchanged(t *testing.T) {
	mtime := time.Unix(1_700_000_000, 0)
	base := FileState{Size: 4096, ModTime: mtime, ParserVersion: 1}

	tests := []struct {
		name    string
		size    int64
		modTime time.Time
		version int
		want    bool
	}{
		{"identical", 4096, mtime, 1, true},
		{"sub-second mtime jitter is ignored", 4096, mtime.Add(400 * time.Millisecond), 1, true},
		{"appended to", 8192, mtime.Add(time.Minute), 1, false},
		{"same size, later mtime", 4096, mtime.Add(time.Minute), 1, false},
		{"truncated and rewritten to a different length", 1024, mtime, 1, false},
		// The case that makes a tokensight upgrade safe: a newer parser reads
		// the same bytes differently, so files an older build already read must
		// be read again.
		{"parser was upgraded", 4096, mtime, 2, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := base.Unchanged(tt.size, tt.modTime, tt.version); got != tt.want {
				t.Errorf("Unchanged(%d, %v, %d) = %v, want %v",
					tt.size, tt.modTime, tt.version, got, tt.want)
			}
		})
	}
}

// TestFileStateUpsertReplaces covers the one place in this schema that updates
// rather than ignores a conflict. Skip counts are a fresh observation of the
// same file, so re-parsing must replace them; adding would make
// tokensight_log_lines_skipped_total climb on every pass over a file that
// never changed.
func TestFileStateUpsertReplaces(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	f := FileState{
		Path: "/logs/a.jsonl", Tool: model.ToolClaudeCode,
		Size: 100, ModTime: time.Unix(1_700_000_000, 0),
		ParsedAt: time.Unix(1_700_000_000, 0), ParserVersion: 1,
		SkippedMalformed: 3, SkippedUnknownSchema: 1, PartialTail: true,
	}
	for i := 0; i < 3; i++ {
		if _, err := st.Insert(ctx, Batch{File: &f}); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	states, err := st.FileStates(ctx, model.ToolClaudeCode)
	if err != nil {
		t.Fatalf("file states: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("rows = %d, want 1", len(states))
	}
	got := states["/logs/a.jsonl"]
	if got.SkippedMalformed != 3 || got.SkippedUnknownSchema != 1 {
		t.Errorf("skips = %d malformed / %d unknown after 3 parses, want 3 / 1 (replaced, not accumulated)",
			got.SkippedMalformed, got.SkippedUnknownSchema)
	}
	if !got.PartialTail {
		t.Error("PartialTail = false, want true")
	}

	// A later parse of a file that has since been completed clears the flag.
	f.PartialTail = false
	f.Size = 250
	if _, err := st.Insert(ctx, Batch{File: &f}); err != nil {
		t.Fatalf("insert after completion: %v", err)
	}
	states, err = st.FileStates(ctx, model.ToolClaudeCode)
	if err != nil {
		t.Fatalf("file states: %v", err)
	}
	if states["/logs/a.jsonl"].PartialTail {
		t.Error("PartialTail stayed true after the record completed")
	}
	if got := states["/logs/a.jsonl"].Size; got != 250 {
		t.Errorf("size = %d, want 250", got)
	}
}

// TestFileStateRollsBackWithItsRows is the durability argument for carrying
// the file state inside Insert's transaction.
//
// If a file could be marked parsed while its rows failed to land, incremental
// scanning would see an unchanged size and mtime on the next pass, skip the
// file, and the records in it would be lost for good. A trigger stands in for
// the real failure modes (a full disk, a killed process mid-commit).
func TestFileStateRollsBackWithItsRows(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_tool_calls BEFORE INSERT ON tool_calls
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	batch := sampleBatch()
	batch.File = &FileState{
		Path: "/logs/doomed.jsonl", Tool: model.ToolClaudeCode,
		Size: 1, ModTime: time.Unix(1, 0), ParsedAt: time.Unix(1, 0), ParserVersion: 1,
	}

	if _, err := st.Insert(ctx, batch); err == nil {
		t.Fatal("Insert succeeded despite a failing tool_calls write")
	}

	states, err := st.FileStates(ctx, model.ToolClaudeCode)
	if err != nil {
		t.Fatalf("file states: %v", err)
	}
	if _, ok := states["/logs/doomed.jsonl"]; ok {
		t.Error("file recorded as parsed although its rows rolled back; " +
			"the next incremental scan would skip it and lose the records")
	}

	// The turns and usage from the same batch must be gone too, or a partial
	// file would be stored under a file that looks unparsed.
	for _, table := range []string{"turns", "request_usage", "tool_calls"} {
		n, err := st.CountRows(ctx, table)
		if err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s has %d rows after a rolled-back batch, want 0", table, n)
		}
	}
}

// TestMarkParsePassIsPerTool: each tool's liveness is independent, so a broken
// Codex parser cannot be masked by a healthy Claude Code one.
func TestMarkParsePassIsPerTool(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	early := time.Unix(1_700_000_000, 0).UTC()
	late := early.Add(time.Hour)

	if err := st.MarkParsePass(ctx, model.ToolClaudeCode, early); err != nil {
		t.Fatalf("mark claude-code: %v", err)
	}
	if err := st.MarkParsePass(ctx, model.ToolCodex, late); err != nil {
		t.Fatalf("mark codex: %v", err)
	}
	// A second pass moves only its own tool forward.
	if err := st.MarkParsePass(ctx, model.ToolClaudeCode, late); err != nil {
		t.Fatalf("re-mark claude-code: %v", err)
	}

	health, err := st.ParseHealth(ctx, time.Now())
	if err != nil {
		t.Fatalf("parse health: %v", err)
	}
	if len(health) != 2 {
		t.Fatalf("health rows = %d, want 2", len(health))
	}
	// ParseHealth orders by tool: claude-code, then codex.
	for _, h := range health {
		if !h.LastSuccess.Equal(late) {
			t.Errorf("%s last success = %v, want %v", h.Tool, h.LastSuccess, late)
		}
	}
}

// TestParseHealthTruncationNeedsASettledFile is the rule that keeps
// reason="truncated" meaningful. A live session's log ends mid-record all the
// time; only one that stopped changing has a line that will never complete.
func TestParseHealthTruncationNeedsASettledFile(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	now := time.Unix(1_700_000_000, 0).UTC()
	files := []FileState{
		{Path: "/logs/live.jsonl", Tool: model.ToolClaudeCode, Size: 1,
			ModTime: now.Add(-10 * time.Second), ParsedAt: now, ParserVersion: 1, PartialTail: true},
		{Path: "/logs/abandoned.jsonl", Tool: model.ToolClaudeCode, Size: 1,
			ModTime: now.Add(-2 * time.Hour), ParsedAt: now, ParserVersion: 1, PartialTail: true},
	}
	for _, f := range files {
		if _, err := st.Insert(ctx, Batch{File: &f}); err != nil {
			t.Fatalf("insert %s: %v", f.Path, err)
		}
	}

	tests := []struct {
		name   string
		cutoff time.Time
		want   int64
	}{
		{"five minutes: only the abandoned file counts", now.Add(-5 * time.Minute), 1},
		{"a cutoff older than both: neither counts", now.Add(-3 * time.Hour), 0},
		{"a cutoff newer than both: both count", now, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			health, err := st.ParseHealth(ctx, tt.cutoff)
			if err != nil {
				t.Fatalf("parse health: %v", err)
			}
			if len(health) != 1 {
				t.Fatalf("health rows = %d, want 1", len(health))
			}
			if got := health[0].Skipped[model.SkipTruncated]; got != tt.want {
				t.Errorf("truncated = %d, want %d", got, tt.want)
			}
		})
	}
}
