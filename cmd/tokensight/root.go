package main

import (
	"fmt"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/spf13/cobra"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

// dbPathFlag, when set, overrides both the default and the env var.
var dbPathFlag string

// Budget flags, shared by `report` and `watch` via addBudgetFlags.
//
// Deliberately NOT on `scan`: cost is never stored, so a budget could not
// change anything a scan does. Accepting the flag there would imply it did.
var (
	dailyBudgetFlag  float64
	weeklyBudgetFlag float64
)

// addBudgetFlags registers the budget flags on a command.
//
// The same two flags on both commands rather than one persistent pair, because
// `report` and `watch` have to be able to report the same number: the line
// `report` prints is how a user checks the guardrail before letting
// Alertmanager page them on it.
func addBudgetFlags(cmd *cobra.Command) {
	cmd.Flags().Float64Var(&dailyBudgetFlag, "daily-budget", 0,
		"daily spending budget in USD (default $TOKENSIGHT_DAILY_BUDGET_USD; 0 disables)")
	cmd.Flags().Float64Var(&weeklyBudgetFlag, "weekly-budget", 0,
		"weekly spending budget in USD (default $TOKENSIGHT_WEEKLY_BUDGET_USD; 0 disables)")
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "tokensight",
		Short:         "Local-first cost and token visibility for AI coding tools",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVar(&dbPathFlag, "db", "",
		"path to the SQLite database (default $TOKENSIGHT_DB or ~/.local/share/tokensight/tokensight.db)")

	root.AddCommand(newScanCmd(), newReportCmd(), newWatchCmd(), newNotifyCmd())
	return root
}

// closeStore closes the database at the end of a command.
//
// A Close error is reported but never fails the command: by the time we get
// here every scan transaction has already committed, so the data is durable
// and a late Close failure (a WAL checkpoint that could not complete, say)
// would only mask the command's real outcome. It is still worth printing —
// silently swallowing it is how a corrupt database goes unnoticed.
func closeStore(cmd *cobra.Command, st *store.Store) {
	if err := st.Close(); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: closing database: %v\n", err)
	}
}

// openStore resolves config and opens the database, applying command flags.
//
// Flags win over the environment, and a flag left unset does not overwrite an
// env-configured budget with zero — Changed is checked rather than the value,
// so `--daily-budget 0` is an explicit "no budget today" while omitting it
// leaves TOKENSIGHT_DAILY_BUDGET_USD in force. Changed reports false for a flag
// the command never registered, which is what makes this safe to call from
// `scan`, where the budget flags do not exist.
func openStore(cmd *cobra.Command) (*config.Config, *store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, err
	}
	if dbPathFlag != "" {
		cfg.DBPath = dbPathFlag
	}
	if f := cmd.Flags(); f != nil {
		if f.Changed("daily-budget") {
			cfg.Budget.DailyUSD = dailyBudgetFlag
		}
		if f.Changed("weekly-budget") {
			cfg.Budget.WeeklyUSD = weeklyBudgetFlag
		}
	}
	// Named individually so the message points at the flag to fix. The env
	// vars are validated in config.Load, which has the same reason to refuse:
	// a budget that will not work must not look like a budget that is off.
	if err := budget.CheckUSD(cfg.Budget.DailyUSD); err != nil {
		return nil, nil, fmt.Errorf("--daily-budget: %w", err)
	}
	if err := budget.CheckUSD(cfg.Budget.WeeklyUSD); err != nil {
		return nil, nil, fmt.Errorf("--weekly-budget: %w", err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}
	return cfg, st, nil
}
