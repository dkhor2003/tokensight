package main

import (
	"fmt"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/spf13/cobra"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

// dbPathFlag, when set, overrides both the default and the env var.
var dbPathFlag string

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

	root.AddCommand(newScanCmd(), newReportCmd(), newWatchCmd())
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

// openStore resolves config and opens the database, applying the --db flag.
func openStore() (*config.Config, *store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, err
	}
	if dbPathFlag != "" {
		cfg.DBPath = dbPathFlag
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}
	return cfg, st, nil
}
