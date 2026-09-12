package pricing

// Static rate table, USD per million tokens.
//
// Verified 2026-09-11 against the first-party Claude API pricing page
// (platform.claude.com/docs/en/about-claude/pricing). THIS GOES STALE. It is
// the first thing to check when a cost number in a bug report looks wrong —
// the token counts beside it come from the log and are not in question, but
// every dollar figure this tool prints passes through here.
//
// Keys are the dateless model ID. Snapshot IDs resolve here through
// stripSnapshotDate, so claude-sonnet-4-5-20250929 needs no entry of its own.
// Models whose IDs predate the dateless convention carry both spellings where
// the alias is not simply the ID minus its date: claude-opus-4-20250514
// strips to "claude-opus-4", while its published alias is "claude-opus-4-0".
//
// Deliberately absent: models the pricing page no longer lists (Sonnet 3.7,
// Sonnet 3.5, Opus 3, Haiku 3). A year-old log tree can still contain them,
// and they will come back unpriced. That is the intended outcome — inventing
// a rate from memory for a model whose published price is gone is exactly the
// failure this table's provenance comment exists to prevent.
//
// Every cost computed from this table is a STANDARD-RATE estimate. Three
// published modifiers change the real bill and appear nowhere in a JSONL
// usage object, so none of them can be applied here:
//
//   - Fast mode bills Opus 5 and Opus 4.8 at $10/$50 rather than $5/$25.
//   - inference_geo "us" applies a 1.1x multiplier to every token category.
//   - The Batch API halves input and output (not reachable from these tools,
//     but it is the third modifier and worth naming).
//
// This is what the "estimated_" in tokensight_estimated_cost_usd_total is
// carrying, and why the report says "estimated" rather than "spend".
var table = map[string]Rate{
	// Fable / Mythos 5.1 — cache reads bill at 0.025x base input, not the
	// 0.1x every other model uses. See the Rate doc comment.
	"claude-fable-5-1":  {Input: 10, Output: 50, CacheRead: 0.25, CacheWrite5m: 12.50, CacheWrite1h: 20},
	"claude-mythos-5-1": {Input: 10, Output: 50, CacheRead: 0.25, CacheWrite5m: 12.50, CacheWrite1h: 20},

	// Fable / Mythos 5 — same tier and base price as 5.1, but the standard
	// 0.1x cache read. Four times 5.1's read rate on an identical base.
	"claude-fable-5":  {Input: 10, Output: 50, CacheRead: 1.00, CacheWrite5m: 12.50, CacheWrite1h: 20},
	"claude-mythos-5": {Input: 10, Output: 50, CacheRead: 1.00, CacheWrite5m: 12.50, CacheWrite1h: 20},

	// Opus 4.5 through 5.
	"claude-opus-5":   {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite5m: 6.25, CacheWrite1h: 10},
	"claude-opus-4-8": {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite5m: 6.25, CacheWrite1h: 10},
	"claude-opus-4-7": {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite5m: 6.25, CacheWrite1h: 10},
	"claude-opus-4-6": {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite5m: 6.25, CacheWrite1h: 10},
	"claude-opus-4-5": {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite5m: 6.25, CacheWrite1h: 10},

	// Opus 4.1 and 4.0 — the pre-4.5 Opus tier, three times the current
	// price. A log tree spanning the cutover will show the same "opus"
	// project costing very differently before and after; that is real.
	"claude-opus-4-1": {Input: 15, Output: 75, CacheRead: 1.50, CacheWrite5m: 18.75, CacheWrite1h: 30},
	"claude-opus-4-0": {Input: 15, Output: 75, CacheRead: 1.50, CacheWrite5m: 18.75, CacheWrite1h: 30},
	"claude-opus-4":   {Input: 15, Output: 75, CacheRead: 1.50, CacheWrite5m: 18.75, CacheWrite1h: 30},

	// Sonnet 5 undercuts every earlier Sonnet.
	"claude-sonnet-5": {Input: 2, Output: 10, CacheRead: 0.20, CacheWrite5m: 2.50, CacheWrite1h: 4},

	"claude-sonnet-4-6": {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite5m: 3.75, CacheWrite1h: 6},
	"claude-sonnet-4-5": {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite5m: 3.75, CacheWrite1h: 6},
	"claude-sonnet-4-0": {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite5m: 3.75, CacheWrite1h: 6},
	"claude-sonnet-4":   {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite5m: 3.75, CacheWrite1h: 6},

	"claude-haiku-4-5": {Input: 1, Output: 5, CacheRead: 0.10, CacheWrite5m: 1.25, CacheWrite1h: 2},
	"claude-3-5-haiku": {Input: 0.80, Output: 4, CacheRead: 0.08, CacheWrite5m: 1.00, CacheWrite1h: 1.60},
}
