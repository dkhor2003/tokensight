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
}

// skip records a dropped line under a closed-set reason.
func (r *Result) skip(reason string) {
	if r.Skipped == nil {
		r.Skipped = map[string]int{}
	}
	r.Skipped[reason]++
}

// Merge folds another result into r, for accumulating across files.
func (r *Result) Merge(o Result) {
	r.Turns = append(r.Turns, o.Turns...)
	r.Usage = append(r.Usage, o.Usage...)
	r.ToolCalls = append(r.ToolCalls, o.ToolCalls...)
	r.Ignored += o.Ignored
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
