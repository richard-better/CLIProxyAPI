package ledger

import "strings"

// Tokens is a request's token usage as the proxy reports it.
type Tokens struct {
	Input         int64
	Output        int64
	CacheRead     int64
	CacheCreation int64
}

// DefaultModelWeights are relative model prices: subscription limits scale with how much a
// model costs, and these follow the list-price ratios of each family.
var DefaultModelWeights = map[string]float64{
	"opus":   5,
	"sonnet": 3,
	"haiku":  1,
}

// Cost converts a request's tokens into cost units: input-token equivalents at list-price
// ratios, scaled by the model weight. Claude reports input without cached tokens; other
// providers include cached tokens in the input count.
func Cost(provider, model string, tokens Tokens, weights map[string]float64) float64 {
	weight := ModelWeight(model, weights)
	if strings.EqualFold(provider, "claude") {
		return weight * (float64(tokens.Input) +
			1.25*float64(tokens.CacheCreation) +
			0.1*float64(tokens.CacheRead) +
			5*float64(tokens.Output))
	}
	uncached := tokens.Input - tokens.CacheRead
	if uncached < 0 {
		uncached = 0
	}
	return weight * (float64(uncached) +
		1.25*float64(tokens.CacheCreation) +
		0.1*float64(tokens.CacheRead) +
		8*float64(tokens.Output))
}

// ModelWeight returns the weight of the longest key that model contains, or 1.
func ModelWeight(model string, weights map[string]float64) float64 {
	model = strings.ToLower(model)
	best, weight := "", 1.0
	for key, value := range weights {
		key = strings.ToLower(key)
		if key != "" && strings.Contains(model, key) && len(key) > len(best) {
			best, weight = key, value
		}
	}
	return weight
}
