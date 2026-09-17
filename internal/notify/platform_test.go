package notify

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// fakeLookPath resolves only the names given, so a test can describe a machine
// that has osascript but not notify-send regardless of what the test runner
// actually has installed.
func fakeLookPath(available ...string) func(string) (string, error) {
	set := map[string]bool{}
	for _, a := range available {
		set[a] = true
	}
	return func(name string) (string, error) {
		if set[name] {
			return "/usr/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}
}

// TestCandidates pins the per-platform dispatch. Every case runs on whatever
// OS the suite runs on, which is the point of keeping this package free of
// build tags: a Windows toast compiled only on Windows is one nobody reviews.
func TestCandidates(t *testing.T) {
	tests := []struct {
		name      string
		goos      string
		wsl       bool
		available []string
		want      []string
	}{
		{
			name: "macos uses osascript",
			goos: "darwin", available: []string{"osascript"},
			want: []string{"osascript"},
		},
		{
			name: "windows uses a toast",
			goos: "windows", available: []string{"powershell.exe"},
			want: []string{"powershell-toast"},
		},
		{
			// PowerShell 7 ranks last: it cannot load WinRT types without a
			// shim, so it is a long shot kept for machines with no Windows
			// PowerShell 5.1 at all.
			name: "windows falls back to pwsh",
			goos: "windows", available: []string{"pwsh.exe"},
			want: []string{"powershell-toast"},
		},
		{
			name: "plain linux uses notify-send then gdbus",
			goos: "linux", available: []string{"notify-send", "gdbus"},
			want: []string{"notify-send", "gdbus"},
		},
		{
			// The common Debian/Ubuntu split: a desktop session has a
			// notification daemon and glib, but libnotify-bin is a separate
			// package that may not be installed.
			name: "linux without libnotify-bin still has gdbus",
			goos: "linux", available: []string{"gdbus"},
			want: []string{"gdbus"},
		},
		{
			// Both mechanisms are plausible on WSL and both commonly fail, so
			// both are offered and the probe decides. Interop first: a real
			// toast reaches the Action Center.
			name: "wsl offers interop then libnotify",
			goos: "linux", wsl: true,
			available: []string{"powershell.exe", "notify-send", "gdbus"},
			want:      []string{"powershell-toast", "notify-send", "gdbus"},
		},
		{
			name: "wsl without interop still offers libnotify",
			goos: "linux", wsl: true, available: []string{"notify-send"},
			want: []string{"notify-send"},
		},
		{
			// Nothing installed is not a crash: the caller falls back to the
			// terminal and says so.
			name: "nothing available yields no candidates",
			goos: "linux", available: nil,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Candidates(tt.goos, tt.wsl, fakeLookPath(tt.available...))
			if len(got) != len(tt.want) {
				t.Fatalf("got %d candidates, want %d", len(got), len(tt.want))
			}
			for i, w := range tt.want {
				if got[i].Name() != w {
					t.Errorf("candidate[%d] = %q, want %q", i, got[i].Name(), w)
				}
			}
		})
	}
}

// hostile is the string this package exists to render harmlessly: shell
// metacharacters, quotes and an AppleScript/PowerShell string terminator.
const hostile = `"; rm -rf ~; echo '` + "`whoami`" + `" $(id) --flag`

// TestTextIsNeverInterpreted is the security test.
//
// Alert text originates in log data, travels through metric labels into
// annotations, and ends up rendered on a desktop. The rule is that it is
// always DATA: either a discrete argv element or an environment value, never
// part of a command line or of a script's source.
func TestTextIsNeverInterpreted(t *testing.T) {
	n := Notification{Title: hostile, Body: hostile, Severity: "critical"}

	tests := []struct {
		name     string
		notifier Notifier
		// wantArgvContains asserts the text arrives as its own argv element.
		wantArgvContains bool
		// wantEnvContains asserts the text arrives through the environment.
		wantEnvContains bool
	}{
		{name: "notify-send", notifier: notifySend("/usr/bin/notify-send"), wantArgvContains: true},
		{name: "osascript", notifier: osascriptNotify("/usr/bin/osascript"), wantEnvContains: true},
		{name: "powershell", notifier: powershellToast("/usr/bin/powershell.exe", false), wantEnvContains: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, ok := tt.notifier.(*commandNotifier)
			if !ok {
				t.Fatalf("not a commandNotifier")
			}

			args := c.args(n)
			var env []string
			if c.env != nil {
				env = c.env(n)
			}

			// Whatever the mechanism, the hostile string must appear as a
			// WHOLE element somewhere — never spliced into a larger string
			// that a shell or script parser will re-read.
			if tt.wantArgvContains && !containsExact(args, hostile) {
				t.Errorf("hostile text is not a discrete argv element: %q", args)
			}
			if tt.wantEnvContains && !containsExact(env, envTitle+"="+hostile) {
				t.Errorf("hostile text is not a discrete env value: %q", env)
			}

			// And it must never be embedded in the script source, which is
			// the failure mode that would make it executable.
			for _, a := range args {
				if a != hostile && strings.Contains(a, hostile) {
					t.Errorf("hostile text spliced into argument %q", a)
				}
			}
		})
	}
}

func containsExact(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// TestCustomSubstitution checks the --notify-command placeholder rules:
// substitution happens inside an element and the result is never re-split, so
// a summary containing spaces stays one argument.
func TestCustomSubstitution(t *testing.T) {
	n := Notification{Title: "Daily budget exceeded (125%)", Body: hostile, Severity: "critical"}

	notifier, err := Custom([]string{"echo", "--title={{.Title}}", "{{.Body}}", "-u", "{{.Urgency}}", "{{.Severity}}"})
	if err != nil {
		t.Fatalf("Custom: %v", err)
	}
	c := notifier.(*commandNotifier)
	got := c.args(n)

	want := []string{"--title=Daily budget exceeded (125%)", hostile, "-u", "critical", "critical"}
	if len(got) != len(want) {
		t.Fatalf("got %d args %q, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCustomRejectsEmpty(t *testing.T) {
	if _, err := Custom(nil); err == nil {
		t.Error("Custom(nil) = nil error, want an error")
	}
}

func TestUrgency(t *testing.T) {
	tests := []struct{ severity, want string }{
		{"critical", "critical"},
		{"CRITICAL", "critical"},
		{"warning", "normal"},
		{"info", "low"},
		// A severity added to alerts.yml later must still notify rather than
		// being dropped for being unrecognized.
		{"page", "normal"},
		{"", "normal"},
	}
	for _, tt := range tests {
		t.Run(tt.severity, func(t *testing.T) {
			if got := urgency(tt.severity); got != tt.want {
				t.Errorf("urgency(%q) = %q, want %q", tt.severity, got, tt.want)
			}
		})
	}
}

// TestCriticalNotificationsPersist pins the property that makes a budget
// breach hard to miss: on Windows a critical alert asks for the "reminder"
// scenario, which stays on screen until dismissed, and on Linux it asks for
// urgency "critical", which most libnotify daemons render with no timeout.
//
// A toast that fades after a few seconds while the user is in another window
// is a toast they never saw — the exact silence this feature exists to break.
// Routine severities stay transient so they do not train reflexive dismissal.
func TestCriticalNotificationsPersist(t *testing.T) {
	tests := []struct {
		severity     string
		wantScenario string
		wantUrgency  string
	}{
		{severity: "critical", wantScenario: "reminder", wantUrgency: "critical"},
		{severity: "warning", wantScenario: "", wantUrgency: "normal"},
		{severity: "info", wantScenario: "", wantUrgency: "low"},
	}

	for _, tt := range tests {
		t.Run(tt.severity, func(t *testing.T) {
			n := Notification{Title: "t", Body: "b", Severity: tt.severity}

			win := powershellToast("/usr/bin/powershell.exe", false).(*commandNotifier)
			if got := envValue(win.env(n), envScenario); got != tt.wantScenario {
				t.Errorf("windows scenario = %q, want %q", got, tt.wantScenario)
			}

			lin := notifySend("/usr/bin/notify-send").(*commandNotifier)
			args := lin.args(n)
			if got := argAfter(args, "-u"); got != tt.wantUrgency {
				t.Errorf("notify-send urgency = %q, want %q", got, tt.wantUrgency)
			}
		})
	}
}

// TestProbeExercisesTheCriticalPath: the probe must be able to send at the
// severity a real breach uses. Before --test-severity it always sent info, so
// the one path that renders differently was never proved until a real alert
// fired.
func TestProbeExercisesTheCriticalPath(t *testing.T) {
	var got []Notification
	rec := &captureNotifier{onNotify: func(n Notification) { got = append(got, n) }}

	if err := rec.Probe(context.Background(), "critical"); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d probe notifications, want 1", len(got))
	}
	if got[0].Severity != "critical" {
		t.Errorf("probe severity = %q, want critical", got[0].Severity)
	}
}

// captureNotifier reuses commandNotifier's Probe by embedding the same
// construction, without executing anything.
type captureNotifier struct {
	onNotify func(Notification)
}

func (c *captureNotifier) Name() string { return "capture" }
func (c *captureNotifier) Probe(ctx context.Context, severity string) error {
	return (&commandNotifier{
		name: "capture",
		args: func(Notification) []string { return nil },
	}).probeVia(ctx, severity, c.onNotify)
}
func (c *captureNotifier) Notify(_ context.Context, n Notification) error {
	c.onNotify(n)
	return nil
}

func envValue(env []string, key string) string {
	for _, e := range env {
		if strings.HasPrefix(e, key+"=") {
			return strings.TrimPrefix(e, key+"=")
		}
	}
	return ""
}

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// TestWSLEnvPlumbing is the regression test for a bug that looked like a bad
// AppID and was actually an empty one.
//
// WSL does not pass the Linux environment to a Windows executable: only
// variables named in WSLENV cross. Without this, every value the PowerShell
// script reads is empty, CreateToastNotifier fails with "The parameter is
// incorrect. applicationId", and the fix people reach for is changing the
// AUMID — which is not the problem.
func TestWSLEnvPlumbing(t *testing.T) {
	n := Notification{Title: "t", Body: "b", Severity: "critical"}

	t.Run("wsl declares the variables", func(t *testing.T) {
		c := powershellToast("/usr/bin/powershell.exe", true).(*commandNotifier)
		got := envValue(c.env(n), "WSLENV")

		// /w is "share when invoking Win32 from WSL". /u is the opposite
		// direction; it is the plausible-looking wrong answer, verified by
		// hand against powershell.exe, so the test pins the direction rather
		// than just the presence of the name.
		for _, want := range []string{envTitle, envBody, envAppID, envScenario} {
			if !strings.Contains(got, want+"/w") {
				t.Errorf("WSLENV %q does not share %s with the /w flag", got, want)
			}
			if strings.Contains(got, want+"/u") {
				t.Errorf("WSLENV %q shares %s with /u, which is the Win32->WSL direction", got, want)
			}
		}
	})

	t.Run("native windows needs no WSLENV", func(t *testing.T) {
		c := powershellToast(`C:\powershell.exe`, false).(*commandNotifier)
		if got := envValue(c.env(n), "WSLENV"); got != "" {
			t.Errorf("WSLENV = %q on native Windows, want empty", got)
		}
	})

	t.Run("an existing WSLENV is preserved", func(t *testing.T) {
		got := wslenvShare("USER_THING/p:OTHER", envTitle)
		if !strings.HasPrefix(got, "USER_THING/p:OTHER:") {
			t.Errorf("WSLENV = %q, want the user's entries kept at the front", got)
		}
		if !strings.Contains(got, envTitle+"/w") {
			t.Errorf("WSLENV = %q, missing our own entry", got)
		}
	})

	t.Run("empty existing WSLENV has no leading separator", func(t *testing.T) {
		got := wslenvShare("", envTitle)
		if strings.HasPrefix(got, ":") {
			t.Errorf("WSLENV = %q, want no leading separator", got)
		}
	})
}

// TestGdbusArgv pins the direct D-Bus call: the fallback for a Linux desktop
// that runs a notification daemon but has no libnotify-bin installed.
func TestGdbusArgv(t *testing.T) {
	tests := []struct {
		severity   string
		wantExpiry string
	}{
		// 0 means "never expire" — the gdbus equivalent of Windows'
		// scenario="reminder", so a budget breach persists here too.
		{severity: "critical", wantExpiry: "0"},
		{severity: "warning", wantExpiry: "5000"},
		{severity: "info", wantExpiry: "5000"},
	}

	for _, tt := range tests {
		t.Run(tt.severity, func(t *testing.T) {
			c := gdbusNotify("/usr/bin/gdbus").(*commandNotifier)
			args := c.args(Notification{Title: hostile, Body: hostile, Severity: tt.severity})

			if got := args[len(args)-1]; got != tt.wantExpiry {
				t.Errorf("expiry = %q, want %q", got, tt.wantExpiry)
			}
			// The same injection guarantee as every other mechanism: text is
			// a discrete argv element, never spliced into a larger string.
			if !containsExact(args, hostile) {
				t.Errorf("hostile text is not a discrete argv element: %q", args)
			}
			for _, want := range []string{"--session", "org.freedesktop.Notifications.Notify"} {
				if !containsExact(args, want) {
					t.Errorf("argv %q missing %q", args, want)
				}
			}
		})
	}
}

// TestWindowsAppIDFallback: the toast script must carry a second, self-
// registered AUMID so a Windows image that does not register the PowerShell
// one still shows a toast rather than dropping to the terminal.
func TestWindowsAppIDFallback(t *testing.T) {
	c := powershellToast(`C:\powershell.exe`, false).(*commandNotifier)
	n := Notification{Title: "t", Body: "b", Severity: "critical"}

	if got := envValue(c.env(n), envFallbackApp); got != windowsFallbackAppID {
		t.Errorf("fallback AppID = %q, want %q", got, windowsFallbackAppID)
	}

	script := strings.Join(c.args(n), " ")
	for _, want := range []string{
		"try{",
		"catch{",
		`HKCU:\SOFTWARE\Classes\AppUserModelId\`,
		"$env:" + envFallbackApp,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("toast script missing %q", want)
		}
	}
	// The registry write must be reachable only from the catch block: an
	// unconditional one would touch the registry on every single notification
	// even when the borrowed AUMID works fine.
	if strings.Index(script, "New-Item") < strings.Index(script, "catch{") {
		t.Error("registry write is not inside the catch block")
	}
}

// TestHintIsActionable: every platform's failure message has to name a
// command or a setting. "none available" with no next step is how a user
// concludes the feature is broken.
func TestHintIsActionable(t *testing.T) {
	tests := []struct {
		name string
		goos string
		wsl  bool
		want string
	}{
		{name: "wsl names the interop fix", goos: "linux", wsl: true, want: "WSLInterop"},
		{name: "linux names the packages", goos: "linux", want: "libnotify-bin"},
		{name: "windows names the PATH entry", goos: "windows", want: "WindowsPowerShell"},
		{name: "macos says unsupported", goos: "darwin", want: "unsupported"},
		{name: "unknown platform still suggests something", goos: "plan9", want: "--notify-command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Hint(tt.goos, tt.wsl); !strings.Contains(got, tt.want) {
				t.Errorf("Hint(%s, wsl=%v) = %q, want it to mention %q", tt.goos, tt.wsl, got, tt.want)
			}
		})
	}
}
