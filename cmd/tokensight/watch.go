package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dkhor2003/tokensight/internal/metrics"
	"github.com/dkhor2003/tokensight/internal/watch"

	"github.com/spf13/cobra"
)

func newWatchCmd() *cobra.Command {
	var (
		listen       string
		interval     time.Duration
		activeWindow time.Duration
		full         bool
	)

	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Tail the log dirs and serve Prometheus metrics",
		Long: "Re-scans each tool's log directory on an interval and serves /metrics.\n\n" +
			"Only files whose size or modification time changed since the last pass\n" +
			"are re-read, so the work per tick is proportional to new log data rather\n" +
			"than to total history. Files still being appended to are handled: a\n" +
			"trailing partial line is left for the next pass, and records dedupe on\n" +
			"their UUID so re-reading a growing file never double-counts.\n\n" +
			"Metrics are computed from SQLite on every scrape, never cached in\n" +
			"memory, so restarting this process does not reset a counter.\n\n" +
			"With a budget set, tokensight_budget_utilization_ratio is exported for\n" +
			"each configured period and the alert rules in docker/alerts.yml fire on\n" +
			"it. Periods are calendar periods in this host's local timezone, so the\n" +
			"daily ratio resets at midnight and a fired alert resolves with it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, st, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer closeStore(cmd, st)

			// SIGINT/SIGTERM cancel the context, which ends the scan loop
			// between files. The in-flight file's transaction either committed
			// or rolled back whole, so there is no partially stored file to
			// clean up on the next start.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			return watch.Run(ctx, cfg, st, watch.Options{
				Listen:   listen,
				Interval: interval,
				Full:     full,
				Out:      cmd.OutOrStdout(),
				Metrics: metrics.Options{
					ActiveWindow: activeWindow,
					Budget:       cfg.Budget,
				},
			})
		},
	}

	cmd.Flags().StringVar(&listen, "listen", watch.DefaultListen,
		"address for the metrics server; on Linux with plain Docker Engine use\n172.17.0.1:9477 so the Prometheus container can reach it")
	cmd.Flags().DurationVar(&interval, "interval", 15*time.Second,
		"how often to re-scan the log directories")
	cmd.Flags().DurationVar(&activeWindow, "active-window", 15*time.Minute,
		"how recently a session must have logged a record to count as active")
	addBudgetFlags(cmd)
	cmd.Flags().BoolVar(&full, "full", false,
		"re-parse every log file on every pass instead of only changed ones")

	return cmd
}
