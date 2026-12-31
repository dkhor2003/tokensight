package parser

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/model"
)

// ClaudeCode parses ~/.claude/projects/**/*.jsonl.
//
// Format notes that drive this implementation:
//
//   - Each line is one record with a `type` ("user", "assistant", and a long
//     tail of UI/bookkeeping types we ignore).
//   - ONE API REQUEST PRODUCES SEVERAL RECORDS — one per content block —
//     and every one repeats the identical, complete `usage` object. Summing
//     usage per record inflates totals (1.83x on a real log tree). Usage is
//     therefore attributed once per `requestId`.
//   - An assistant record may contain several parallel `tool_use` blocks,
//     each with its own globally-unique `toolu_` ID.
type ClaudeCode struct{}

// syntheticModel is the model ID Claude Code writes for messages it generated
// itself (API errors, interrupts) rather than receiving from the API.
const syntheticModel = "<synthetic>"

// claudeCodeParserVersion is bumped whenever this parser reads the same log
// line differently. Stored per file, it is what forces a re-read of logs an
// older tokensight already marked as parsed. See Parser.Version.
//
// 2: reads speed and inference_geo.
const claudeCodeParserVersion = 2

// NewClaudeCode returns the Claude Code parser.
func NewClaudeCode() *ClaudeCode { return &ClaudeCode{} }

// Tool implements Parser.
func (c *ClaudeCode) Tool() string { return model.ToolClaudeCode }

// LogDir implements Parser.
func (c *ClaudeCode) LogDir(cfg *config.Config) string { return cfg.LogDir(model.ToolClaudeCode) }

// LogFileGlob implements Parser.
func (c *ClaudeCode) LogFileGlob() string { return "*.jsonl" }

// Version implements Parser.
func (c *ClaudeCode) Version() int { return claudeCodeParserVersion }

// ccRecord is the subset of a Claude Code log line we read. Unknown fields
// are ignored, so upstream additions do not break parsing.
type ccRecord struct {
	Type        string     `json:"type"`
	UUID        string     `json:"uuid"`
	SessionID   string     `json:"sessionId"`
	RequestID   string     `json:"requestId"`
	Timestamp   time.Time  `json:"timestamp"`
	CWD         string     `json:"cwd"`
	IsSidechain bool       `json:"isSidechain"`
	Message     *ccMessage `json:"message"`
}

type ccMessage struct {
	Model   string          `json:"model"`
	Usage   *ccUsage        `json:"usage"`
	Content json.RawMessage `json:"content"` // string for some user records, array otherwise
}

type ccUsage struct {
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	CacheReadTokens     int64  `json:"cache_read_input_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_input_tokens"`
	Speed               string `json:"speed"`
	InferenceGeo        string `json:"inference_geo"`
	CacheCreation       *struct {
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// isZero reports whether the record consumed nothing billable.
func (u *ccUsage) isZero() bool {
	return u.InputTokens == 0 && u.OutputTokens == 0 &&
		u.CacheReadTokens == 0 && u.CacheCreationTokens == 0
}

type ccContentBlock struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ParseFile implements Parser.
func (c *ClaudeCode) ParseFile(r io.Reader, path string) (Result, error) {
	var res Result

	// bufio.Reader.ReadString, not bufio.Scanner: log lines routinely exceed
	// Scanner's 64KiB default token limit, and ReadString lets us see whether
	// the last line ended in a newline — which is how a record still being
	// appended by a live session is told apart from a complete one.
	br := bufio.NewReader(r)

	// Usage is keyed by requestId so the repeated blocks collapse to one row.
	// First occurrence wins; the repeats carry identical numbers.
	usageSeen := make(map[string]struct{})

	for {
		line, err := br.ReadString('\n')
		atEOF := errors.Is(err, io.EOF)
		if err != nil && !atEOF {
			return res, fmt.Errorf("read %s: %w", path, err)
		}

		if len(line) > 0 {
			if atEOF && !hasNewlineSuffix(line) {
				// No trailing newline: the writer is mid-append, or the file
				// was truncated. Dropping it is safe — the next scan sees the
				// completed line, and the record's UUID keeps the retry from
				// double-counting.
				//
				// Flagged rather than counted as skipped: during a live session
				// this is the expected state of the file, and only the caller
				// knows whether the file has since stopped changing (which is
				// what turns "mid-append" into a genuine truncation).
				if !isBlank(line) {
					res.PartialTail = true
				}
			} else {
				c.parseLine(line, &res, usageSeen)
			}
		}

		if atEOF {
			break
		}
	}

	return res, nil
}

// parseLine folds a single complete log line into res.
func (c *ClaudeCode) parseLine(line string, res *Result, usageSeen map[string]struct{}) {
	if isBlank(line) {
		return
	}

	var rec ccRecord
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		res.skip(model.SkipMalformed)
		return
	}

	// Records we have no use for: titles, queue state, file snapshots. These
	// are well-formed and intentionally dropped, so they are not "skipped".
	if rec.Type != "user" && rec.Type != "assistant" {
		res.Ignored++
		return
	}

	// Required for any row we would store. A record without these cannot be
	// deduped on re-scan, which makes it worse than absent.
	if rec.UUID == "" || rec.SessionID == "" || rec.Timestamp.IsZero() {
		res.skip(model.SkipUnknownSchema)
		return
	}

	project := projectFromCWD(rec.CWD)
	modelID := normalizeModel(rec)

	res.Turns = append(res.Turns, model.Turn{
		UUID:        rec.UUID,
		RequestID:   rec.RequestID,
		SessionID:   rec.SessionID,
		Tool:        model.ToolClaudeCode,
		Model:       modelID,
		Project:     project,
		Role:        rec.Type,
		IsSidechain: rec.IsSidechain,
		Timestamp:   rec.Timestamp,
	})

	if rec.Type != "assistant" || rec.Message == nil {
		return
	}

	// Usage — once per request, never once per record.
	if u := rec.Message.Usage; u != nil {
		switch {
		case u.isZero() && modelID == "":
			// Locally generated messages (API errors, interrupts) carry
			// model "<synthetic>" and all-zero usage. They never hit the
			// API, so there is nothing to attribute and nothing wrong —
			// counting them as skipped would leave log_lines_skipped_total
			// permanently nonzero and train users to ignore the metric that
			// catches a genuinely broken parser.
			//
			// Keyed on the model and the zero usage, NOT on a missing
			// request ID: observed in a real tree, a synthetic record can
			// carry a requestId. Storing one produces a request_usage row
			// worth $0.00 whose model is empty, which then sits in
			// unpriced_turns_total forever — the same "ignore that metric"
			// failure, moved one metric over.
		case rec.RequestID == "":
			// Real tokens we cannot attribute: without a request ID the
			// repeated records cannot be collapsed. Skipping undercounts and
			// says so via log_lines_skipped_total; counting would overcount
			// invisibly. Prefer the visible error.
			res.skip(model.SkipUnknownSchema)
		default:
			if _, dup := usageSeen[rec.RequestID]; !dup {
				usageSeen[rec.RequestID] = struct{}{}
				res.Usage = append(res.Usage, buildUsage(rec, u, project))
			}
		}
	}

	// Tool calls — genuinely per record, and possibly several per record when
	// the agent fires tools in parallel.
	for _, b := range decodeBlocks(rec.Message.Content) {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		res.ToolCalls = append(res.ToolCalls, model.ToolCall{
			ID:        b.ID,
			TurnUUID:  rec.UUID,
			Tool:      model.ToolClaudeCode,
			AgentTool: b.Name,
			Timestamp: rec.Timestamp,
		})
	}
}

// normalizeModel returns the model ID to store for a record, or "" if there
// is none worth storing.
//
// "<synthetic>" marks a message Claude Code generated locally (an API error,
// an interrupt) rather than receiving from the API. Left in place it would
// become a `model` label value and, at pricing time, a permanent entry in
// unpriced_turns_total for a model that was never billed.
//
// Shared by the turn and the usage row so the two can never disagree about
// what model a request ran on — they are joined on request_id downstream, and
// a mismatch there would split one request across two `model` label values.
func normalizeModel(rec ccRecord) string {
	if rec.Message == nil || rec.Message.Model == syntheticModel {
		return ""
	}
	return rec.Message.Model
}

func buildUsage(rec ccRecord, u *ccUsage, project string) model.RequestUsage {
	out := model.RequestUsage{
		RequestID:       rec.RequestID,
		SessionID:       rec.SessionID,
		Tool:            model.ToolClaudeCode,
		Model:           normalizeModel(rec),
		Project:         project,
		Timestamp:       rec.Timestamp,
		Speed:           u.Speed,
		InferenceGeo:    u.InferenceGeo,
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.CacheReadTokens,
	}

	// Prefer the per-TTL breakdown; the flat cache_creation_input_tokens is
	// the same total, and older logs may carry only that. Attributing an
	// unsplit total to the 5m tier would misprice it, so it goes to 1h only
	// when the breakdown says so.
	if cc := u.CacheCreation; cc != nil && (cc.Ephemeral5m > 0 || cc.Ephemeral1h > 0) {
		out.CacheWrite5mTokens = cc.Ephemeral5m
		out.CacheWrite1hTokens = cc.Ephemeral1h
	} else {
		out.CacheWrite5mTokens = u.CacheCreationTokens
	}
	return out
}

// decodeBlocks reads message.content, which is an array of blocks for
// assistant messages but can be a bare string on user messages.
func decodeBlocks(raw json.RawMessage) []ccContentBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []ccContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil // a string, or a shape we don't read
	}
	return blocks
}

// projectFromCWD reduces a working directory to a stable label value.
//
// A basename, never the full path: the path is high-cardinality and leaks the
// user's filesystem layout into Prometheus. Two checkouts with the same
// basename in different parents will merge into one series — accepted for
// now, revisit if it bites.
func projectFromCWD(cwd string) string {
	if cwd == "" {
		return model.ProjectUnknown
	}
	base := filepath.Base(filepath.Clean(cwd))
	if base == "." || base == string(filepath.Separator) || base == "" {
		return model.ProjectUnknown
	}
	return base
}

func hasNewlineSuffix(s string) bool { return len(s) > 0 && s[len(s)-1] == '\n' }

func isBlank(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
		default:
			return false
		}
	}
	return true
}
