// Package pricing turns token counts into an estimated USD cost.
//
// Nothing here touches SQLite. Tokens are ground truth read out of a log;
// cost is an estimate layered on top of them, and the two are kept apart on
// purpose — a wrong rate must never be able to corrupt a stored token count.
//
// Cost is therefore never persisted. It is recomputed from `request_usage`
// every time a report is printed or a metric is scraped, so correcting a
// stale rate here fixes every historical number on the next run with no
// backfill. The alternative — a cost column written at insert time — would
// be frozen by `INSERT ... ON CONFLICT DO NOTHING`: a re-scan after a price
// fix would update exactly zero rows and report no error, which is the
// quietest way this tool could lie to someone.
package pricing

// Rate is the price of one million tokens of each kind, in USD.
//
// Every field is stored explicitly rather than derived from Input by the
// documented multipliers (cache write 1.25x/2x, cache read 0.1x). The
// multipliers are not universal — Fable 5.1 and Mythos 5.1 bill cache reads
// at 0.025x of base input, a quarter of the usual rate — so a hardcoded 0.1x
// would misprice those models by 4x on the token type that dominates an
// agent's input volume.
type Rate struct {
	Input        float64
	Output       float64
	CacheRead    float64
	CacheWrite5m float64
	CacheWrite1h float64
}

// Tokens is a bundle of token counts to be priced. Its fields mirror the
// columns of `request_usage`.
//
// It is valid at any grain — one request, or a whole project's worth of rows
// — because cost is linear in every term: summing tokens and then multiplying
// gives exactly the same number as multiplying each row and then summing.
// That is what makes computing cost at read time cheap; the GROUP BY that
// already exists only has to include `model`.
//
// A struct rather than five positional int64 arguments, because two of those
// five are cache writes that differ only by TTL and transposing them would
// produce a plausible, silently wrong number.
type Tokens struct {
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite5m int64
	CacheWrite1h int64
}

// Add folds another bundle into t, for accumulating across rows.
func (t *Tokens) Add(o Tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheRead += o.CacheRead
	t.CacheWrite5m += o.CacheWrite5m
	t.CacheWrite1h += o.CacheWrite1h
}

// perMillion is the divisor for every published rate.
const perMillion = 1_000_000.0

// Cost returns the estimated USD cost of these tokens at rate r.
//
// float64, not a decimal type: rates like 6.25 and 0.20 are not exact in
// binary, but the result is an estimate displayed to the cent, and float64's
// 53-bit mantissa leaves ~15 significant digits of headroom over the largest
// token counts a local log tree can hold. A decimal type would buy exactness
// this number does not have anyway — the true bill depends on modifiers the
// log never records.
func (r Rate) Cost(t Tokens) float64 {
	return (float64(t.Input)*r.Input +
		float64(t.Output)*r.Output +
		float64(t.CacheRead)*r.CacheRead +
		float64(t.CacheWrite5m)*r.CacheWrite5m +
		float64(t.CacheWrite1h)*r.CacheWrite1h) / perMillion
}

// Lookup returns the rate for a model ID.
//
// Matching is deliberately narrow: an exact hit, then one attempt with a
// trailing -YYYYMMDD snapshot suffix removed, then nothing. There is no
// family or substring fallback — a model ID this table has never seen must
// come back unpriced rather than be billed at some sibling's rate. When the
// next model ships, an undercount that announces itself through
// tokensight_unpriced_turns_total is recoverable; a plausible wrong total
// that nobody questions is not.
//
// The second return reports whether the model is priced. A false means the
// caller must count the requests as unpriced, not treat the zero Rate as
// free — those are very different claims about a dashboard showing $0.
func Lookup(modelID string) (Rate, bool) {
	if modelID == "" {
		// Non-assistant records and locally generated messages carry no model.
		return Rate{}, false
	}
	if r, ok := table[modelID]; ok {
		return r, true
	}
	if base, ok := stripSnapshotDate(modelID); ok {
		if r, ok := table[base]; ok {
			return r, true
		}
	}
	return Rate{}, false
}

// stripSnapshotDate removes a trailing "-YYYYMMDD" snapshot suffix, so that
// claude-sonnet-4-5-20250929 resolves against the claude-sonnet-4-5 entry.
//
// Dated and dateless IDs both appear in real Claude Code logs — the 4.6
// generation onward writes dateless IDs, everything before it writes a date
// — and keeping one entry per model rather than one per snapshot is what
// stops the table from going stale every time a provider re-pins a snapshot.
func stripSnapshotDate(modelID string) (string, bool) {
	const suffix = len("-20250929")
	if len(modelID) <= suffix {
		return "", false
	}
	cut := len(modelID) - suffix
	if modelID[cut] != '-' {
		return "", false
	}
	for i := cut + 1; i < len(modelID); i++ {
		if modelID[i] < '0' || modelID[i] > '9' {
			return "", false
		}
	}
	return modelID[:cut], true
}

// Models returns every model ID this table prices. Order is unspecified.
//
// Exported so a test can walk the table and so a future `tokensight pricing`
// subcommand can print what it knows about — the table's staleness is the
// documented first suspect when a cost number looks wrong, which is hard to
// check if the contents are unreachable from outside the package.
func Models() []string {
	out := make([]string, 0, len(table))
	for id := range table {
		out = append(out, id)
	}
	return out
}
