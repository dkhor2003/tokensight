package main

import (
	"errors"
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
		budgetDaily  float64
		budgetWeekly float64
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
			"Set a budget to export tokensight_budget_utilization_ratio, which is\n" +
			"what the Grafana gauge and the Alertmanager rules read. Periods are\n" +
			"calendar periods in local time: the daily ratio resets at midnight and\n" +
			"the weekly one on Monday. Without a budget the gauge is not exported\n" +
			"at all, rather than reported as zero.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, st, err := openStore()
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

			// Flags override the env vars config.Load read. Changed() rather
			// than a nonzero test so that --budget-daily=0 can switch off a
			// budget inherited from the environment.
			budget := cfg.Budget
			if cmd.Flags().Changed("budget-daily") {
				budget.DailyUSD = budgetDaily
			}
			if cmd.Flags().Changed("budget-weekly") {
				budget.WeeklyUSD = budgetWeekly
			}
			if budget.DailyUSD < 0 || budget.WeeklyUSD < 0 {
				return errors.New("budget cannot be negative")
			}

			return watch.Run(ctx, cfg, st, watch.Options{
				Listen:   listen,
				Interval: interval,
				Full:     full,
				Out:      cmd.OutOrStdout(),
				Metrics: metrics.Options{
					ActiveWindow: activeWindow,
					Budget: metrics.Budget{
						DailyUSD:  budget.DailyUSD,
						WeeklyUSD: budget.WeeklyUSD,
					},
				},
			})
		},
	}

	cmd.Flags().StringVar(&listen, "listen", watch.DefaultListen,
		"address for the metrics server (docker/prometheus.yml scrapes port 9477)")
	cmd.Flags().DurationVar(&interval, "interval", 15*time.Second,
		"how often to re-scan the log directories")
	cmd.Flags().DurationVar(&activeWindow, "active-window", 15*time.Minute,
		"how recently a session must have logged a record to count as active")
	cmd.Flags().Float64Var(&budgetDaily, "budget-daily", 0,
		"daily spend budget in USD (default $TOKENSIGHT_BUDGET_DAILY_USD; 0 exports no budget gauge)")
	cmd.Flags().Float64Var(&budgetWeekly, "budget-weekly", 0,
		"weekly spend budget in USD (default $TOKENSIGHT_BUDGET_WEEKLY_USD; 0 exports no budget gauge)")
	cmd.Flags().BoolVar(&full, "full", false,
		"re-parse every log file on every pass instead of only changed ones")

	return cmd
}
