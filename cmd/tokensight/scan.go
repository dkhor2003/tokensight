package main

import (
	"fmt"
	"sort"
	"text/tabwriter"

	"github.com/dkhor2003/tokensight/internal/scan"

	"github.com/spf13/cobra"
)

func newScanCmd() *cobra.Command {
	var full bool

	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Parse log sources into SQLite (idempotent; safe to re-run)",
		Long: "Walks each tool's log directory and stores sessions, requests and tool\n" +
			"calls in SQLite. Re-running over the same logs inserts nothing new —\n" +
			"records dedupe on their UUID and usage dedupes on its request ID.\n\n" +
			"Files whose size and modification time have not changed since the last\n" +
			"scan are skipped without being re-read. An upgrade that changes a parser\n" +
			"re-reads them automatically; --full forces it by hand.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, st, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer closeStore(cmd, st)

			rep, runErr := scan.Run(cmd.Context(), cfg, st, scan.Options{Full: full})
			printScanReport(cmd, rep)
			return runErr
		},
	}

	cmd.Flags().BoolVar(&full, "full", false,
		"re-parse every log file, including ones unchanged since the last scan")

	return cmd
}

func printScanReport(cmd *cobra.Command, rep scan.Report) {
	out := cmd.OutOrStdout()
	errOut := cmd.ErrOrStderr()

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TOOL\tFILES\tUNCHANGED\tNEW TURNS\tNEW REQUESTS\tNEW TOOL CALLS\tSKIPPED")

	for _, t := range rep.Tools {
		if t.DirMissing {
			// Expected when a tool isn't installed. Worth saying out loud so
			// "no data" is never mistaken for "no spend".
			fmt.Fprintf(tw, "%s\t-\t-\t-\t-\t-\t(log dir not found: %s)\n", t.Tool, t.LogDir)
			continue
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\n",
			t.Tool, t.FilesScanned, t.FilesUnchanged,
			t.Inserted.TurnsInserted, t.Inserted.UsageInserted,
			t.Inserted.ToolCallsInserted, t.Parsed.SkippedTotal())
	}
	tw.Flush()

	for _, t := range rep.Tools {
		if n := t.Parsed.SkippedTotal(); n > 0 {
			reasons := make([]string, 0, len(t.Parsed.Skipped))
			for r := range t.Parsed.Skipped {
				reasons = append(reasons, r)
			}
			sort.Strings(reasons)
			fmt.Fprintf(errOut, "\n%s: skipped %d line(s):", t.Tool, n)
			for _, r := range reasons {
				fmt.Fprintf(errOut, " %s=%d", r, t.Parsed.Skipped[r])
			}
			fmt.Fprintln(errOut)
		}
		if t.PartialTails > 0 {
			// Not an error: a live session's log ends mid-record by definition.
			// Said out loud anyway, because the alternative is a user wondering
			// why the last few turns of a session they are still in are absent.
			fmt.Fprintf(errOut, "%s: %d file(s) end mid-record (session still writing); "+
				"the trailing line is left for the next scan\n", t.Tool, t.PartialTails)
		}
		for _, err := range t.Errs {
			fmt.Fprintf(errOut, "%s: %v\n", t.Tool, err)
		}
	}

	fmt.Fprintf(out, "\nscanned in %s\n", rep.Duration.Round(1e6))
}
