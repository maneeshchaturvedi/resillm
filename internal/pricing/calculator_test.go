package pricing

import (
	"math"
	"testing"

	openai "github.com/sashabaranov/go-openai"
)

func TestCalculateWithCache(t *testing.T) {
	c := NewCalculator()
	tests := []struct {
		name                    string
		model                   string
		in, out, cacheW, cacheR int
		want                    float64
	}{
		{"sonnet 4.6 default cache multipliers", "claude-sonnet-4-6", 1_000_000, 1_000_000, 1_000_000, 1_000_000, 3 + 15 + 3.75 + 0.30},
		{"opus 5.5 cache read override", "claude-opus-5-5", 0, 0, 0, 1_000_000, 0.20},
		{"date-suffixed id matches family", "claude-haiku-4-5-20251001", 1_000_000, 0, 0, 0, 1.00},
		{"unknown model uses default", "mystery-model", 1_000_000, 1_000_000, 0, 0, 2.50 + 10.00},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := c.CalculateWithCache(tt.model, tt.in, tt.out, tt.cacheW, tt.cacheR)
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLookup_PrefixRequiresDelimiter(t *testing.T) {
	c := NewCalculator()
	// "claude-opus-5-5" must not be priced as "claude-opus-5"
	if p := c.GetPricing("claude-opus-5-5"); p.InputPer1M != 4.00 {
		t.Errorf("claude-opus-5-5 input = %v", p.InputPer1M)
	}
	if p := c.GetPricing("claude-opus-5-20260101"); p.InputPer1M != 5.00 {
		t.Errorf("claude-opus-5 snapshot input = %v", p.InputPer1M)
	}
	if got := c.Calculate("gpt-4o", openai.Usage{PromptTokens: 1_000_000}); got != 2.50 {
		t.Errorf("existing Calculate changed: %v", got)
	}
}
