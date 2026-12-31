package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// realAlertmanagerResponse is a captured /api/v2/alerts body from the running
// stack — a genuine TokensightDailyBudgetExceeded, trimmed of fields this
// package ignores. Real shapes, not hand-invented ones, so that a schema
// change upstream shows up here.
const realAlertmanagerResponse = `[
  {
    "annotations": {
      "description": "Estimated spend since local midnight has passed the daily budget. This resolves on its own at the next local midnight, when the period resets.",
      "summary": "Daily budget exceeded (974.3%)"
    },
    "endsAt": "2026-09-17T20:09:56.409Z",
    "fingerprint": "6b1f5a0c9d2e3f41",
    "startsAt": "2026-09-17T20:04:56.409Z",
    "updatedAt": "2026-09-17T20:05:26.412Z",
    "status": { "inhibitedBy": [], "silencedBy": [], "state": "active" },
    "labels": {
      "alertname": "TokensightDailyBudgetExceeded",
      "instance": "localhost:9477",
      "job": "tokensight",
      "period": "daily",
      "severity": "critical"
    }
  }
]`

func TestClientParsesRealResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/alerts" {
			t.Errorf("requested %q, want /api/v2/alerts", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(realAlertmanagerResponse))
	}))
	defer srv.Close()

	alerts, err := NewClient(srv.URL).Alerts(context.Background())
	if err != nil {
		t.Fatalf("Alerts: %v", err)
	}
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}

	a := alerts[0]
	tests := []struct{ name, got, want string }{
		{"fingerprint", a.Fingerprint, "6b1f5a0c9d2e3f41"},
		{"state", a.Status.State, stateActive},
		{"severity", a.Labels["severity"], "critical"},
		{"period", a.Labels["period"], "daily"},
		{"summary", a.Annotations["summary"], "Daily budget exceeded (974.3%)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
			}
		})
	}
}

// TestTrailingSlashURL: a user pasting a URL with a trailing slash must not
// get a 404 from a doubled separator.
func TestTrailingSlashURL(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	if _, err := NewClient(srv.URL + "/").Alerts(context.Background()); err != nil {
		t.Fatalf("Alerts: %v", err)
	}
	if path != "/api/v2/alerts" {
		t.Errorf("path = %q, want /api/v2/alerts", path)
	}
}

func TestNotificationRendering(t *testing.T) {
	tests := []struct {
		name      string
		alert     Alert
		resolved  bool
		wantTitle string
		wantBody  string
	}{
		{
			name:      "summary and description",
			alert:     alert("f1", stateActive, "Daily budget exceeded (125%)", "critical"),
			wantTitle: "Daily budget exceeded (125%)",
			wantBody:  "spend passed the budget",
		},
		{
			name:      "resolved is labelled",
			alert:     alert("f1", stateActive, "Daily budget exceeded (125%)", "critical"),
			resolved:  true,
			wantTitle: "Resolved: Daily budget exceeded (125%)",
		},
		{
			// A rule added later without annotations must still produce an
			// identifiable notification rather than a blank popup.
			name: "falls back to alertname and labels",
			alert: func() Alert {
				a := Alert{
					Fingerprint: "f9",
					Labels:      map[string]string{"alertname": "TokensightParseStale", "severity": "warning", "tool": "claude-code"},
				}
				a.Status.State = stateActive
				return a
			}(),
			wantTitle: "TokensightParseStale",
			wantBody:  "No description. Labels: alertname=TokensightParseStale severity=warning tool=claude-code",
		},
		{
			name: "no labels at all still renders",
			alert: func() Alert {
				a := Alert{Fingerprint: "f0"}
				a.Status.State = stateActive
				return a
			}(),
			wantTitle: "TokenSight alert",
			wantBody:  "No description. Labels: (none)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.alert.Notification(tt.resolved)
			if got.Title != tt.wantTitle {
				t.Errorf("title = %q, want %q", got.Title, tt.wantTitle)
			}
			if tt.wantBody != "" && got.Body != tt.wantBody {
				t.Errorf("body = %q, want %q", got.Body, tt.wantBody)
			}
			if got.Resolved != tt.resolved {
				t.Errorf("resolved = %v, want %v", got.Resolved, tt.resolved)
			}
		})
	}
}

// TestSelectFallsBackLoudly is the failure this feature must never reproduce:
// a notifier that appears to work and displays nothing. Every rejection is
// reported with its reason, and the fallback announces itself.
func TestSelectFallsBackLoudly(t *testing.T) {
	broken := &recorder{fail: errEmptyCommand}

	var out strings.Builder
	n, found := Select(context.Background(), []Notifier{broken}, &out, "info")

	if found {
		t.Error("Select reported a working desktop notifier, want false")
	}
	if n.Name() != "terminal" {
		t.Errorf("fell back to %q, want terminal", n.Name())
	}
	for _, want := range []string{"recorder unavailable", "falling back to this terminal"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q does not mention %q", out.String(), want)
		}
	}
}

func TestSelectPrefersFirstWorking(t *testing.T) {
	broken := &recorder{fail: errEmptyCommand}
	working := &recorder{}

	var out strings.Builder
	n, found := Select(context.Background(), []Notifier{broken, working}, &out, "info")

	if !found || n != Notifier(working) {
		t.Errorf("Select chose %v (found=%v), want the working notifier", n.Name(), found)
	}
	if !strings.Contains(out.String(), "using recorder") {
		t.Errorf("output %q does not name the chosen notifier", out.String())
	}
}

func TestTerminalNotifier(t *testing.T) {
	var out strings.Builder
	n := &terminalNotifier{out: &out}

	_ = n.Notify(context.Background(), Notification{Title: "Daily budget exceeded", Body: "over"})
	_ = n.Notify(context.Background(), Notification{Title: "Daily budget exceeded", Body: "back under", Resolved: true})

	got := out.String()
	for _, want := range []string{"[ALERT] Daily budget exceeded — over", "[RESOLVED] Daily budget exceeded — back under"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}
