// Package parser turns each tool's native session log into the shared model
// types. One file per source; add new tools by implementing Parser.
package parser

import (
	"io"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/model"
)

// Parser reads one AI coding tool's logs.
//
// The interface is deliberately at the *file* level rather than the directory
// level: it keeps discovery (walking dirs, skipping non-logs) in one shared
// place, and it means `watch` can later re-read a single appended file
// without a parser knowing anything about incremental reads.
type Parser interface {
	// Tool returns the `tool` label value, e.g. "claude-code".
	Tool() string

	// LogDir returns the directory to walk for this tool's logs.
	LogDir(cfg *config.Config) string

	// LogFileGlob matches log files within LogDir, e.g. "*.jsonl".
	LogFileGlob() string

	// Version is bumped whenever this parser's output changes for the same
	// input — a new field read, a fixed misattribution, a widened schema.
	//
	// It exists because `watch` and `scan` skip files whose size and mtime
	// have not moved since the last parse. A pricing fix is retroactive (cost
	// is recomputed from stored tokens), but a PARSER fix is not: without a
	// version, upgrading tokensight would leave every previously-read file
	// marked done and silently keep the old, wrong rows forever. Bumping this
	// makes the next scan re-read those files and overwrite their rows (see
	// store.Batch.Overwrite). Rows whose log file is gone keep their old values.
	Version() int

	// ParseFile reads one log file to EOF.
	//
	// It returns an error only for I/O failures. Bad *content* — an
	// unparseable line, a record missing required fields, a partial trailing
	// line — is never an error: it is counted in Result.Skipped and parsing
	// continues, because a single corrupt line in a month of logs must not
	// discard the rest. Partial results are acceptable; wrong totals are not.
	ParseFile(r io.Reader, path string) (Result, error)
}

// Result is one file's parsed contents.
//
// Turns, Usage and ToolCalls are three different grains on purpose: a
// provider may write several records per API request (Claude Code does), and
// a single record may contain several parallel tool calls. Collapsing them
// is how token totals get inflated.
type Result struct {
	Turns     []model.Turn
	Usage     []model.RequestUsage
	ToolCalls []model.ToolCall

	// Skipped counts lines dropped, keyed by a closed set of reasons
	// (model.SkipMalformed and friends). Never an error string — this map
	// becomes a Prometheus label.
	Skipped map[string]int

	// Ignored counts well-formed records this parser has no use for (UI
	// state, titles, snapshots). Tracked separately from Skipped so that
	// "records we chose not to store" never looks like "records we failed to
	// understand" on the dashboard.
	Ignored int

	// PartialTail reports that the file ended mid-record: the last line had
	// no terminating newline.
	//
	// Deliberately NOT a Skipped reason. While a session is live this is the
	// normal state of its log — the writer is mid-append — and counting it as
	// model.SkipTruncated would make that counter flap 0 -> 1 -> 0 on every
	// active session, which turns increase() into noise and trains the reader
	// to ignore the metric. The caller stores this flag alongside the file's
	// mtime, and it is only reported as `truncated` once the file has stopped
	// changing, at which point the line really will never complete.
	PartialTail bool
}

// skip records a dropped line under a closed-set reason.
func (r *Result) skip(reason string) {
	if r.Skipped == nil {
		r.Skipped = map[string]int{}
	}
	r.Skipped[reason]++
}

// MergeCounts folds another result's counters into r, for accumulating across
// files. Rows are left out: a scan commits them per file, and keeping them would
// hold the whole log tree in memory.
func (r *Result) MergeCounts(o Result) {
	r.Ignored += o.Ignored
	r.PartialTail = r.PartialTail || o.PartialTail
	for reason, n := range o.Skipped {
		if r.Skipped == nil {
			r.Skipped = map[string]int{}
		}
		r.Skipped[reason] += n
	}
}

// SkippedTotal is the number of dropped lines across all reasons.
func (r *Result) SkippedTotal() int {
	var n int
	for _, v := range r.Skipped {
		n += v
	}
	return n
}

// All returns the parsers for every supported tool.
func All() []Parser {
	return []Parser{NewClaudeCode()}
}
