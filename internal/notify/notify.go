// Package notify turns firing Alertmanager alerts into desktop notifications.
//
// It POLLS Alertmanager rather than receiving webhooks from it. A webhook
// would mean binding a listening socket that renders arbitrary POST bodies as
// desktop popups — and because the Prometheus stack runs in containers, that
// socket could not be loopback-only: containers reach the host at the bridge
// address, not 127.0.0.1. Polling is outbound-only, needs no open port, and
// inherits Alertmanager's grouping and inhibit rules instead of re-deriving
// them. The cost is latency bounded by the poll interval, which is nothing
// next to the `for:` windows in docker/alerts.yml.
//
// Alert text is attacker-reachable in principle (it flows from log data
// through metric labels into annotations), and it ends up on a screen. Nothing
// here builds a shell command string: every notifier execs an argv slice, and
// the two platforms whose notification API is a scripting language receive
// their text through the environment rather than through the script source.
package notify

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Notification is one desktop message.
type Notification struct {
	Title    string // "Daily budget exceeded (125%)"
	Body     string
	Severity string // "critical" | "warning" | "info"; anything else is treated as info
	Resolved bool
}

// Notifier delivers a notification to whatever this machine's desktop is.
//
// Probe exists because "the binary is installed" and "notifications actually
// appear" are different claims. On WSL, `notify-send` is present and exits 0
// on nothing at all when no D-Bus notification daemon is running; on a
// headless box the same is true. A notifier that cannot notify has to say so
// at startup, because the alternative is discovering it the first time you
// are over budget — which is the exact silence this whole feature exists to
// break.
type Notifier interface {
	Name() string

	// Probe sends a real test notification at the given severity.
	//
	// Severity is a parameter because the critical path is not the same code
	// path: a critical alert asks for a toast that persists until dismissed,
	// and a probe that only ever sent an info notification would leave the
	// one path that matters most unexercised until a real breach.
	Probe(ctx context.Context, severity string) error

	Notify(ctx context.Context, n Notification) error
}

// commandNotifier runs an external program.
//
// args and env are built per notification. Text is passed as discrete argv
// elements or as environment values — never concatenated into a command line
// — so an annotation containing `; rm -rf ~` or a stray quote is inert data.
type commandNotifier struct {
	name string
	path string
	args func(Notification) []string
	env  func(Notification) []string
}

func (c *commandNotifier) Name() string { return c.name }

func (c *commandNotifier) Notify(ctx context.Context, n Notification) error {
	// A notification that hangs must not wedge the poll loop: a desktop
	// mechanism that stopped answering is a reason to move on, not to stop
	// watching the budget.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, c.path, c.args(n)...)
	cmd.SysProcAttr = hiddenWindow()
	if c.env != nil {
		cmd.Env = append(environ(), c.env(n)...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", c.name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Probe sends a real notification.
//
// Not a version check or a stat of the binary: the failure this is here to
// catch is a mechanism that exists, exits successfully, and displays nothing.
// Only actually delivering one proves the path end to end, and the cost is a
// single notification at startup saying the notifier works.
func (c *commandNotifier) Probe(ctx context.Context, severity string) error {
	return c.probeVia(ctx, severity, nil)
}

// probeVia builds the test notification and hands it to deliver, defaulting to
// actually sending it. The seam exists so a test can assert what the probe
// says at each severity without executing a desktop command.
func (c *commandNotifier) probeVia(ctx context.Context, severity string, deliver func(Notification)) error {
	body := "Budget and exporter-health alerts will appear here."
	if strings.EqualFold(severity, "critical") {
		body = "This is what a budget breach looks like. It should stay on screen until dismissed."
	}
	n := Notification{
		Title:    "TokenSight notifications are working",
		Body:     body,
		Severity: severity,
	}
	if deliver != nil {
		deliver(n)
		return nil
	}
	return c.Notify(ctx, n)
}

// terminalNotifier is the fallback when no desktop mechanism works.
//
// It always succeeds, which is what makes it a safe last resort — but it is
// chosen loudly, never silently, so that nobody believes they have desktop
// alerts when what they have is a line of text in a terminal they may have
// closed.
type terminalNotifier struct {
	out io.Writer
	// bell is separate so tests can assert on the text without a \a in the
	// golden string.
	bell bool
}

func (t *terminalNotifier) Name() string { return "terminal" }

func (t *terminalNotifier) Probe(context.Context, string) error { return nil }

func (t *terminalNotifier) Notify(_ context.Context, n Notification) error {
	prefix := "ALERT"
	if n.Resolved {
		prefix = "RESOLVED"
	}
	bell := ""
	if t.bell {
		bell = "\a"
	}
	_, err := fmt.Fprintf(t.out, "%s[%s] %s — %s\n", bell, prefix, n.Title, n.Body)
	return err
}

// NewTerminal returns the fallback notifier, exported for the CLI to name it
// explicitly with --notifier=terminal.
func NewTerminal(out io.Writer) Notifier { return &terminalNotifier{out: out, bell: true} }

// Select probes each candidate in order and returns the first that works.
//
// Every failure is reported to `out` with the reason. This is the one piece of
// output that matters on a machine where notifications do not work: it turns
// "I never got a popup" into a line naming the mechanism and the error, at
// startup, before any alert depends on it.
//
// Falls back to the terminal notifier, which cannot fail. Returns the chosen
// notifier and whether a desktop mechanism was found.
func Select(ctx context.Context, candidates []Notifier, out io.Writer, severity string) (Notifier, bool) {
	for _, c := range candidates {
		err := c.Probe(ctx, severity)
		if err == nil {
			fmt.Fprintf(out, "desktop notifications: using %s\n", c.Name())
			return c, true
		}
		fmt.Fprintf(out, "desktop notifications: %s unavailable: %v\n", c.Name(), err)
	}

	fmt.Fprintf(out, "desktop notifications: none available, falling back to this terminal.\n")
	fmt.Fprintf(out, "%s\n", DefaultHint())
	return NewTerminal(out), false
}

// errEmptyCommand is returned when --notify-command is given no program.
var errEmptyCommand = fmt.Errorf("notify command is empty")
