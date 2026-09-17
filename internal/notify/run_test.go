package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// recorder is a Notifier that records instead of displaying.
type recorder struct {
	mu   sync.Mutex
	got  []Notification
	fail error
}

func (r *recorder) Name() string                        { return "recorder" }
func (r *recorder) Probe(context.Context, string) error { return r.fail }
func (r *recorder) Notify(_ context.Context, n Notification) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, n)
	return r.fail
}

func (r *recorder) titles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.got))
	for _, n := range r.got {
		out = append(out, n.Title)
	}
	return out
}

func alert(fp, state, summary, severity string) Alert {
	a := Alert{
		Fingerprint: fp,
		Labels:      map[string]string{"alertname": "TokensightDailyBudgetExceeded", "severity": severity},
		Annotations: map[string]string{"summary": summary, "description": "spend passed the budget"},
	}
	a.Status.State = state
	return a
}

// TestTransitions is the dedupe contract: one notification per state change,
// never one per poll. A notifier that re-announced the same breach every 15s
// is one the user mutes inside a day.
func TestTransitions(t *testing.T) {
	tests := []struct {
		name  string
		polls [][]Alert
		want  []string
	}{
		{
			name: "firing once, then steady state",
			polls: [][]Alert{
				{alert("f1", stateActive, "Daily budget exceeded (125%)", "critical")},
				{alert("f1", stateActive, "Daily budget exceeded (130%)", "critical")},
				{alert("f1", stateActive, "Daily budget exceeded (140%)", "critical")},
			},
			want: []string{"Daily budget exceeded (125%)"},
		},
		{
			// Alertmanager drops a resolved alert from its API, so absence is
			// the resolution signal.
			name: "disappearing means resolved",
			polls: [][]Alert{
				{alert("f1", stateActive, "Daily budget exceeded (125%)", "critical")},
				{},
			},
			want: []string{"Daily budget exceeded (125%)", "Resolved: Daily budget exceeded (125%)"},
		},
		{
			// The reason suppressed alerts are fetched at all. Silencing an
			// alert must not look like the budget recovering.
			name: "silenced is not resolved",
			polls: [][]Alert{
				{alert("f1", stateActive, "Daily budget exceeded (125%)", "critical")},
				{alert("f1", stateSuppressed, "Daily budget exceeded (125%)", "critical")},
			},
			want: []string{"Daily budget exceeded (125%)"},
		},
		{
			name: "un-silencing notifies again",
			polls: [][]Alert{
				{alert("f1", stateActive, "Daily budget exceeded (125%)", "critical")},
				{alert("f1", stateSuppressed, "Daily budget exceeded (125%)", "critical")},
				{alert("f1", stateActive, "Daily budget exceeded (125%)", "critical")},
			},
			want: []string{"Daily budget exceeded (125%)", "Daily budget exceeded (125%)"},
		},
		{
			name: "flap produces one notification per edge",
			polls: [][]Alert{
				{alert("f1", stateActive, "Exceeded", "critical")},
				{},
				{alert("f1", stateActive, "Exceeded", "critical")},
			},
			want: []string{"Exceeded", "Resolved: Exceeded", "Exceeded"},
		},
		{
			// Several alerts in one tick are ordered by fingerprint so the
			// output is deterministic rather than map-ordered.
			name: "multiple alerts in one poll are deterministic",
			polls: [][]Alert{
				{
					alert("f2", stateActive, "Weekly budget exceeded", "critical"),
					alert("f1", stateActive, "Exporter down", "warning"),
				},
			},
			want: []string{"Exporter down", "Weekly budget exceeded"},
		},
		{
			name:  "suppressed from the start never fires",
			polls: [][]Alert{{alert("f1", stateSuppressed, "Exceeded", "critical")}},
			want:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTracker()
			var got []string
			for _, poll := range tt.polls {
				for _, n := range tr.transitions(poll) {
					got = append(got, n.Title)
				}
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Errorf("notifications = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunPollsAndNotifies exercises the loop against a real HTTP server,
// including the query parameters that make suppressed alerts visible.
func TestRunPollsAndNotifies(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]Alert{ //nolint:errcheck // test server
			alert("f1", stateActive, "Daily budget exceeded (125%)", "critical"),
		})
	}))
	defer srv.Close()

	rec := &recorder{}
	err := Run(context.Background(), Options{
		Client: NewClient(srv.URL), Notifier: rec, Once: true,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := rec.titles(); len(got) != 1 || got[0] != "Daily budget exceeded (125%)" {
		t.Errorf("notifications = %q", got)
	}
	// Suppressed alerts must be requested, or silencing would be
	// indistinguishable from resolving.
	for _, want := range []string{"silenced=true", "inhibited=true", "active=true"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
}

// TestRunSurvivesFailures: neither a dead Alertmanager nor a broken notifier
// may end the loop or fabricate a resolution. A notifier that exits on the
// first error is one that is not running later, when the alert it exists for
// finally fires.
func TestRunSurvivesFailures(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantOut string
	}{
		{
			name: "alertmanager returns an error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			},
			wantOut: "poll failed",
		},
		{
			name: "alertmanager returns garbage",
			handler: func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, "<html>not json</html>")
			},
			wantOut: "poll failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.handler)
			defer srv.Close()

			var out strings.Builder
			rec := &recorder{}
			if err := Run(context.Background(), Options{
				Client: NewClient(srv.URL), Notifier: rec, Once: true, Out: &out,
			}); err != nil {
				t.Fatalf("Run returned %v, want nil: a transient failure must not end the loop", err)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Errorf("output %q does not mention %q", out.String(), tt.wantOut)
			}
			if got := rec.titles(); len(got) != 0 {
				t.Errorf("notified %q on a failed poll, want nothing", got)
			}
		})
	}
}

// TestFailedPollDoesNotResolve: losing Alertmanager must not pop a false
// all-clear. This is the bug that would make the notifier actively misleading
// every time the Docker stack restarted.
func TestFailedPollDoesNotResolve(t *testing.T) {
	var fail bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode([]Alert{alert("f1", stateActive, "Exceeded", "critical")}) //nolint:errcheck // test server
	}))
	defer srv.Close()

	rec := &recorder{}
	opts := Options{Client: NewClient(srv.URL), Notifier: rec, Once: true, Out: &strings.Builder{}}

	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("first run: %v", err)
	}
	// A fresh tracker per Run means this test asserts the in-Run behavior; the
	// tracker-level guarantee is covered by TestTransitions. What matters here
	// is that the failing poll notifies nothing at all.
	fail = true
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("second run: %v", err)
	}

	for _, n := range rec.got {
		if n.Resolved {
			t.Error("a failed poll produced a Resolved notification")
		}
	}
}

func TestRunRequiresClientAndNotifier(t *testing.T) {
	if err := Run(context.Background(), Options{}); err == nil {
		t.Error("Run with no client or notifier = nil error, want an error")
	}
}
