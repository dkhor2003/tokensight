package metrics

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// costEpsilon is the tolerance for dollar comparisons. The fixture below is
// built from round token counts so every cost lands on an exact binary value,
// but the tolerance stays: these are estimates, and bit equality would be
// testing float64 rather than this package.
const costEpsilon = 1e-9

// fixedNow anchors the fixture. Every timestamp below is expressed relative to
// it so that "active", "stale" and "recent" mean the same thing on every run.
var fixedNow = time.Unix(1_700_000_000, 0).UTC()

// The seeded database, stated once so the expectations below can be read as a
// spec rather than reverse-engineered from the helper:
//
//	claude-code / demo
//	  s1  opus-5     3,500,000 tokens  $18.00   turns at -3600s and -3000s
//	  s2  haiku-4-5  1,000,000 tokens   $5.00   turn  at   -60s
//	claude-code / other
//	  s3  opus-99      500,000 tokens  unpriced turns at -120s and -60s
//	claude-code / idle
//	  s4  no API requests at all                turn  at -86400s
//
// Token counts are round so that each session's cost is exact: s1 is
// 1.0 + 10.0 + 1.0 + 5.0 + 1.0 from input, output, cache read, 5m write and
// 1h write respectively.
const (
	s1Input      = 200_000   // $5/MTok    -> $1
	s1Output     = 400_000   // $25/MTok   -> $10
	s1CacheRead  = 2_000_000 // $0.50/MTok -> $1
	s1Write5m    = 800_000   // $6.25/MTok -> $5
	s1Write1h    = 100_000   // $10/MTok   -> $1
	s1TotalToken = s1Input + s1Output + s1CacheRead + s1Write5m + s1Write1h

	s2Output = 1_000_000 // haiku-4-5 at $5/MTok -> $5
	s3Output = 500_000   // unpriced model
)

func TestCollector(t *testing.T) {
	got := gather(t, seeded(t))

	tests := []struct {
		name   string
		metric string
		want   float64
	}{
		// tokens_total: counted once per API request. Cache writes are stored
		// split by TTL and exported merged, so demo/opus-5 is 800k + 100k.
		{"input tokens", `tokensight_tokens_total{model="claude-opus-5",project="demo",tool="claude-code",type="input"}`, s1Input},
		{"output tokens", `tokensight_tokens_total{model="claude-opus-5",project="demo",tool="claude-code",type="output"}`, s1Output},
		{"cache reads", `tokensight_tokens_total{model="claude-opus-5",project="demo",tool="claude-code",type="cache_read"}`, s1CacheRead},
		{"cache writes merge both TTLs", `tokensight_tokens_total{model="claude-opus-5",project="demo",tool="claude-code",type="cache_write"}`, s1Write5m + s1Write1h},
		{"second model is its own series", `tokensight_tokens_total{model="claude-haiku-4-5",project="demo",tool="claude-code",type="output"}`, s2Output},
		{"unpriced model still reports tokens", `tokensight_tokens_total{model="claude-opus-99",project="other",tool="claude-code",type="output"}`, s3Output},

		// Cost: recomputed per scrape from the pricing table.
		{"cost for opus", `tokensight_estimated_cost_usd_total{model="claude-opus-5",project="demo",tool="claude-code"}`, 18},
		{"cost for haiku", `tokensight_estimated_cost_usd_total{model="claude-haiku-4-5",project="demo",tool="claude-code"}`, 5},

		{"unpriced requests are counted", `tokensight_unpriced_turns_total{model="claude-opus-99",tool="claude-code"}`, 1},

		// Sessions: s1 ran 600s, s2 is a single record (0s).
		{"duration count", `tokensight_session_duration_seconds_count{project="demo",tool="claude-code"}`, 2},
		{"duration sum", `tokensight_session_duration_seconds_sum{project="demo",tool="claude-code"}`, 600},
		{"duration bucket 30s holds only the instant session", `tokensight_session_duration_seconds_bucket{project="demo",tool="claude-code",le="30"}`, 1},
		{"duration bucket 900s holds both", `tokensight_session_duration_seconds_bucket{project="demo",tool="claude-code",le="900"}`, 2},
		{"a session with no API request still has a duration", `tokensight_session_duration_seconds_count{project="idle",tool="claude-code"}`, 1},

		// Cost per session, without a session_id label.
		{"session cost count", `tokensight_session_cost_usd_count{project="demo",tool="claude-code"}`, 2},
		{"session cost sum", `tokensight_session_cost_usd_sum{project="demo",tool="claude-code"}`, 23},
		{"session cost bucket $10 holds only haiku's session", `tokensight_session_cost_usd_bucket{project="demo",tool="claude-code",le="10"}`, 1},
		{"session cost bucket $25 holds both", `tokensight_session_cost_usd_bucket{project="demo",tool="claude-code",le="25"}`, 2},

		// Tokens per request, bucketed in SQL.
		{"turn tokens count", `tokensight_turn_tokens_count{model="claude-opus-5",tool="claude-code"}`, 1},
		{"turn tokens sum", `tokensight_turn_tokens_sum{model="claude-opus-5",tool="claude-code"}`, s1TotalToken},
		{"3.5M tokens exceeds the top bucket", `tokensight_turn_tokens_bucket{model="claude-opus-5",tool="claude-code",le="1e+06"}`, 0},
		{"1M tokens lands in the top bucket", `tokensight_turn_tokens_bucket{model="claude-haiku-4-5",tool="claude-code",le="1e+06"}`, 1},

		// Active sessions, 15m window: s2 and s3 logged a minute ago, s1 fifty
		// minutes ago, s4 yesterday.
		{"one active session in demo", `tokensight_active_sessions{project="demo",tool="claude-code"}`, 1},
		{"one active session in other", `tokensight_active_sessions{project="other",tool="claude-code"}`, 1},
		{"idle project reports zero, not nothing", `tokensight_active_sessions{project="idle",tool="claude-code"}`, 0},

		{"tool calls counted per invocation", `tokensight_tool_calls_total{agent_tool="Read",tool="claude-code"}`, 2},
		{"a second agent tool", `tokensight_tool_calls_total{agent_tool="Bash",tool="claude-code"}`, 1},

		// Health.
		{"last successful parse", `tokensight_last_successful_parse_timestamp_seconds{tool="claude-code"}`, float64(fixedNow.Add(-30 * time.Second).Unix())},
		{"malformed lines", `tokensight_log_lines_skipped_total{reason="malformed",tool="claude-code"}`, 1},
		{"unknown schema lines", `tokensight_log_lines_skipped_total{reason="unknown_schema",tool="claude-code"}`, 2},
		// Two files end mid-record; only the one that has stopped changing is
		// a truncation. The other is a session currently being written to.
		{"only a settled partial line is truncated", `tokensight_log_lines_skipped_total{reason="truncated",tool="claude-code"}`, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, ok := got[tt.metric]
			if !ok {
				t.Fatalf("no such series:\n  %s\nhave:\n%s", tt.metric, dumpKeys(got))
			}
			if math.Abs(v-tt.want) > costEpsilon {
				t.Errorf("%s = %v, want %v", tt.metric, v, tt.want)
			}
		})
	}
}

// TestUnpricedModelHasNoCostSeries states the claim the report makes in the
// terminal, in metric form: a model with no rate contributes tokens but no
// dollars. A zero-valued cost series would assert those requests were free,
// which is the one answer that is certainly wrong.
func TestUnpricedModelHasNoCostSeries(t *testing.T) {
	got := gather(t, seeded(t))

	for key := range got {
		if strings.HasPrefix(key, "tokensight_estimated_cost_usd_total{") &&
			strings.Contains(key, `model="claude-opus-99"`) {
			t.Errorf("unpriced model produced a cost series: %s = %v", key, got[key])
		}
	}
	if _, ok := got[`tokensight_unpriced_turns_total{model="claude-opus-99",tool="claude-code"}`]; !ok {
		t.Error("unpriced model is invisible: no cost series and no unpriced counter")
	}
}

// TestSkipReasonsAlwaysPresent guards the closed label set. A counter that
// only appears once it is nonzero cannot be alerted on with increase(), and
// its first appearance reads as a jump from nothing rather than from zero.
func TestSkipReasonsAlwaysPresent(t *testing.T) {
	got := gather(t, seeded(t))

	for _, reason := range []string{model.SkipMalformed, model.SkipTruncated, model.SkipUnknownSchema} {
		key := fmt.Sprintf(`tokensight_log_lines_skipped_total{reason=%q,tool="claude-code"}`, reason)
		if _, ok := got[key]; !ok {
			t.Errorf("no series for reason %q; every reason must be exported, including zeros", reason)
		}
	}
}

// TestTokensAreNotCountedPerRecord is the metrics-layer restatement of the
// central correctness property: several log records share one request, and the
// exported token count must reflect the request.
func TestTokensAreNotCountedPerRecord(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	ts := fixedNow.Add(-time.Minute)
	turn := func(uuid string) model.Turn {
		return model.Turn{
			UUID: uuid, RequestID: "req_repeat", SessionID: "s1",
			Tool: model.ToolClaudeCode, Model: "claude-opus-5", Project: "demo",
			Role: "assistant", Timestamp: ts,
		}
	}
	usage := model.RequestUsage{
		RequestID: "req_repeat", SessionID: "s1", Tool: model.ToolClaudeCode,
		Model: "claude-opus-5", Project: "demo", Timestamp: ts,
		OutputTokens: 1_000_000,
	}
	// Three records, each repeating the identical usage block, exactly as
	// Claude Code writes them.
	if _, err := st.Insert(ctx, store.Batch{
		Turns: []model.Turn{turn("u1"), turn("u2"), turn("u3")},
		Usage: []model.RequestUsage{usage, usage, usage},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got := gather(t, NewCollector(st, Options{Now: func() time.Time { return fixedNow }}))

	const key = `tokensight_tokens_total{model="claude-opus-5",project="demo",tool="claude-code",type="output"}`
	if v := got[key]; v != 1_000_000 {
		t.Errorf("output tokens = %v, want 1000000 (3x would mean per-record summing)", v)
	}
	if v := got[`tokensight_estimated_cost_usd_total{model="claude-opus-5",project="demo",tool="claude-code"}`]; math.Abs(v-25) > costEpsilon {
		t.Errorf("cost = %v, want 25", v)
	}
}

// TestScrapeFailsWholeOnDatabaseError covers the deliberate choice to fail the
// scrape rather than publish part of it. A partial scrape that carried tokens
// but not cost would read in PromQL as a genuine drop in spend; up=0 does not.
func TestScrapeFailsWholeOnDatabaseError(t *testing.T) {
	st := openTestStore(t)
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(NewCollector(st, Options{Now: func() time.Time { return fixedNow }})); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := reg.Gather(); err == nil {
		t.Error("Gather succeeded against a closed database, want an error so the scrape reports up=0")
	}
}

// TestCollectorIsStatelessAcrossScrapes is what makes recomputing from SQLite
// worth the query cost: two scrapes over unchanged rows agree exactly, so a
// counter cannot drift with process uptime.
func TestCollectorIsStatelessAcrossScrapes(t *testing.T) {
	c := seeded(t)

	first := gather(t, c)
	second := gather(t, c)

	if len(first) != len(second) {
		t.Fatalf("series count changed between scrapes: %d then %d", len(first), len(second))
	}
	for key, v := range first {
		if w, ok := second[key]; !ok || v != w {
			t.Errorf("%s = %v on first scrape, %v on second", key, v, w)
		}
	}
}

// seeded returns a collector over the fixture described at the top of the file.
func seeded(t *testing.T) *Collector {
	t.Helper()
	return seededWith(t, Options{})
}

// seededWith is seeded with collector options, for the tests that need a
// budget or a fixed timezone. The clock is always pinned to fixedNow: every
// timestamp in the fixture is expressed relative to it.
func seededWith(t *testing.T, opts Options) *Collector {
	t.Helper()
	ctx := context.Background()
	st := openTestStore(t)

	at := func(d time.Duration) time.Time { return fixedNow.Add(d) }

	turn := func(uuid, session, project, modelID string, ts time.Time) model.Turn {
		return model.Turn{
			UUID: uuid, SessionID: session, Tool: model.ToolClaudeCode,
			Model: modelID, Project: project, Role: "assistant", Timestamp: ts,
		}
	}

	batch := store.Batch{
		Turns: []model.Turn{
			turn("u1", "s1", "demo", "claude-opus-5", at(-3600*time.Second)),
			turn("u2", "s1", "demo", "claude-opus-5", at(-3000*time.Second)),
			turn("u3", "s2", "demo", "claude-haiku-4-5", at(-60*time.Second)),
			turn("u4", "s3", "other", "claude-opus-99", at(-120*time.Second)),
			turn("u5", "s3", "other", "claude-opus-99", at(-60*time.Second)),
			// A session with no assistant request at all: it still happened,
			// and it still has a duration.
			turn("u6", "s4", "idle", "", at(-86400*time.Second)),
		},
		Usage: []model.RequestUsage{
			{
				RequestID: "r1", SessionID: "s1", Tool: model.ToolClaudeCode,
				Model: "claude-opus-5", Project: "demo", Timestamp: at(-3000 * time.Second),
				InputTokens: s1Input, OutputTokens: s1Output, CacheReadTokens: s1CacheRead,
				CacheWrite5mTokens: s1Write5m, CacheWrite1hTokens: s1Write1h,
			},
			{
				RequestID: "r2", SessionID: "s2", Tool: model.ToolClaudeCode,
				Model: "claude-haiku-4-5", Project: "demo", Timestamp: at(-60 * time.Second),
				OutputTokens: s2Output,
			},
			{
				RequestID: "r3", SessionID: "s3", Tool: model.ToolClaudeCode,
				Model: "claude-opus-99", Project: "other", Timestamp: at(-60 * time.Second),
				OutputTokens: s3Output,
			},
		},
		ToolCalls: []model.ToolCall{
			{ID: "toolu_a", TurnUUID: "u1", Tool: model.ToolClaudeCode, AgentTool: "Read", Timestamp: at(-3600 * time.Second)},
			{ID: "toolu_b", TurnUUID: "u2", Tool: model.ToolClaudeCode, AgentTool: "Read", Timestamp: at(-3000 * time.Second)},
			{ID: "toolu_c", TurnUUID: "u3", Tool: model.ToolClaudeCode, AgentTool: "Bash", Timestamp: at(-60 * time.Second)},
		},
	}
	if _, err := st.Insert(ctx, batch); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	// Two files ending mid-record. Only the settled one is a truncation; the
	// other is a session being appended to right now.
	files := []store.FileState{
		{
			Path: "/logs/settled.jsonl", Tool: model.ToolClaudeCode,
			Size: 100, ModTime: at(-time.Hour), ParsedAt: at(-time.Hour), ParserVersion: 1,
			SkippedMalformed: 1, SkippedUnknownSchema: 2, PartialTail: true,
		},
		{
			Path: "/logs/live.jsonl", Tool: model.ToolClaudeCode,
			Size: 200, ModTime: at(-10 * time.Second), ParsedAt: at(-10 * time.Second), ParserVersion: 1,
			PartialTail: true,
		},
	}
	for _, f := range files {
		if _, err := st.Insert(ctx, store.Batch{File: &f}); err != nil {
			t.Fatalf("seed file state %s: %v", f.Path, err)
		}
	}

	if err := st.MarkParsePass(ctx, model.ToolClaudeCode, at(-30*time.Second)); err != nil {
		t.Fatalf("mark parse pass: %v", err)
	}

	opts.Now = func() time.Time { return fixedNow }
	return NewCollector(st, opts)
}

// gather collects a collector into a flat map keyed by the series' exposition
// name, e.g. `tokensight_tokens_total{model="...",type="input"}`.
//
// Flattening rather than comparing exposition text: the text form also carries
// HELP strings, which would put a copy of every metric's documentation in this
// file and make an edit to a help string look like a broken test.
func gather(t *testing.T, c prometheus.Collector) map[string]float64 {
	t.Helper()

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("register collector: %v", err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	out := map[string]float64{}
	for _, fam := range families {
		name := fam.GetName()
		for _, m := range fam.GetMetric() {
			labels := labelsOf(m, nil)
			switch {
			case m.GetCounter() != nil:
				out[name+labels] = m.GetCounter().GetValue()
			case m.GetGauge() != nil:
				out[name+labels] = m.GetGauge().GetValue()
			case m.GetHistogram() != nil:
				h := m.GetHistogram()
				out[name+"_count"+labels] = float64(h.GetSampleCount())
				out[name+"_sum"+labels] = h.GetSampleSum()
				for _, b := range h.GetBucket() {
					le := strconv.FormatFloat(b.GetUpperBound(), 'g', -1, 64)
					out[name+"_bucket"+labelsOf(m, &le)] = float64(b.GetCumulativeCount())
				}
			}
		}
	}
	return out
}

// labelsOf renders a metric's labels in the exposition format's sorted order,
// optionally appending an `le` bucket bound.
func labelsOf(m *dto.Metric, le *string) string {
	pairs := make([]string, 0, len(m.GetLabel())+1)
	for _, l := range m.GetLabel() {
		pairs = append(pairs, fmt.Sprintf("%s=%q", l.GetName(), l.GetValue()))
	}
	sort.Strings(pairs)
	if le != nil {
		pairs = append(pairs, fmt.Sprintf("le=%q", *le))
	}
	if len(pairs) == 0 {
		return ""
	}
	return "{" + strings.Join(pairs, ",") + "}"
}

func dumpKeys(m map[string]float64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		if strings.HasPrefix(k, "tokensight_") {
			keys = append(keys, "  "+k)
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, "\n")
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// TestScrapeIsConsistentUnderConcurrentWrites is the regression test for a bug
// found by scraping a live database: each query used to run in its own implicit
// transaction, so a `watch` pass committing mid-scrape produced one response
// that mixed pre- and post-commit data. It showed up as
// estimated_cost_usd_total and session_cost_usd_sum disagreeing by about one
// request's worth of spend, only on the project being written to at the time.
//
// The two numbers are computed by completely separate paths — one grouped by
// model in SQL, the other assembled per session in Go — so their agreement is
// a real check that both saw the same snapshot.
func TestScrapeIsConsistentUnderConcurrentWrites(t *testing.T) {
	st := openTestStore(t)
	c := NewCollector(st, Options{Now: func() time.Time { return fixedNow }})

	// Each request is exactly $25: 1M output tokens on Opus 5 at $25/MTok.
	const costPerRequest = 25.0

	done := make(chan struct{})
	writerErr := make(chan error, 1)
	go func() {
		defer close(writerErr)
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			id := strconv.Itoa(i)
			_, err := st.Insert(context.Background(), store.Batch{
				Turns: []model.Turn{{
					UUID: "u" + id, RequestID: "r" + id, SessionID: "s" + id,
					Tool: model.ToolClaudeCode, Model: "claude-opus-5",
					Project: "demo", Role: "assistant", Timestamp: fixedNow,
				}},
				Usage: []model.RequestUsage{{
					RequestID: "r" + id, SessionID: "s" + id,
					Tool: model.ToolClaudeCode, Model: "claude-opus-5",
					Project: "demo", Timestamp: fixedNow, OutputTokens: 1_000_000,
				}},
			})
			if err != nil {
				writerErr <- err
				return
			}
		}
	}()

	for scrape := 0; scrape < 40; scrape++ {
		got := gather(t, c)

		cost := got[`tokensight_estimated_cost_usd_total{model="claude-opus-5",project="demo",tool="claude-code"}`]
		sessionSum := got[`tokensight_session_cost_usd_sum{project="demo",tool="claude-code"}`]
		sessions := got[`tokensight_session_cost_usd_count{project="demo",tool="claude-code"}`]

		if math.Abs(cost-sessionSum) > costEpsilon {
			t.Fatalf("scrape %d saw two different instants: estimated_cost_usd_total = %v "+
				"but session_cost_usd_sum = %v", scrape, cost, sessionSum)
		}
		// One session per request in this fixture, so the count has to line up
		// with the dollars too.
		if want := sessions * costPerRequest; math.Abs(sessionSum-want) > costEpsilon {
			t.Fatalf("scrape %d: %v sessions at $%v each should be %v, got %v",
				scrape, sessions, costPerRequest, want, sessionSum)
		}
	}

	close(done)
	if err := <-writerErr; err != nil {
		t.Fatalf("concurrent writer: %v", err)
	}
}
