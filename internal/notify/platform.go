package notify

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Environment variable names used to hand text to the two platforms whose
// notification API is a scripting language.
//
// AppleScript and PowerShell both take their input as source code, so
// interpolating an alert annotation into either one is a code-injection
// surface reachable from log data. Reading the values out of the environment
// instead means the script text is a constant in this file and the alert text
// is never parsed as anything.
const (
	envTitle       = "TOKENSIGHT_NOTIFY_TITLE"
	envBody        = "TOKENSIGHT_NOTIFY_BODY"
	envAppID       = "TOKENSIGHT_NOTIFY_APPID"
	envScenario    = "TOKENSIGHT_NOTIFY_SCENARIO"
	envFallbackApp = "TOKENSIGHT_NOTIFY_FALLBACK_APPID"
)

// windowsAppID is the Application User Model ID the toast is attributed to.
//
// Windows refuses to display a toast from an AUMID it does not know, so this
// borrows the one Windows PowerShell registers for itself rather than
// registering a shortcut for tokensight — which would mean writing to the
// Start Menu from a CLI that is meant to be a single file you can delete.
//
// Verified present on Windows 11 (build 26200). It is NOT guaranteed: a
// Server SKU or a stripped image may not register it, which is what
// windowsFallbackAppID is for.
const windowsAppID = `{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe`

// windowsFallbackAppID is registered under HKCU on the fly if the borrowed
// AUMID above is rejected.
//
// A single user-scoped registry key (no admin, no installer, no Start Menu
// entry), written only when the first attempt has already failed — the same
// thing every toast-capable PowerShell module does. Delete it with:
//
//	Remove-Item -Path 'HKCU:\SOFTWARE\Classes\AppUserModelId\TokenSight' -Recurse
const windowsFallbackAppID = "TokenSight"

// powershellToastScript displays a two-line toast.
//
// A constant: every piece of variable data reaches it through $env:. Kept on
// one line per statement because PowerShell -Command takes it as a single
// argument and a multi-line string would need quoting rules that differ
// between cmd.exe and direct exec.
//
// The scenario attribute is what makes a critical alert STAY on screen instead
// of fading after a few seconds. A budget breach that auto-dismissed while the
// user was looking at another window would be a notification they never saw,
// which is the whole failure this feature exists to prevent. Set only when
// non-empty, because a scenario on a routine info toast would make it sticky
// and train the user to dismiss reflexively.
const powershellToastScript = `$ErrorActionPreference='Stop';` +
	`[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType=WindowsRuntime]|Out-Null;` +
	`$t=[Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02);` +
	`$x=$t.GetElementsByTagName('text');` +
	`$x.Item(0).AppendChild($t.CreateTextNode($env:TOKENSIGHT_NOTIFY_TITLE))|Out-Null;` +
	`$x.Item(1).AppendChild($t.CreateTextNode($env:TOKENSIGHT_NOTIFY_BODY))|Out-Null;` +
	`if($env:TOKENSIGHT_NOTIFY_SCENARIO){$t.DocumentElement.SetAttribute('scenario',$env:TOKENSIGHT_NOTIFY_SCENARIO)};` +
	`$n=New-Object Windows.UI.Notifications.ToastNotification $t;` +
	// Borrowed AUMID first. If Windows does not know it, register a
	// user-scoped one and retry, so a Server SKU or a stripped image still
	// gets a toast instead of a fallback to the terminal.
	`try{[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($env:TOKENSIGHT_NOTIFY_APPID).Show($n)}` +
	`catch{` +
	`$k='HKCU:\SOFTWARE\Classes\AppUserModelId\'+$env:TOKENSIGHT_NOTIFY_FALLBACK_APPID;` +
	`if(-not(Test-Path $k)){New-Item -Path $k -Force|Out-Null};` +
	`Set-ItemProperty -Path $k -Name DisplayName -Value 'TokenSight';` +
	`[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($env:TOKENSIGHT_NOTIFY_FALLBACK_APPID).Show($n)}`

// appleScriptNotify displays a notification.
//
// `system attribute` reads an environment variable, which keeps the alert text
// out of the script source. Same reasoning as the PowerShell script above.
const appleScriptNotify = `display notification (system attribute "` + envBody + `") ` +
	`with title (system attribute "` + envTitle + `")`

func environ() []string { return os.Environ() }

// scenario maps a severity onto a Windows toast scenario.
//
// "reminder" keeps the toast on screen until the user dismisses it. Reserved
// for critical, which in docker/alerts.yml means a budget actually exceeded —
// the one case where being missed defeats the purpose. Everything else gets
// the default transient toast.
func scenario(severity string) string {
	if strings.EqualFold(severity, "critical") {
		return "reminder"
	}
	return ""
}

// urgency maps a Prometheus severity label onto libnotify's three levels.
//
// Unknown severities become "normal" rather than being rejected: `severity` is
// a label set in docker/alerts.yml, and a rule added later with a value this
// function has not seen should still produce a notification.
//
// "critical" is also what makes dunst and most libnotify daemons show a
// notification with NO timeout, so the Linux path gets the same persistence as
// the Windows scenario above without any extra plumbing.
func urgency(severity string) string {
	switch strings.ToLower(severity) {
	case "critical":
		return "critical"
	case "info":
		return "low"
	default:
		return "normal"
	}
}

// notifySend is the libnotify path: Linux desktops, and WSL when a
// notification daemon (dunst, mako, a full desktop environment) is running.
//
// "--" terminates option parsing, so an alert summary that happens to start
// with a dash is a title rather than an unknown flag.
func notifySend(path string) Notifier {
	return &commandNotifier{
		name: "notify-send",
		path: path,
		args: func(n Notification) []string {
			return []string{
				"--app-name=tokensight",
				"-u", urgency(n.Severity),
				"--", n.Title, n.Body,
			}
		},
	}
}

// wslenvShare builds the WSLENV value that lets our variables cross into a
// Windows process.
//
// WSL does NOT pass the Linux environment to a Windows executable. Only
// variables named in WSLENV cross, and the flag says which DIRECTION: /w is
// "share when invoking Win32 from WSL", which is this one. (/u is the
// opposite direction and looks equally plausible in the docs — it silently
// shares nothing here, which is how this bug survived its first fix.)
// Without it, $env:TOKENSIGHT_NOTIFY_APPID is empty
// inside PowerShell and CreateToastNotifier fails with "The parameter is
// incorrect. applicationId" — which reads like a bad AUMID and is actually an
// empty one. The title and body vanish the same way, so the first version that
// "worked" would have shown a blank toast.
//
// Any WSLENV the user already set is preserved: clobbering it would break
// whatever else in their shell depends on it.
func wslenvShare(existing string, names ...string) string {
	parts := make([]string, 0, len(names)+1)
	if existing != "" {
		parts = append(parts, existing)
	}
	for _, n := range names {
		parts = append(parts, n+"/w")
	}
	return strings.Join(parts, ":")
}

// gdbusNotify speaks to the notification daemon over D-Bus directly.
//
// The fallback for a desktop that HAS a notification daemon but not
// libnotify-bin — a common split, since notify-send is a separate package on
// Debian and Ubuntu while gdbus arrives with glib2, which a graphical session
// already depends on.
//
// Every value is a discrete argv element, so the same injection guarantee as
// notify-send holds. The final argument is the expiry in milliseconds: 0 means
// "never expire", which is how a critical alert gets the same persistence here
// as scenario="reminder" does on Windows.
func gdbusNotify(path string) Notifier {
	return &commandNotifier{
		name: "gdbus",
		path: path,
		args: func(n Notification) []string {
			expiry := "5000"
			if strings.EqualFold(n.Severity, "critical") {
				expiry = "0"
			}
			return []string{
				"call", "--session",
				"--dest", "org.freedesktop.Notifications",
				"--object-path", "/org/freedesktop/Notifications",
				"--method", "org.freedesktop.Notifications.Notify",
				"tokensight", "0", "dialog-warning",
				n.Title, n.Body, "[]", "{}", expiry,
			}
		},
	}
}

// powershellToast is the Windows path, and the WSL path when Windows interop
// is working.
//
// wsl adds the WSLENV plumbing. It is a parameter rather than a global lookup
// so a test can assert both shapes from either platform.
func powershellToast(path string, wsl bool) Notifier {
	return &commandNotifier{
		name: "powershell-toast",
		path: path,
		args: func(Notification) []string {
			return []string{"-NoProfile", "-NonInteractive", "-Command", powershellToastScript}
		},
		env: func(n Notification) []string {
			env := []string{
				envTitle + "=" + n.Title,
				envBody + "=" + n.Body,
				envAppID + "=" + windowsAppID,
				envFallbackApp + "=" + windowsFallbackAppID,
				envScenario + "=" + scenario(n.Severity),
			}
			if wsl {
				env = append(env, "WSLENV="+wslenvShare(os.Getenv("WSLENV"),
					envTitle, envBody, envAppID, envFallbackApp, envScenario))
			}
			return env
		},
	}
}

// osascriptNotify is the macOS path. Nothing to install: osascript ships with
// the OS.
func osascriptNotify(path string) Notifier {
	return &commandNotifier{
		name: "osascript",
		path: path,
		args: func(Notification) []string {
			return []string{"-e", appleScriptNotify}
		},
		env: func(n Notification) []string {
			return []string{envTitle + "=" + n.Title, envBody + "=" + n.Body}
		},
	}
}

// Custom builds a notifier from a user-supplied argv.
//
// argv[0] is the program; every element is scanned for the placeholders
// {{.Title}}, {{.Body}} and {{.Severity}}, which are replaced WITHIN that
// element. Because substitution happens per-element and the result is passed
// to exec without a shell, a placeholder expanding to text containing spaces,
// semicolons or quotes stays one argument.
func Custom(argv []string) (Notifier, error) {
	if len(argv) == 0 {
		return nil, errEmptyCommand
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, err
	}
	rest := append([]string(nil), argv[1:]...)
	return &commandNotifier{
		name: "custom:" + argv[0],
		path: path,
		args: func(n Notification) []string {
			out := make([]string, len(rest))
			for i, a := range rest {
				r := strings.NewReplacer(
					"{{.Title}}", n.Title,
					"{{.Body}}", n.Body,
					"{{.Severity}}", n.Severity,
					"{{.Urgency}}", urgency(n.Severity),
				)
				out[i] = r.Replace(a)
			}
			return out
		},
		env: func(n Notification) []string {
			return []string{envTitle + "=" + n.Title, envBody + "=" + n.Body}
		},
	}, nil
}

// isWSL reports whether this Linux kernel is WSL.
//
// WSL is the one platform where BOTH mechanisms are plausible and BOTH
// commonly fail: powershell.exe is on PATH but unusable when the WSLInterop
// binfmt registration is missing (systemd=true drops it on some builds), and
// notify-send is installed but silently does nothing without a notification
// daemon. Hence an ordered list and a probe rather than a guess.
func isWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	b, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	v := strings.ToLower(string(b))
	return strings.Contains(v, "microsoft") || strings.Contains(v, "wsl")
}

// Candidates returns the notifiers to probe, most native first.
//
// goos and wsl are parameters rather than package-level lookups so that every
// platform's argv can be asserted from a test running on any platform. Nothing
// in this package is behind a build tag: a Windows toast built only on Windows
// is a Windows toast nobody reviews.
func Candidates(goos string, wsl bool, lookPath func(string) (string, error)) []Notifier {
	var out []Notifier

	add := func(name string, build func(string) Notifier) {
		path, err := lookPath(name)
		if err != nil {
			return
		}
		out = append(out, build(path))
	}
	toast := func(path string) Notifier { return powershellToast(path, wsl) }

	switch {
	case goos == "darwin":
		add("osascript", osascriptNotify)
	case goos == "windows":
		add("powershell.exe", toast)
		add("powershell", toast)
		// PowerShell 7 last: it cannot load WinRT types without a
		// compatibility shim, so it usually fails the probe — but it is worth
		// trying on a machine where Windows PowerShell 5.1 has been removed,
		// and the probe costs one failed attempt at startup.
		add("pwsh.exe", toast)
	case wsl:
		// Interop first: a real Windows toast lands in the Action Center and
		// survives the WSLg window not being open. The Linux mechanisms are
		// the fallback for a distro running its own notification daemon.
		add("powershell.exe", toast)
		add("notify-send", notifySend)
		add("gdbus", gdbusNotify)
	default:
		add("notify-send", notifySend)
		add("gdbus", gdbusNotify)
	}
	return out
}

// Hint returns what to install or fix when no notifier worked.
//
// The message a user actually needs at that moment. Without it, "none
// available" is a dead end that sends them to a search engine; with it, the
// fallback to the terminal is a temporary state with a known exit.
func Hint(goos string, wsl bool) string {
	switch {
	case wsl:
		return "WSL: for Windows toasts, restore interop with\n" +
			"  sudo sh -c 'echo \":WSLInterop:M::MZ::/init:PF\" > /usr/lib/binfmt.d/WSLInterop.conf'\n" +
			"  sudo systemctl restart systemd-binfmt\n" +
			"or install a notification daemon inside the distro: sudo apt install dunst"
	case goos == "linux":
		return "Linux: install the client and a daemon, e.g.\n" +
			"  sudo apt install libnotify-bin dunst      # Debian/Ubuntu\n" +
			"  sudo dnf install libnotify dunst          # Fedora\n" +
			"A desktop session (GNOME/KDE) already runs a daemon; a headless or SSH\n" +
			"session has no desktop to draw on, which is the usual reason this fails."
	case goos == "darwin":
		return "macOS: notifications are unsupported and unverified — see the README."
	case goos == "windows":
		return "Windows: PowerShell was not found on PATH. Ensure\n" +
			"  %SystemRoot%\\System32\\WindowsPowerShell\\v1.0\n" +
			"is on PATH, or pass --notify-command."
	default:
		return "Pass --notify-command to name a notifier for this platform."
	}
}

// DefaultHint is Hint for the machine this is running on.
func DefaultHint() string { return Hint(runtime.GOOS, isWSL()) }

// DefaultCandidates is Candidates for the machine this is running on.
func DefaultCandidates() []Notifier {
	return Candidates(runtime.GOOS, isWSL(), exec.LookPath)
}
