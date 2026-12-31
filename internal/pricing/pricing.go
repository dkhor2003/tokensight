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

	// Surcharges, as a multiple of every rate above. Zero means the provider
	// publishes none: a fast request is then unpriced, while a long prompt
	// simply costs the usual rate.
	Fast       float64
	LongPrompt float64
}

// LongPromptTokens is the prompt size (input plus cache reads and writes) above
// which Rate.LongPrompt applies.
const LongPromptTokens = 100_000

// usRegionMultiplier applies to every token category when inference is pinned
// to the US.
const usRegionMultiplier = 1.1

// Request is everything besides token counts that decides what a request costs.
// Tokens may be summed across requests only when their Request is identical.
type Request struct {
	Model        string
	Speed        string // "" (not recorded), "standard" or "fast"
	InferenceGeo string // "us" carries a surcharge; anything else does not
	LongPrompt   bool   // prompt exceeded LongPromptTokens
}

// Cost is the single place a request is priced. It reports false when there is
// no published rate, which callers must count as unpriced rather than free.
func Cost(r Request, t Tokens) (float64, bool) {
	rate, ok := Lookup(r.Model)
	if !ok {
		return 0, false
	}
	usd := rate.Cost(t)
	switch r.Speed {
	case "", "standard":
	case "fast":
		if rate.Fast == 0 {
			return 0, false
		}
		usd *= rate.Fast
	default:
		return 0, false // a new tier: say so rather than guess its price
	}
	if r.LongPrompt && rate.LongPrompt != 0 {
		usd *= rate.LongPrompt
	}
	if r.InferenceGeo == "us" {
		usd *= usRegionMultiplier
	}
	return usd, true
}

// Tokens is a bundle of token counts to be priced. Its fields mirror the
// columns of `request_usage`.
//
// It is valid at any grain that shares one Request — cost is linear in every
// term, so summing tokens and then multiplying gives the same number as
// multiplying each row and then summing. That is what makes computing cost at
// read time cheap: the GROUP BY only has to include the Request fields.
//
// A struct rather than five positional int64 arguments, because two of those
// five are cache writes that differ only by TTL and transposing them would
// produce a plausible, silently wrong number.
type Tokens struct {
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheRead    int64 `json:"cache_read"`
	CacheWrite5m int64 `json:"cache_write_5m"`
	CacheWrite1h int64 `json:"cache_write_1h"`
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
