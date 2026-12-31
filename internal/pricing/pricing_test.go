package pricing

import (
	"math"
	"testing"
)

// cents is the tolerance for every cost assertion. Rates like 6.25 and 0.20
// are not exact in binary; comparing estimated dollars for bit equality would
// be testing float64, not this package.
const cents = 1e-9

func TestLookup(t *testing.T) {
	tests := []struct {
		name    string
		modelID string

		wantFound bool
		wantInput float64
	}{
		{
			name:      "exact dateless ID",
			modelID:   "claude-opus-5",
			wantFound: true,
			wantInput: 5,
		},
		{
			name:      "snapshot suffix is stripped",
			modelID:   "claude-sonnet-4-5-20250929",
			wantFound: true,
			wantInput: 3,
		},
		{
			name:      "snapshot suffix on a model whose alias differs",
			modelID:   "claude-opus-4-20250514",
			wantFound: true,
			wantInput: 15,
		},
		{
			name:      "canonical full ID of a dateless-alias model",
			modelID:   "claude-haiku-4-5-20251001",
			wantFound: true,
			wantInput: 1,
		},
		{
			name:      "leading-version ID strips its date too",
			modelID:   "claude-3-5-haiku-20241022",
			wantFound: true,
			wantInput: 0.80,
		},
		{
			// The whole point of the narrow match: a model released after
			// this table was written must not inherit a sibling's price.
			name:      "unknown future model is not guessed from its family",
			modelID:   "claude-opus-6",
			wantFound: false,
		},
		{
			name:      "unknown model with a date suffix stays unknown",
			modelID:   "claude-opus-6-20270101",
			wantFound: false,
		},
		{
			// Claude Code writes this for messages it generated itself. The
			// parser blanks it, but a rate for it would be meaningless.
			name:      "synthetic marker is unpriced",
			modelID:   "<synthetic>",
			wantFound: false,
		},
		{
			name:      "empty model ID is unpriced, not free",
			modelID:   "",
			wantFound: false,
		},
		{
			name:      "a non-date suffix is not mistaken for a snapshot",
			modelID:   "claude-opus-5-turbolong",
			wantFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rate, ok := Lookup(tt.modelID)
			if ok != tt.wantFound {
				t.Fatalf("Lookup(%q) found = %v, want %v", tt.modelID, ok, tt.wantFound)
			}
			if !tt.wantFound {
				if rate != (Rate{}) {
					t.Errorf("unpriced model returned a nonzero rate %+v", rate)
				}
				return
			}
			if rate.Input != tt.wantInput {
				t.Errorf("Lookup(%q).Input = %v, want %v", tt.modelID, rate.Input, tt.wantInput)
			}
		})
	}
}

func TestRateCost(t *testing.T) {
	tests := []struct {
		name    string
		modelID string
		tokens  Tokens
		want    float64
	}{
		{
			name:    "one million of each kind at Opus 5 rates",
			modelID: "claude-opus-5",
			tokens: Tokens{
				Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000,
				CacheWrite5m: 1_000_000, CacheWrite1h: 1_000_000,
			},
			want: 5 + 25 + 0.50 + 6.25 + 10,
		},
		{
			// The reason cache writes are two columns rather than one: the
			// same token count costs 1.6x more at the 1h TTL.
			name:    "cache write TTLs are priced apart",
			modelID: "claude-opus-5",
			tokens:  Tokens{CacheWrite1h: 1_000_000},
			want:    10,
		},
		{
			name:    "same tokens at the 5m TTL",
			modelID: "claude-opus-5",
			tokens:  Tokens{CacheWrite5m: 1_000_000},
			want:    6.25,
		},
		{
			// Fable 5.1 reads at 0.025x base, not 0.1x. A blanket multiplier
			// would return $1.00 here and overcharge by 4x.
			name:    "Fable 5.1 cache read is a quarter of the usual rate",
			modelID: "claude-fable-5-1",
			tokens:  Tokens{CacheRead: 1_000_000},
			want:    0.25,
		},
		{
			name:    "Fable 5 reads at the standard multiplier",
			modelID: "claude-fable-5",
			tokens:  Tokens{CacheRead: 1_000_000},
			want:    1.00,
		},
		{
			name:    "zero tokens cost nothing",
			modelID: "claude-opus-5",
			tokens:  Tokens{},
			want:    0,
		},
		{
			name:    "a realistic cache-heavy request",
			modelID: "claude-opus-5",
			tokens: Tokens{
				Input: 2, Output: 297, CacheRead: 14_188, CacheWrite1h: 7_222,
			},
			// 2*5 + 297*25 + 14188*0.50 + 7222*10, all over 1e6.
			want: (2*5 + 297*25 + 14_188*0.50 + 7_222*10) / 1e6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rate, ok := Lookup(tt.modelID)
			if !ok {
				t.Fatalf("Lookup(%q) found no rate", tt.modelID)
			}
			got := rate.Cost(tt.tokens)
			if math.Abs(got-tt.want) > cents {
				t.Errorf("Cost = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCostIsLinear is the property that lets cost be computed at read time
// from a GROUP BY instead of per stored row. If it ever fails, the report and
// the /metrics collector stop agreeing with a per-request sum.
func TestCostIsLinear(t *testing.T) {
	rate, ok := Lookup("claude-opus-5")
	if !ok {
		t.Fatal("claude-opus-5 missing from the table")
	}

	rows := []Tokens{
		{Input: 2, Output: 297, CacheRead: 14_188, CacheWrite1h: 7_222},
		{Input: 4, Output: 1_024, CacheRead: 98_765, CacheWrite5m: 3_311},
		{Input: 0, Output: 12, CacheRead: 0, CacheWrite5m: 0},
	}

	var perRow float64
	var summed Tokens
	for _, r := range rows {
		perRow += rate.Cost(r)
		summed.Add(r)
	}

	if grouped := rate.Cost(summed); math.Abs(grouped-perRow) > cents {
		t.Errorf("grouped cost %v != per-row cost %v", grouped, perRow)
	}
}

func TestCost(t *testing.T) {
	out := Tokens{Output: 1_000_000}
	tests := []struct {
		name string
		req  Request
		want float64
		ok   bool
	}{
		{"standard", Request{Model: "claude-opus-5-6", Speed: "standard", InferenceGeo: "global"}, 20, true},
		{"nothing recorded is standard", Request{Model: "claude-opus-5-6"}, 20, true},
		{"region not reported is not a surcharge", Request{Model: "claude-opus-5-6", InferenceGeo: "not_available"}, 20, true},
		{"fast", Request{Model: "claude-opus-5-6", Speed: "fast"}, 40, true},
		{"US inference", Request{Model: "claude-opus-5-6", InferenceGeo: "us"}, 22, true},
		{"surcharges stack", Request{Model: "claude-opus-5-6", Speed: "fast", InferenceGeo: "us"}, 44, true},
		{"long prompt on the model that charges for it", Request{Model: "claude-haiku-5-5", LongPrompt: true}, 2.50, true},
		{"long prompt elsewhere is free of surcharge", Request{Model: "claude-opus-5-6", LongPrompt: true}, 20, true},
		{"fast without a published rate is unpriced", Request{Model: "claude-sonnet-5-6", Speed: "fast"}, 0, false},
		{"an unknown speed is unpriced", Request{Model: "claude-opus-5-6", Speed: "turbo"}, 0, false},
		{"an unknown model is unpriced", Request{Model: "claude-opus-99"}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Cost(tt.req, out)
			if ok != tt.ok || math.Abs(got-tt.want) > cents {
				t.Errorf("Cost = %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

// TestTableIsWellFormed guards against a typo in a hand-maintained table:
// a rate of zero reads as "free" downstream, which is indistinguishable from
// a model that genuinely cost nothing.
func TestTableIsWellFormed(t *testing.T) {
	for _, id := range Models() {
		rate, ok := Lookup(id)
		if !ok {
			t.Errorf("%s: listed by Models() but Lookup misses it", id)
			continue
		}
		fields := map[string]float64{
			"input":          rate.Input,
			"output":         rate.Output,
			"cache_read":     rate.CacheRead,
			"cache_write_5m": rate.CacheWrite5m,
			"cache_write_1h": rate.CacheWrite1h,
		}
		for name, v := range fields {
			if v <= 0 {
				t.Errorf("%s: %s rate is %v, want > 0", id, name, v)
			}
		}
		// Published structure, not arbitrary numbers: a cache read is always
		// cheaper than fresh input, and the 1h write always costs more than
		// the 5m write that would otherwise have expired.
		if rate.CacheRead >= rate.Input {
			t.Errorf("%s: cache read %v is not cheaper than input %v", id, rate.CacheRead, rate.Input)
		}
		if rate.CacheWrite1h <= rate.CacheWrite5m {
			t.Errorf("%s: 1h write %v does not exceed 5m write %v", id, rate.CacheWrite1h, rate.CacheWrite5m)
		}
		if rate.CacheWrite5m <= rate.Input {
			t.Errorf("%s: 5m write %v does not exceed input %v", id, rate.CacheWrite5m, rate.Input)
		}
		if rate.Output <= rate.Input {
			t.Errorf("%s: output %v does not exceed input %v", id, rate.Output, rate.Input)
		}
	}
}
