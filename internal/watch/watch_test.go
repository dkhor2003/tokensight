package watch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/model"
	"github.com/dkhor2003/tokensight/internal/store"
)

// TestWatchServesMetricsAndPicksUpAppends is the milestone end to end: start
// watch against a log dir, scrape it, append to a session that is still
// running, scrape again and see the new request — without the first one being
// counted twice.
func TestWatchServesMetricsAndPicksUpAppends(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "project-a", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(logPath, []byte(record("u1", "req_1", 1_000_000)+"\n"), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	cfg := &config.Config{LogDirs: map[string]string{
		model.ToolClaudeCode: logDir,
		model.ToolCodex:      filepath.Join(t.TempDir(), "no-codex"),
	}}
	st, err := store.Open(filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, st, Options{
			Listen:   "127.0.0.1:0",
			Interval: 50 * time.Millisecond,
			Out:      io.Discard,
			Ready:    func(addr string) { addrCh <- addr },
		})
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("watch exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("watch never reported a listening address")
	}

	url := "http://" + addr + "/metrics"
	const outputTokens = `tokensight_tokens_total{model="claude-opus-5",project="project-a",tool="claude-code",type="output"}`

	scrapeUntil(t, url, outputTokens+" 1e+06")

	// Waited for separately, not asserted on the body above: the rows and the
	// pass-completion marker commit in that order, so a scrape taken between
	// them legitimately shows the tokens without the liveness timestamp.
	body := scrapeUntil(t, url, `tokensight_last_successful_parse_timestamp_seconds{tool="claude-code"}`)

	// Codex has no log dir here, so it must not claim a healthy parse.
	if strings.Contains(body, `tokensight_last_successful_parse_timestamp_seconds{tool="codex"}`) {
		t.Error("codex reported a successful parse with no log directory")
	}

	// The session writes another request while watch is running.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("reopen log: %v", err)
	}
	if _, err := f.WriteString(record("u2", "req_2", 1_000_000) + "\n"); err != nil {
		t.Fatalf("append: %v", err)
	}
	f.Close()

	// 2e+06, not 3e+06: the re-read of the whole file must not re-count req_1.
	scrapeUntil(t, url, outputTokens+" 2e+06")

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("watch returned %v, want nil on a canceled context", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not shut down after cancellation")
	}
}

// TestWatchFailsOnBusyPort: a watch that cannot serve metrics is not doing its
// job, so binding is checked before the first scan rather than reported
// asynchronously afterwards.
func TestWatchFailsOnBusyPort(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{LogDirs: map[string]string{
		model.ToolClaudeCode: filepath.Join(t.TempDir(), "none"),
	}}

	// Occupy a port by starting one watch, then point a second at it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrCh := make(chan string, 1)
	go func() {
		_ = Run(ctx, cfg, st, Options{
			Listen: "127.0.0.1:0", Interval: time.Hour, Out: io.Discard,
			Ready: func(addr string) { addrCh <- addr },
		})
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(5 * time.Second):
		t.Fatal("first watch never listened")
	}

	err = Run(context.Background(), cfg, st, Options{
		Listen: addr, Interval: time.Hour, Out: io.Discard,
	})
	if err == nil {
		t.Error("second watch on a busy port returned nil, want a bind error")
	}
}

// scrapeUntil polls /metrics until it contains want, and returns that body.
//
// Polling rather than sleeping for one interval: the scan loop and the test
// are not synchronized, and a fixed sleep would either be flaky or slow.
func scrapeUntil(t *testing.T, url, want string) string {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:noctx // bounded by the deadline above
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read metrics body: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200:\n%s", url, resp.StatusCode, body)
		}
		last = string(body)
		if strings.Contains(last, want) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %q in /metrics; last body:\n%s", want, tokensightLines(last))
	return ""
}

func tokensightLines(body string) string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "tokensight_") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// record builds one Claude Code assistant log line.
func record(uuid, requestID string, outputTokens int) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"requestId":%q,`+
		`"sessionId":"s-1","timestamp":"2025-01-01T00:00:00Z","cwd":"/home/dev/project-a",`+
		`"message":{"model":"claude-opus-5","usage":{"input_tokens":0,"output_tokens":%d},`+
		`"content":[{"type":"text","text":"hi"}]}}`, uuid, requestID, outputTokens)
}
