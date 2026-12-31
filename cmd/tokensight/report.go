package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/spf13/cobra"
)

func newReportCmd() *cobra.Command {
	var (
		by     string
		since  string
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "report",
		Short: "Print a usage and cost summary from the stored data",
		Long: "Summarizes stored sessions, token usage and estimated cost. Token counts\n" +
			"come from request-level rows, so the totals here are what an API bill\n" +
			"would count, not the number of log records.\n\n" +
			"The dollar figure is NOT A BILL: it is what the usage would have cost\n" +
			"at pay-as-you-go API rates. A Claude Pro or Max subscription is a flat\n" +
			"fee with usage limits, not per-token billing, and nothing in the logs\n" +
			"records which applies to you.\n\n" +
			"It is recomputed from the static rate table in internal/pricing on\n" +
			"every run. A request with no published rate is reported separately\n" +
			"rather than being counted as free.\n\n" +
			"When a budget is configured, a period-to-date line is printed below the\n" +
			"table. It reads the same number tokensight_budget_utilization_ratio\n" +
			"exports, so this is how to check the guardrail before letting an alert\n" +
			"page you on it. It always covers the current day and week, whatever\n" +
			"--since says, and --json leaves it out.",
		Example: "  tokensight report --since 7d --by day\n" +
			"  tokensight report --by model --json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts := store.SummaryOptions{By: by}
			if since != "" {
				d, err := parseSince(since)
				if err != nil {
					return err
				}
				opts.Since = time.Now().Add(-d)
			}

			cfg, st, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer closeStore(cmd, st)

			// One snapshot for both reads. The budget line is a subset of the
			// same rows the table sums, so reading them from two transactions
			// would let a concurrent `watch` commit land in between and print
			// a period-to-date figure that exceeds its own project totals.
			var (
				sum     store.Summary
				budgets []budget.Status
			)
			if err := st.View(cmd.Context(), func(snap *store.Snapshot) error {
				var err error
				if sum, err = snap.Summarize(cmd.Context(), opts); err != nil {
					return err
				}
				budgets, err = snap.BudgetStatus(cmd.Context(), cfg.Budget, time.Now())
				return err
			}); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(sum)
			}
			printReport(cmd, sum, opts)
			printBudget(cmd, budgets)
			return nil
		},
	}

	cmd.Flags().StringVar(&by, "by", store.ByProject, "group by project, model, day or session")
	cmd.Flags().StringVar(&since, "since", "", "only count the last period, e.g. 7d or 12h (default all history)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON instead of a table")
	addBudgetFlags(cmd)
	return cmd
}

// parseSince reads a Go duration, plus "7d" because time.ParseDuration stops at
// hours.
func parseSince(s string) (time.Duration, error) {
	var d time.Duration
	var err error
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(n) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(s)
	}
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--since %q: want a period such as 7d or 12h", s)
	}
	return d, nil
}

func printReport(cmd *cobra.Command, sum store.Summary, opts store.SummaryOptions) {
	out := cmd.OutOrStdout()

	if len(sum.Rows) == 0 {
		if !opts.Since.IsZero() {
			fmt.Fprintf(out, "No usage since %s.\n", opts.Since.Format("2006-01-02 15:04"))
			return
		}
		fmt.Fprintln(out, "No data yet. Run `tokensight scan` first.")
		return
	}

	rows := sum.Rows

	// Biggest consumer first, because the question is "where is it going" —
	// except by day, which only reads as a timeline.
	//
	// The ordering has to be total: re-running `scan` and diffing the report is
	// this project's idempotency check, so two equal rows must not swap places.
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if opts.By != store.ByDay {
			if a.CostUSD != b.CostUSD {
				return a.CostUSD > b.CostUSD
			}
			if a.TotalTokens() != b.TotalTokens() {
				return a.TotalTokens() > b.TotalTokens()
			}
		}
		if a.Key != b.Key {
			return a.Key < b.Key
		}
		return a.Tool < b.Tool
	})

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "TOOL\t%s\tSESSIONS\tREQUESTS\tTOOL CALLS\tINPUT\tOUTPUT\tCACHE R\tCACHE W\tTOTAL\tEST. VALUE\n",
		strings.ToUpper(opts.By))
	for _, r := range rows {
		if r.Key == "" {
			r.Key = "unknown"
		}
		printRow(tw, r)
	}
	fmt.Fprintf(tw, "\t\t\t\t\t\t\t\t\t\t\n")
	sum.Total.Tool = "ALL"
	printRow(tw, sum.Total)
	tw.Flush()

	printUnpriced(cmd, sum)
}

func printRow(w io.Writer, r store.SummaryRow) {
	fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
		r.Tool, r.Key, r.Sessions, r.Requests, r.ToolCalls,
		comma(r.Tokens.Input), comma(r.Tokens.Output), comma(r.Tokens.CacheRead),
		comma(r.Tokens.CacheWrite5m+r.Tokens.CacheWrite1h), comma(r.TotalTokens()),
		usd(r.CostUSD, r.UnpricedRequests))
}

// printUnpriced names the models whose cost is missing from the table above.
//
// This goes to stdout with the report rather than to stderr as a warning: it
// is not an error, it is a caveat on numbers the reader is looking at right
// now, and it is the difference between "this project is cheap" and "some of
// this project's spend is invisible".
func printUnpriced(cmd *cobra.Command, sum store.Summary) {
	out := cmd.OutOrStdout()

	if len(sum.Unpriced) == 0 {
		fmt.Fprintf(out, "\nEstimated value %s at pay-as-you-go API rates — not a bill. "+
			"A Pro or Max subscription is a flat fee, not per-token billing.\n",
			usd(sum.Total.CostUSD, 0))
		return
	}

	// Largest gap first: the model accounting for the most requests is the
	// one worth adding a rate for.
	missing := append([]store.UnpricedModel(nil), sum.Unpriced...)
	sort.Slice(missing, func(i, j int) bool {
		if missing[i].Requests != missing[j].Requests {
			return missing[i].Requests > missing[j].Requests
		}
		return missing[i].Model < missing[j].Model
	})

	var total int64
	for _, m := range missing {
		total += m.Requests
	}

	fmt.Fprintf(out, "\nEstimated value %s UNDERCOUNTS: %s request(s) use a model with no "+
		"rate in internal/pricing.\n", usd(sum.Total.CostUSD, 0), comma(total))
	for _, m := range missing {
		name := m.Model
		if name == "" {
			name = "(no model ID in the log)"
		}
		fmt.Fprintf(out, "  %s  %s  %s request(s)\n", m.Tool, name, comma(m.Requests))
	}
	fmt.Fprintln(out, "Add these to internal/pricing to price them; their tokens are counted above either way.")
}

// printBudget prints period-to-date spend against each configured budget.
//
// Prints nothing at all when no budget is set, rather than a zero row: this
// section is a guardrail report, and a table of zeros reads as "you have a
// budget and you are well under it".
//
// The percentage here and tokensight_budget_utilization_ratio are the same
// quantity computed by the same code over the same period boundaries, which is
// the point — a CLI that disagreed with the gauge would leave no way to tell
// which one to trust.
func printBudget(cmd *cobra.Command, budgets []budget.Status) {
	if len(budgets) == 0 {
		return
	}
	out := cmd.OutOrStdout()

	fmt.Fprintln(out, "\nBudget — calendar periods in local time, recomputed at this moment:")

	var anyUnpriced bool
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, b := range budgets {
		if b.UnpricedRequests > 0 {
			anyUnpriced = true
		}
		// >= 1.0, not > 1.0: spending exactly the budget has used all of it,
		// and this has to agree with the alert rule's >= threshold.
		marker := ""
		if b.Ratio() >= 1 {
			marker = "  OVER BUDGET"
		}
		fmt.Fprintf(tw, "  %s\tsince %s\t%s of %s\t%.0f%%%s\n",
			b.Period, b.Start.Format("2006-01-02 15:04 MST"),
			usd(b.SpentUSD, b.UnpricedRequests), usd(b.LimitUSD, 0),
			b.Ratio()*100, marker)
	}
	tw.Flush()

	if anyUnpriced {
		fmt.Fprintln(out, "  + some requests in the period use a model with no rate: the percentage is low.")
	}
}

// usd formats an estimated cost. A row with unpriced requests gets a marker,
// because a small number there means something different from a small number
// on a row where every model was priced.
func usd(v float64, unpriced int64) string {
	s := "$" + strconv.FormatFloat(v, 'f', 2, 64)
	if unpriced > 0 {
		s += "+"
	}
	return s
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
