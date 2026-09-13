package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// FileState is what we recorded the last time a log file was parsed.
//
// Size and ModTime are captured BEFORE the file is read, never after. A
// session log grows while we are reading it, so recording the post-parse size
// would claim we had consumed bytes that were appended after our reader passed
// them — and the next pass, seeing a matching size, would skip the file and
// lose those records for good. Recording the pre-parse values can only err the
// safe way: the file looks changed again next pass and is re-read, which
// dedupes to a no-op.
type FileState struct {
	Path string
	Tool string

	Size    int64
	ModTime time.Time

	ParsedAt      time.Time
	ParserVersion int

	SkippedMalformed     int64
	SkippedUnknownSchema int64

	// PartialTail is true when the file ended mid-record. Stored rather than
	// counted as a skipped line because whether that is normal (a live session)
	// or an error (an abandoned write) depends on ModTime, which is only known
	// at query time. See ParseHealth.
	PartialTail bool
}

// Unchanged reports whether a file on disk matches this recorded state closely
// enough to skip re-parsing.
//
// Size and mtime, not a content hash: hashing means reading the whole file,
// which is the exact work we are trying to avoid. The theoretical miss — a
// file edited within the same mtime tick to exactly the same length — cannot
// happen to append-only JSONL, and the following pass catches it regardless.
//
// A parser-version mismatch always counts as changed, so upgrading tokensight
// re-reads history that an older parser understood differently.
func (f FileState) Unchanged(size int64, modTime time.Time, parserVersion int) bool {
	return f.Size == size &&
		f.ModTime.UTC().Unix() == modTime.UTC().Unix() &&
		f.ParserVersion == parserVersion
}

// FileStates returns every recorded file state for a tool, keyed by path.
//
// One query rather than a lookup per file: a scan pass asks about every file
// it discovers, and a single indexed read beats N round trips against a
// connection pool pinned to one connection.
func (s *Store) FileStates(ctx context.Context, tool string) (map[string]FileState, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT path, tool, size, mtime, parsed_at, parser_version,
		       skipped_malformed, skipped_unknown_schema, partial_tail
		FROM scan_files WHERE tool = ?`, tool)
	if err != nil {
		return nil, fmt.Errorf("query scan_files for %s: %w", tool, err)
	}
	defer rows.Close()

	out := map[string]FileState{}
	for rows.Next() {
		var f FileState
		var mtime, parsedAt int64
		var partial int
		if err := rows.Scan(&f.Path, &f.Tool, &f.Size, &mtime, &parsedAt,
			&f.ParserVersion, &f.SkippedMalformed, &f.SkippedUnknownSchema,
			&partial); err != nil {
			return nil, fmt.Errorf("scan scan_files row: %w", err)
		}
		f.ModTime = time.Unix(mtime, 0).UTC()
		f.ParsedAt = time.Unix(parsedAt, 0).UTC()
		f.PartialTail = partial != 0
		out[f.Path] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate scan_files: %w", err)
	}
	return out, nil
}

// upsertFileState records one file's parse result. Called inside Insert's
// transaction so that "this file is parsed" and "here are its rows" commit or
// roll back together.
//
// DO UPDATE, not DO NOTHING: unlike a turn or a request, a file's state is
// mutable — it grows, and its skip counts are a fresh observation replacing the
// previous one rather than an addition to it.
func upsertFileState(ctx context.Context, tx *sql.Tx, f FileState) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO scan_files (
			path, tool, size, mtime, parsed_at, parser_version,
			skipped_malformed, skipped_unknown_schema, partial_tail)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (path) DO UPDATE SET
			tool                   = excluded.tool,
			size                   = excluded.size,
			mtime                  = excluded.mtime,
			parsed_at              = excluded.parsed_at,
			parser_version         = excluded.parser_version,
			skipped_malformed      = excluded.skipped_malformed,
			skipped_unknown_schema = excluded.skipped_unknown_schema,
			partial_tail           = excluded.partial_tail`,
		f.Path, f.Tool, f.Size, f.ModTime.UTC().Unix(), f.ParsedAt.UTC().Unix(),
		f.ParserVersion, f.SkippedMalformed, f.SkippedUnknownSchema,
		boolInt(f.PartialTail))
	if err != nil {
		return fmt.Errorf("upsert scan_files %s: %w", f.Path, err)
	}
	return nil
}

// MarkParsePass records that a full pass over a tool's log dir completed
// without error, which is what
// tokensight_last_successful_parse_timestamp_seconds reports.
//
// Called once per pass, not once per file. With unchanged files skipped, an
// idle hour parses nothing at all — a per-file timestamp would go stale and
// report a broken parser every time the user stopped working, which is the
// opposite of what that metric is for.
func (s *Store) MarkParsePass(ctx context.Context, tool string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO parse_state (tool, last_ok) VALUES (?, ?)
		ON CONFLICT (tool) DO UPDATE SET last_ok = excluded.last_ok`,
		tool, at.UTC().Unix())
	if err != nil {
		return fmt.Errorf("mark parse pass for %s: %w", tool, err)
	}
	return nil
}
