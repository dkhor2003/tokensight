package notify

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"
)

// DefaultInterval is how often Alertmanager is polled.
//
// 15s against a loopback HTTP endpoint is free, and it is two orders of
// magnitude below the shortest `for:` window in docker/alerts.yml — so poll
// latency is never what decides how quickly you hear about a breach.
const DefaultInterval = 15 * time.Second

// tracker decides which alerts are new, so that polling produces one
// notification per transition rather than one per tick.
//
// State is in memory and deliberately not persisted. A restart therefore
// re-notifies whatever is currently firing, exactly once. The alternative — a
// notify_state table — would add a schema version for a convenience feature,
// and one repeat popup after a manual restart is a smaller cost than a
// migration. It also self-corrects, which a stale persisted fingerprint would
// not.
type tracker struct {
	// notified maps fingerprint -> the alert as it was when notified, so a
	// resolution can be rendered with the original summary text. Alertmanager
	// drops a resolved alert from its API entirely, so by the time we notice,
	// the only copy of its annotations is this one.
	notified map[string]Alert
}

func newTracker() *tracker { return &tracker{notified: map[string]Alert{}} }

// transitions returns the notifications to send for one poll result.
//
// Three cases, and the middle one is why suppressed alerts are fetched at all:
//
//   - active and not yet notified -> fire
//   - previously notified, now suppressed -> forget it, send NOTHING. It was
//     silenced or inhibited by a rule in alertmanager.yml, and announcing
//     "Resolved" would be a false statement about the budget.
//   - previously notified, now absent -> resolved. Alertmanager removes an
//     alert once it stops firing, so absence is the resolution signal.
func (t *tracker) transitions(alerts []Alert) []Notification {
	var out []Notification

	present := make(map[string]bool, len(alerts))
	for _, a := range alerts {
		present[a.Fingerprint] = true
	}

	// Sorted so that a tick delivering several alerts is deterministic —
	// otherwise map order would make the tests flaky and the notification
	// order arbitrary.
	sorted := append([]Alert(nil), alerts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Fingerprint < sorted[j].Fingerprint })

	for _, a := range sorted {
		_, seen := t.notified[a.Fingerprint]
		switch {
		case a.Status.State == stateActive && !seen:
			t.notified[a.Fingerprint] = a
			out = append(out, a.Notification(false))
		case a.Status.State == stateSuppressed && seen:
			delete(t.notified, a.Fingerprint)
		}
	}

	var gone []string
	for fp := range t.notified {
		if !present[fp] {
			gone = append(gone, fp)
		}
	}
	sort.Strings(gone)
	for _, fp := range gone {
		out = append(out, t.notified[fp].Notification(true))
		delete(t.notified, fp)
	}

	return out
}

// Options configures a notify run.
type Options struct {
	// Client reads alerts. Required.
	Client *Client

	// Notifier delivers them. Required.
	Notifier Notifier

	// Interval is the poll period. Default 15s.
	Interval time.Duration

	// Once polls a single time and returns, for testing a setup without
	// leaving a process behind.
	Once bool

	// Out receives status and error lines. Nil discards them.
	Out io.Writer
}

func (o Options) withDefaults() Options {
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	return o
}

// Run polls Alertmanager until ctx is canceled.
//
// Neither a failed poll nor a failed notification ends the loop. Alertmanager
// restarting, or a desktop session that went away, is a transient condition —
// and a notifier that exits on the first error is one that is not running
// later, when the alert it exists for finally fires. Errors are reported to
// Out and the loop continues.
//
// A failed poll deliberately does NOT clear the tracker. Treating "cannot
// reach Alertmanager" as "everything resolved" would pop a false all-clear
// every time the stack restarted.
func Run(ctx context.Context, opts Options) error {
	opts = opts.withDefaults()

	if opts.Client == nil || opts.Notifier == nil {
		return fmt.Errorf("notify: client and notifier are required")
	}

	t := newTracker()

	poll := func() {
		alerts, err := opts.Client.Alerts(ctx)
		if err != nil {
			// ctx cancellation surfaces here as a request error; the loop
			// below is what actually returns, so this stays quiet about it.
			if ctx.Err() == nil {
				fmt.Fprintf(opts.Out, "poll failed: %v\n", err)
			}
			return
		}
		for _, n := range t.transitions(alerts) {
			if err := opts.Notifier.Notify(ctx, n); err != nil && ctx.Err() == nil {
				fmt.Fprintf(opts.Out, "notify failed: %v\n", err)
			}
		}
	}

	poll()
	if opts.Once {
		return nil
	}

	ticker := time.NewTicker(opts.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			poll()
		}
	}
}
