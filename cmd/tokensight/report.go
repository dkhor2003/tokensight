package main

import (
	"fmt"
	"sort"
	"strconv"
	"text/tabwriter"

	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/spf13/cobra"
)

func newReportCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "report",
		Short: "Print a usage summary from the stored data",
		Long: "Summarizes stored sessions and token usage per tool and project.\n" +
			"Token counts come from request-level rows, so the totals here are\n" +
			"what an API bill would count, not the number of log records.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, st, err := openStore()
			if err != nil {
				return err
			}
			defer closeStore(cmd, st)

			rows, err := st.Summarize(cmd.Context())
			if err != nil {
				return err
			}
			printReport(cmd, rows)
			return nil
		},
	}
}

func printReport(cmd *cobra.Command, rows []store.ProjectSummary) {
	out := cmd.OutOrStdout()

	if len(rows) == 0 {
		fmt.Fprintln(out, "No data yet. Run `tokensight scan` first.")
		return
	}

	// Biggest consumer first — the question this table answers is "where is
	// it going", and that is almost always the top row.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TotalTokens() != rows[j].TotalTokens() {
			return rows[i].TotalTokens() > rows[j].TotalTokens()
		}
		return rows[i].Project < rows[j].Project
	})

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TOOL\tPROJECT\tSESSIONS\tREQUESTS\tTOOL CALLS\tINPUT\tOUTPUT\tCACHE R\tCACHE W\tTOTAL")

	var tot store.ProjectSummary
	for _, r := range rows {
		cacheWrite := r.CacheWrite5mTokens + r.CacheWrite1hTokens
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\n",
			r.Tool, r.Project, r.Sessions, r.Requests, r.ToolCall,
			comma(r.InputTokens), comma(r.OutputTokens),
			comma(r.CacheReadTokens), comma(cacheWrite), comma(r.TotalTokens()))

		tot.Sessions += r.Sessions
		tot.Requests += r.Requests
		tot.ToolCall += r.ToolCall
		tot.InputTokens += r.InputTokens
		tot.OutputTokens += r.OutputTokens
		tot.CacheReadTokens += r.CacheReadTokens
		tot.CacheWrite5mTokens += r.CacheWrite5mTokens
		tot.CacheWrite1hTokens += r.CacheWrite1hTokens
	}

	fmt.Fprintf(tw, "\t\t\t\t\t\t\t\t\t\n")
	fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\n",
		"ALL", "", tot.Sessions, tot.Requests, tot.ToolCall,
		comma(tot.InputTokens), comma(tot.OutputTokens),
		comma(tot.CacheReadTokens),
		comma(tot.CacheWrite5mTokens+tot.CacheWrite1hTokens),
		comma(tot.TotalTokens()))
	tw.Flush()

	fmt.Fprintln(out, "\nCost estimates arrive with the pricing table (M2); these are raw token counts.")
}

// comma formats n with thousands separators — six-figure token counts are
// unreadable otherwise, and this table exists to be eyeballed.
func comma(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := ""
	if n < 0 {
		neg, s = "-", s[1:]
	}
	if len(s) <= 3 {
		return neg + s
	}

	var b []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b = append(b, ',')
		}
		b = append(b, c)
	}
	return neg + string(b)
}
