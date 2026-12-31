package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dkhor2003/tokensight/internal/model"
)

// Ground truth for testdata/claude-code/session.jsonl, an anonymized excerpt
// of a real ~/.claude/projects tree:
//
//	6 records: 1 user, 4 assistant, 1 ai-title (ignored)
//	the 4 assistant records span only 2 API requests —
//	  request A: 3 records (text, tool_use, tool_use), 32,183 tokens
//	  request B: 1 record  (text + 4 parallel tool_use), 25,153 tokens
//
// Correct total is 57,336. Summing usage per *record* yields 121,702 — the
// 2.1x overcount this whole schema exists to prevent.
const (
	sessionCorrectTokens = 57336
	sessionNaiveTokens   = 121702
)

func TestClaudeCodeParseFile(t *testing.T) {
	tests := []struct {
		name string
		file string

		wantTurns     int
		wantUsageRows int
		wantSpeed     string
		wantToolCalls int
		wantIgnored   int
		wantTokens    int64
		wantSkipped   map[string]int
		wantPartial   bool
	}{
		{
			name:          "real session collapses repeated usage blocks",
			file:          "session.jsonl",
			wantTurns:     5, // 1 user + 4 assistant; ai-title is ignored
			wantSpeed:     "standard",
			wantUsageRows: 2, // NOT 4 — three records share one request
			wantToolCalls: 6, // 2 in request A, 4 parallel in request B
			wantIgnored:   1,
			wantTokens:    sessionCorrectTokens,
			wantSkipped:   map[string]int{},
			wantPartial:   false,
		},
		{
			name:          "bad lines are counted, not fatal",
			file:          "malformed.jsonl",
			wantTurns:     4, // good record, one lacking a requestId, two synthetic
			wantUsageRows: 1, // usage without a requestId cannot be deduped, so it is dropped
			wantToolCalls: 1,
			wantIgnored:   0,
			wantTokens:    100, // 10 + 20 + 30 + (15 + 25)
			wantSkipped: map[string]int{
				model.SkipMalformed:     1, // truncated JSON mid-line
				model.SkipUnknownSchema: 2, // missing uuid; real usage with no requestId
				// Neither synthetic record is here: zero-token local messages
				// are a normal, silent no-op.
			},
			// The final line has no newline yet. Reported as a flag, not as a
			// skipped line: while a session is live this is the normal state of
			// its log, and counting it would make the skip counter flap.
			wantPartial: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := parseTestFile(t, tt.file)

			if got := len(res.Turns); got != tt.wantTurns {
				t.Errorf("turns = %d, want %d", got, tt.wantTurns)
			}
			if got := len(res.Usage); got != tt.wantUsageRows {
				t.Errorf("usage rows = %d, want %d", got, tt.wantUsageRows)
			}
			if got := len(res.ToolCalls); got != tt.wantToolCalls {
				t.Errorf("tool calls = %d, want %d", got, tt.wantToolCalls)
			}
			if res.Ignored != tt.wantIgnored {
				t.Errorf("ignored = %d, want %d", res.Ignored, tt.wantIgnored)
			}

			var tokens int64
			for _, u := range res.Usage {
				tokens += u.TotalTokens()
				if u.Speed != tt.wantSpeed {
					t.Errorf("speed = %q, want %q", u.Speed, tt.wantSpeed)
				}
			}
			if tokens != tt.wantTokens {
				t.Errorf("total tokens = %d, want %d", tokens, tt.wantTokens)
			}

			for reason, want := range tt.wantSkipped {
				if got := res.Skipped[reason]; got != want {
					t.Errorf("skipped[%s] = %d, want %d", reason, got, want)
				}
			}
			for reason, got := range res.Skipped {
				if _, ok := tt.wantSkipped[reason]; !ok {
					t.Errorf("unexpected skip reason %s = %d", reason, got)
				}
			}
			if res.PartialTail != tt.wantPartial {
				t.Errorf("PartialTail = %v, want %v", res.PartialTail, tt.wantPartial)
			}
		})
	}
}

// TestClaudeCodeDoesNotDoubleCountUsage states the central correctness
// property on its own, because it is the one that silently inflates a user's
// reported spend if it ever regresses.
func TestClaudeCodeDoesNotDoubleCountUsage(t *testing.T) {
	res := parseTestFile(t, "session.jsonl")

	// Several records really do carry the same request ID...
	byRequest := map[string]int{}
	for _, turn := range res.Turns {
		if turn.RequestID != "" {
			byRequest[turn.RequestID]++
		}
	}
	if len(byRequest) != 2 {
		t.Fatalf("fixture should span 2 requests, got %d", len(byRequest))
	}
	var maxRecords int
	for _, n := range byRequest {
		if n > maxRecords {
			maxRecords = n
		}
	}
	if maxRecords < 3 {
		t.Fatalf("fixture no longer exercises the repeated-usage case: max %d records per request", maxRecords)
	}

	// ...but usage is attributed exactly once to each.
	seen := map[string]bool{}
	var total int64
	for _, u := range res.Usage {
		if seen[u.RequestID] {
			t.Errorf("usage emitted twice for request %s", u.RequestID)
		}
		seen[u.RequestID] = true
		total += u.TotalTokens()
	}

	if total != sessionCorrectTokens {
		t.Errorf("total tokens = %d, want %d", total, sessionCorrectTokens)
	}
	if total == sessionNaiveTokens {
		t.Errorf("usage is being summed per record (%d): one request's tokens counted once per content block", total)
	}
}

func TestClaudeCodeCacheTTLSplit(t *testing.T) {
	res := parseTestFile(t, "malformed.jsonl")
	if len(res.Usage) != 1 {
		t.Fatalf("usage rows = %d, want 1", len(res.Usage))
	}
	u := res.Usage[0]

	// The 5m/1h breakdown must survive parsing — the tiers are priced
	// differently and the split cannot be recovered later.
	if u.CacheWrite5mTokens != 15 {
		t.Errorf("cache write 5m = %d, want 15", u.CacheWrite5mTokens)
	}
	if u.CacheWrite1hTokens != 25 {
		t.Errorf("cache write 1h = %d, want 25", u.CacheWrite1hTokens)
	}
	if u.CacheReadTokens != 30 {
		t.Errorf("cache read = %d, want 30", u.CacheReadTokens)
	}
}

// TestClaudeCodeSyntheticRecords covers messages Claude Code generates itself
// (API errors, interrupts): zero usage and model "<synthetic>". They are real
// turns but were never billed, so they must neither inflate the skip counter
// nor leak a bogus model label.
//
// The fixture holds both shapes seen in a real ~/.claude/projects tree: one
// without a request ID, and one WITH — the second is why the guard keys on
// the model and the zero usage rather than on a missing request ID.
func TestClaudeCodeSyntheticRecords(t *testing.T) {
	res := parseTestFile(t, "malformed.jsonl")

	tests := []struct {
		name string
		uuid string
	}{
		{"synthetic without a request ID", "aaaaaaaa-0000-0000-0000-000000000004"},
		{"synthetic with a request ID", "aaaaaaaa-0000-0000-0000-000000000005"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var found bool
			for _, turn := range res.Turns {
				if turn.UUID != tt.uuid {
					continue
				}
				found = true
				if turn.Model != "" {
					t.Errorf("synthetic turn model = %q, want empty", turn.Model)
				}
			}
			if !found {
				t.Fatal("synthetic record was dropped; it is still a turn in the session")
			}
		})
	}

	// A synthetic record must never reach request_usage. One that did would
	// be a $0.00 row with an empty model, parked in unpriced_turns_total
	// forever and teaching the reader to ignore a metric whose whole job is
	// to say "your cost estimate is low".
	for _, u := range res.Usage {
		if u.Model == syntheticModel || u.Model == "" {
			t.Errorf("synthetic record produced a usage row: %+v", u)
		}
	}
}

func TestClaudeCodeToolCallsAreDistinct(t *testing.T) {
	res := parseTestFile(t, "session.jsonl")

	ids := map[string]bool{}
	perTurn := map[string]int{}
	for _, c := range res.ToolCalls {
		if ids[c.ID] {
			t.Errorf("duplicate tool call ID %s", c.ID)
		}
		ids[c.ID] = true
		perTurn[c.TurnUUID]++
		if c.AgentTool == "" {
			t.Errorf("tool call %s has no agent tool name", c.ID)
		}
	}

	// The fixture includes a record with four parallel tool calls; a single
	// agent_tool column on turns would have dropped three of them.
	var maxPerTurn int
	for _, n := range perTurn {
		if n > maxPerTurn {
			maxPerTurn = n
		}
	}
	if maxPerTurn < 4 {
		t.Errorf("max tool calls in one record = %d, want >= 4 (parallel tool_use case lost)", maxPerTurn)
	}
}

func TestProjectFromCWD(t *testing.T) {
	tests := []struct {
		name string
		cwd  string
		want string
	}{
		{"basename only", "/home/dev/projects/demo", "demo"},
		{"trailing slash", "/home/dev/projects/demo/", "demo"},
		{"empty means unknown", "", "unknown"},
		{"root means unknown", "/", "unknown"},
		{"relative path", "demo", "demo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectFromCWD(tt.cwd); got != tt.want {
				t.Errorf("projectFromCWD(%q) = %q, want %q", tt.cwd, got, tt.want)
			}
		})
	}
}

func parseTestFile(t *testing.T, name string) Result {
	t.Helper()

	path := filepath.Join("testdata", "claude-code", name)
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	res, err := NewClaudeCode().ParseFile(f, path)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", name, err)
	}
	return res
}
