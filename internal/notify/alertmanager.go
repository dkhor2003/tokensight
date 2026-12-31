package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultAlertmanagerURL matches the port docker/docker-compose.yml publishes
// on loopback.
const DefaultAlertmanagerURL = "http://localhost:9093"

// Alert is the subset of Alertmanager's v2 GettableAlert this package reads.
//
// Deliberately partial: the full schema carries receivers, generator URLs and
// silence IDs that nothing here displays, and decoding fields we ignore would
// only create maintenance work the next time Alertmanager adds one.
type Alert struct {
	Fingerprint string            `json:"fingerprint"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	Status      struct {
		// State is "active", "suppressed" (silenced or inhibited) or
		// "unprocessed".
		State string `json:"state"`
	} `json:"status"`
}

// Alert states as reported by Alertmanager.
const (
	stateActive     = "active"
	stateSuppressed = "suppressed"
)

// Notification renders an alert for the desktop.
//
// Title prefers the `summary` annotation because docker/alerts.yml writes one
// for every rule and it already reads as a sentence ("Daily budget exceeded
// (125%)"). alertname is the fallback so that a rule added later without
// annotations still produces something identifiable rather than a blank popup.
func (a Alert) Notification(resolved bool) Notification {
	title := a.Annotations["summary"]
	if title == "" {
		title = a.Labels["alertname"]
	}
	if title == "" {
		title = "TokenSight alert"
	}
	if resolved {
		title = "Resolved: " + title
	}

	body := a.Annotations["description"]
	if body == "" {
		body = "No description. Labels: " + labelSummary(a.Labels)
	}

	return Notification{
		Title:    title,
		Body:     body,
		Severity: a.Labels["severity"],
		Resolved: resolved,
	}
}

func labelSummary(labels map[string]string) string {
	parts := make([]string, 0, len(labels))
	for _, k := range []string{"alertname", "severity", "period", "tool"} {
		if v, ok := labels[k]; ok {
			parts = append(parts, k+"="+v)
		}
	}
	if len(parts) == 0 {
		return "(none)"
	}
	return strings.Join(parts, " ")
}

// Client reads alerts from Alertmanager.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// NewClient returns a client with a bounded timeout.
//
// Short by HTTP standards because Alertmanager is on loopback and the poll
// loop must not stall: a request that has not answered in five seconds is not
// going to, and the next tick is a better recovery than a long wait.
func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}
}

// Alerts fetches the current alert set.
//
// Suppressed and unprocessed alerts are requested alongside active ones, even
// though only active ones are notified. The tracker needs to tell "this alert
// stopped firing" from "this alert got silenced" — if silenced alerts were
// simply absent from the response, silencing one would look identical to it
// resolving and would pop a misleading "Resolved:" notification.
func (c *Client) Alerts(ctx context.Context) ([]Alert, error) {
	u, err := url.Parse(c.BaseURL + "/api/v2/alerts")
	if err != nil {
		return nil, fmt.Errorf("parse alertmanager url: %w", err)
	}
	q := u.Query()
	q.Set("active", "true")
	q.Set("silenced", "true")
	q.Set("inhibited", "true")
	q.Set("unprocessed", "true")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query alertmanager: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// Bounded read: an error body is for a human, and an unbounded one
		// from a misconfigured URL pointing at something else entirely should
		// not be pulled into memory.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("alertmanager returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var alerts []Alert
	if err := json.NewDecoder(resp.Body).Decode(&alerts); err != nil {
		return nil, fmt.Errorf("decode alertmanager response: %w", err)
	}
	return alerts, nil
}
