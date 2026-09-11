// Package scan walks each tool's log directory, hands files to the matching
// parser, and commits the results. It exists so cmd/ stays thin and so the
// discovery rules (which dirs, which files, what a missing dir means) are
// shared by `scan` and, later, `watch`.
package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/parser"
	"github.com/dkhor2003/tokensight/internal/store"
)

// ToolReport is the outcome for one tool.
type ToolReport struct {
	Tool       string
	LogDir     string
	DirMissing bool // not an error: the user may not have that tool installed

	FilesScanned int
	FilesFailed  int

	Parsed   parser.Result
	Inserted store.InsertResult

	Errs []error
}

// Report is the outcome of a full scan.
type Report struct {
	Tools    []ToolReport
	Duration time.Duration
}

// Run scans every parser's log directory into the store.
//
// Each file is parsed and committed in its own transaction. That costs a
// handful of extra commits versus one giant transaction, and buys two things
// worth more: a SIGINT halfway through leaves every already-scanned file
// durably stored rather than rolling back the whole run, and peak memory
// stays proportional to the largest single log file instead of the whole
// tree.
func Run(ctx context.Context, cfg *config.Config, st *store.Store) (Report, error) {
	start := time.Now()
	var rep Report

	for _, p := range parser.All() {
		tr := ToolReport{Tool: p.Tool(), LogDir: p.LogDir(cfg)}

		files, err := discover(tr.LogDir, p.LogFileGlob())
		switch {
		case errors.Is(err, fs.ErrNotExist):
			tr.DirMissing = true
			rep.Tools = append(rep.Tools, tr)
			continue
		case err != nil:
			tr.Errs = append(tr.Errs, err)
			rep.Tools = append(rep.Tools, tr)
			continue
		}

		for _, path := range files {
			if err := ctx.Err(); err != nil {
				rep.Duration = time.Since(start)
				rep.Tools = append(rep.Tools, tr)
				return rep, err
			}

			res, err := parseFile(p, path)
			if err != nil {
				// One unreadable file (permissions, deleted mid-scan) must
				// not abort the run; partial results are acceptable.
				tr.FilesFailed++
				tr.Errs = append(tr.Errs, err)
				continue
			}
			tr.FilesScanned++
			tr.Parsed.Merge(res)

			ins, err := st.Insert(ctx, store.Batch{
				Turns: res.Turns, Usage: res.Usage, ToolCalls: res.ToolCalls,
			})
			if err != nil {
				tr.Errs = append(tr.Errs, fmt.Errorf("store %s: %w", path, err))
				continue
			}
			tr.Inserted.TurnsInserted += ins.TurnsInserted
			tr.Inserted.UsageInserted += ins.UsageInserted
			tr.Inserted.ToolCallsInserted += ins.ToolCallsInserted
		}

		rep.Tools = append(rep.Tools, tr)
	}

	rep.Duration = time.Since(start)
	return rep, nil
}

// parseFile opens and parses one log file.
func parseFile(p parser.Parser, path string) (parser.Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return parser.Result{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	res, err := p.ParseFile(f, path)
	if err != nil {
		return parser.Result{}, err
	}
	return res, nil
}

// discover lists matching log files under dir, recursively.
//
// Results are sorted so a scan is deterministic, which makes "run it twice,
// diff the output" a usable idempotency check. Unreadable subdirectories are
// skipped rather than failing the walk.
func discover(dir, glob string) ([]string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err // caller distinguishes fs.ErrNotExist
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("log path %s is not a directory", dir)
	}

	var out []string
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ok, err := filepath.Match(glob, d.Name())
		if err != nil {
			return fmt.Errorf("bad log glob %q: %w", glob, err)
		}
		if ok {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", dir, err)
	}

	sort.Strings(out)
	return out, nil
}
