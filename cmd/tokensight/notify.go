package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dkhor2003/tokensight/internal/notify"

	"github.com/spf13/cobra"
)

func newNotifyCmd() *cobra.Command {
	var (
		amURL         string
		interval      time.Duration
		once          bool
		probe         bool
		notifyCommand []string
		useTerminal   bool
		testSeverity  string
	)

	cmd := &cobra.Command{
		Use:   "notify",
		Short: "Pop firing alerts onto this machine's desktop",
		Long: "Polls Alertmanager and raises a desktop notification when an alert starts\n" +
			"or stops firing. Requires the Docker stack from docker/docker-compose.yml,\n" +
			"since Alertmanager is what decides an alert is firing.\n\n" +
			"Polls rather than receiving webhooks: a webhook would need a listening\n" +
			"socket reachable from the containers, which on this layout cannot be\n" +
			"loopback-only. Polling is outbound-only and inherits Alertmanager's\n" +
			"grouping and inhibit rules.\n\n" +
			"The mechanism is detected per platform — osascript on macOS, a toast on\n" +
			"Windows, notify-send on Linux — and then PROVED by sending a real test\n" +
			"notification at startup. If none works (no notification daemon, or WSL\n" +
			"without working interop) it says which failed and why, and falls back to\n" +
			"printing alerts in this terminal rather than silently doing nothing.\n\n" +
			"One notification per transition, not per poll. Restarting re-announces\n" +
			"whatever is firing at that moment, exactly once.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			notifier, err := chooseNotifier(cmd, notifyCommand, useTerminal, probe, testSeverity)
			if err != nil {
				return err
			}

			fmt.Fprintf(out, "watching %s every %s\n", amURL, interval)
			return notify.Run(ctx, notify.Options{
				Client:   notify.NewClient(amURL),
				Notifier: notifier,
				Interval: interval,
				Once:     once,
				Out:      out,
			})
		},
	}

	cmd.Flags().StringVar(&amURL, "alertmanager-url", notify.DefaultAlertmanagerURL,
		"base URL of the Alertmanager to poll")
	cmd.Flags().DurationVar(&interval, "interval", notify.DefaultInterval,
		"how often to poll for alert changes")
	cmd.Flags().BoolVar(&once, "once", false,
		"poll a single time and exit, for checking the setup")
	cmd.Flags().BoolVar(&probe, "probe", true,
		"send a test notification at startup to prove the mechanism works")
	cmd.Flags().StringArrayVar(&notifyCommand, "notify-command", nil,
		"run this command instead of the detected mechanism; repeat the flag per argument, "+
			"e.g. --notify-command dunstify --notify-command {{.Title}} --notify-command {{.Body}}. "+
			"Placeholders {{.Title}} {{.Body}} {{.Severity}} {{.Urgency}} are substituted "+
			"within an argument and never re-split, so alert text cannot become a command")
	cmd.Flags().BoolVar(&useTerminal, "terminal", false,
		"skip desktop notifications and print alerts here")
	cmd.Flags().StringVar(&testSeverity, "test-severity", "info",
		"severity of the startup test notification; use critical to see exactly what a "+
			"budget breach looks like, including whether it stays on screen")

	return cmd
}

// chooseNotifier resolves the flags into a notifier.
//
// An explicit --notify-command or --terminal is taken at its word and not
// probed away: if a user names a mechanism, a failure should be an error they
// see, not a silent downgrade to something else.
func chooseNotifier(cmd *cobra.Command, custom []string, terminal, probe bool, testSeverity string) (notify.Notifier, error) {
	out := cmd.OutOrStdout()

	if terminal {
		return notify.NewTerminal(out), nil
	}

	if len(custom) > 0 {
		n, err := notify.Custom(custom)
		if err != nil {
			return nil, fmt.Errorf("--notify-command: %w", err)
		}
		if probe {
			if err := n.Probe(cmd.Context(), testSeverity); err != nil {
				return nil, fmt.Errorf("--notify-command failed its test notification: %w", err)
			}
			fmt.Fprintf(out, "desktop notifications: using %s\n", n.Name())
		}
		return n, nil
	}

	candidates := notify.DefaultCandidates()

	// Without a probe there is nothing to choose on, so the most native
	// candidate is taken untested. Reported as such, because an unprobed
	// notifier is a guess.
	if !probe {
		if len(candidates) == 0 {
			fmt.Fprintf(out, "desktop notifications: nothing detected, using this terminal.\n")
			return notify.NewTerminal(out), nil
		}
		fmt.Fprintf(out, "desktop notifications: using %s (unverified, --probe=false)\n", candidates[0].Name())
		return candidates[0], nil
	}

	n, _ := notify.Select(cmd.Context(), candidates, out, testSeverity)
	return n, nil
}
