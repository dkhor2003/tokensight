package main

import (
	"fmt"
	"sort"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/store"

	"github.com/spf13/cobra"
)

func newReportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Print a usage and cost summary from the stored data",
		Long: "Summarizes stored sessions, token usage and estimated cost per tool and\n" +
			"project. Token counts come from request-level rows, so the totals here\n" +
			"are what an API bill would count, not the number of log records.\n\n" +
			"The dollar figure is NOT A BILL: it is what the usage would have cost\n" +
			"at standard pay-as-you-go API rates. A Claude Pro or Max subscription\n" +
			"is a flat fee with usage limits, not per-token billing, and nothing in\n" +
			"the logs records which applies to you.\n\n" +
			"It is recomputed from the static rate table in internal/pricing on\n" +
			"every run. Modifiers that the logs do not record (fast mode, US-only\n" +
			"inference) are not applied, and a model with no rate is reported\n" +
			"separately rather than being counted as free.\n\n" +
			"When a budget is configured, a period-to-date line is printed below the\n" +
			"table. It reads the same number tokensight_budget_utilization_ratio\n" +
			"exports, so this is how to check the guardrail before letting an alert\n" +
			"page you on it. Unlike the table, that line depends on the current time\n" +
			"and so changes between runs.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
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
				if sum, err = snap.Summarize(cmd.Context()); err != nil {
					return err
				}
				budgets, err = snap.BudgetStatus(cmd.Context(), cfg.Budget, time.Now())
				return err
			}); err != nil {
				return err
			}

			printReport(cmd, sum)
			printBudget(cmd, budgets)
			return nil
		},
	}

	addBudgetFlags(cmd)
	return cmd
}

func printReport(cmd *cobra.Command, sum store.Summary) {
	out := cmd.OutOrStdout()

	if len(sum.Projects) == 0 {
		fmt.Fprintln(out, "No data yet. Run `tokensight scan` first.")
		return
	}

	rows := sum.Projects

	// Biggest consumer first — the question this table answers is "where is
	// it going", and that is almost always the top row. Cost, not tokens, is
	// the sort key now that cost exists: a million cache reads on Haiku and a
	// million output tokens on Opus are three orders of magnitude apart.
	//
	// The tool tiebreak is not cosmetic. Re-running `scan` and diffing the
	// report is this project's idempotency check, so the ordering has to be
	// total — two projects with equal cost must not be able to swap places
	// between runs and look like a change.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CostUSD != rows[j].CostUSD {
			return rows[i].CostUSD > rows[j].CostUSD
		}
		if rows[i].TotalTokens() != rows[j].TotalTokens() {
			return rows[i].TotalTokens() > rows[j].TotalTokens()
		}
		if rows[i].Project != rows[j].Project {
			return rows[i].Project < rows[j].Project
		}
		return rows[i].Tool < rows[j].Tool
	})

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TOOL\tPROJECT\tSESSIONS\tREQUESTS\tTOOL CALLS\tINPUT\tOUTPUT\tCACHE R\tCACHE W\tTOTAL\tEST. VALUE")

	var tot store.ProjectSummary
	for _, r := range rows {
		cacheWrite := r.Tokens.CacheWrite5m + r.Tokens.CacheWrite1h
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Tool, r.Project, r.Sessions, r.Requests, r.ToolCall,
			comma(r.Tokens.Input), comma(r.Tokens.Output),
			comma(r.Tokens.CacheRead), comma(cacheWrite), comma(r.TotalTokens()),
			usd(r.CostUSD, r.UnpricedRequests))

		tot.Sessions += r.Sessions
		tot.Requests += r.Requests
		tot.ToolCall += r.ToolCall
		tot.Tokens.Add(r.Tokens)
		tot.CostUSD += r.CostUSD
		tot.UnpricedRequests += r.UnpricedRequests
	}

	fmt.Fprintf(tw, "\t\t\t\t\t\t\t\t\t\t\n")
	fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
		"ALL", "", tot.Sessions, tot.Requests, tot.ToolCall,
		comma(tot.Tokens.Input), comma(tot.Tokens.Output),
		comma(tot.Tokens.CacheRead),
		comma(tot.Tokens.CacheWrite5m+tot.Tokens.CacheWrite1h),
		comma(tot.TotalTokens()),
		usd(tot.CostUSD, tot.UnpricedRequests))
	tw.Flush()

	printUnpriced(cmd, sum)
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
		fmt.Fprintf(out, "\nEstimated value %s at standard API rates — not a bill. "+
			"A Pro or Max subscription is a flat fee, not per-token billing.\n"+
			"Fast mode and US-only inference bill higher and are not visible in the logs.\n",
			usd(sum.TotalCostUSD(), 0))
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
		"rate in internal/pricing.\n", usd(sum.TotalCostUSD(), 0), comma(total))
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
