package pricing

import (
	"strings"

	openai "github.com/sashabaranov/go-openai"
)

// ModelPricing holds pricing per 1M tokens for a model
type ModelPricing struct {
	InputPer1M  float64
	OutputPer1M float64
}

// Calculator calculates costs for LLM API usage
type Calculator struct {
	prices         map[string]ModelPricing
	defaultPricing ModelPricing

	// cacheReadPrices overrides the per-1M cache-read price for specific models.
	// Models not listed use CacheReadMultiplier * InputPer1M.
	cacheReadPrices map[string]float64
}

// Anthropic prompt-caching multipliers relative to the base input price
const (
	CacheWriteMultiplier = 1.25 // 5-minute cache writes
	CacheReadMultiplier  = 0.10
)

// NewCalculator creates a new pricing calculator with default pricing
func NewCalculator() *Calculator {
	return &Calculator{
		prices: map[string]ModelPricing{
			// OpenAI models
			"gpt-4o":            {2.50, 10.00},
			"gpt-4o-mini":       {0.15, 0.60},
			"gpt-4-turbo":       {10.00, 30.00},
			"gpt-4":             {30.00, 60.00},
			"gpt-3.5-turbo":     {0.50, 1.50},
			"gpt-4o-2024-08-06": {2.50, 10.00},
			// Anthropic models
			"claude-3-5-sonnet-20241022": {3.00, 15.00},
			"claude-sonnet-4-20250514":   {3.00, 15.00},
			"claude-3-5-haiku-20241022":  {0.80, 4.00},
			"claude-3-opus-20240229":     {15.00, 75.00},
			"claude-3-sonnet-20240229":   {3.00, 15.00},
			"claude-3-haiku-20240307":    {0.25, 1.25},
			// Current Anthropic models (first-party API list prices, Nov 2026)
			"claude-fable-5-1":  {10.00, 50.00},
			"claude-fable-5":    {10.00, 50.00},
			"claude-opus-5-5":   {4.00, 20.00},
			"claude-opus-5":     {5.00, 25.00},
			"claude-opus-4-8":   {5.00, 25.00},
			"claude-opus-4-7":   {5.00, 25.00},
			"claude-opus-4-6":   {5.00, 25.00},
			"claude-sonnet-5-5": {2.00, 10.00},
			"claude-sonnet-5":   {2.00, 10.00},
			"claude-sonnet-4-6": {3.00, 15.00},
			"claude-haiku-5-5":  {0.10, 0.50},
			"claude-haiku-4-5":  {1.00, 5.00},
		},
		cacheReadPrices: map[string]float64{
			// Models whose cache-read price is not the default 0.1x input
			"claude-fable-5-1": 0.25,
			"claude-opus-5-5":  0.20,
		},
		defaultPricing: ModelPricing{2.50, 10.00},
	}
}

// NewCalculatorWithPricing creates a calculator with custom pricing
func NewCalculatorWithPricing(prices map[string]ModelPricing, defaultPricing ModelPricing) *Calculator {
	return &Calculator{
		prices:         prices,
		defaultPricing: defaultPricing,
	}
}

// Calculate returns the cost in USD for the given model and usage
func (c *Calculator) Calculate(model string, usage openai.Usage) float64 {
	pricing := c.GetPricing(model)

	inputCost := float64(usage.PromptTokens) / 1_000_000 * pricing.InputPer1M
	outputCost := float64(usage.CompletionTokens) / 1_000_000 * pricing.OutputPer1M

	return inputCost + outputCost
}

// CalculateWithCache returns the cost in USD for Anthropic-style usage, where
// input tokens exclude cached tokens and cache writes/reads are billed separately.
func (c *Calculator) CalculateWithCache(model string, inputTokens, outputTokens, cacheWriteTokens, cacheReadTokens int) float64 {
	key, pricing := c.lookup(model)

	cacheReadPer1M := pricing.InputPer1M * CacheReadMultiplier
	if p, ok := c.cacheReadPrices[key]; ok {
		cacheReadPer1M = p
	}

	cost := float64(inputTokens) / 1_000_000 * pricing.InputPer1M
	cost += float64(outputTokens) / 1_000_000 * pricing.OutputPer1M
	cost += float64(cacheWriteTokens) / 1_000_000 * pricing.InputPer1M * CacheWriteMultiplier
	cost += float64(cacheReadTokens) / 1_000_000 * cacheReadPer1M
	return cost
}

// GetPricing returns the pricing for a model, or default if not found
func (c *Calculator) GetPricing(model string) ModelPricing {
	_, pricing := c.lookup(model)
	return pricing
}

// lookup finds pricing by exact model name, falling back to the longest known
// model name that is a "-"-delimited prefix (e.g. "claude-haiku-4-5-20251001"
// matches "claude-haiku-4-5"). Returns the matched key ("" for default pricing).
func (c *Calculator) lookup(model string) (string, ModelPricing) {
	if pricing, ok := c.prices[model]; ok {
		return model, pricing
	}
	bestKey := ""
	for key := range c.prices {
		if len(key) > len(bestKey) && strings.HasPrefix(model, key+"-") {
			bestKey = key
		}
	}
	if bestKey != "" {
		return bestKey, c.prices[bestKey]
	}
	return "", c.defaultPricing
}

// SetPricing sets the pricing for a model
func (c *Calculator) SetPricing(model string, pricing ModelPricing) {
	c.prices[model] = pricing
}

// ListModels returns all models with configured pricing
func (c *Calculator) ListModels() []string {
	models := make([]string, 0, len(c.prices))
	for model := range c.prices {
		models = append(models, model)
	}
	return models
}
