package ai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math"
)

// Usage is what an answer cost, in tokens. The kinds don't overlap, whatever
// the provider's own numbers do.
type Usage struct {
	Input, Output, CacheRead, CacheWrite int64 // Output includes reasoning
}

// Weights is what a token of each kind counts.
type Weights struct {
	Input, Output, CacheRead, CacheWrite int64
}

// Cost is the weighted sum. It saturates instead of overflowing. Weights must
// not be negative.
func (u Usage) Cost(w Weights) int64 {
	var sum int64
	for _, c := range [...]int64{
		mul(u.Input, w.Input), mul(u.Output, w.Output),
		mul(u.CacheRead, w.CacheRead), mul(u.CacheWrite, w.CacheWrite),
	} {
		sum = add(sum, c)
	}
	return sum
}

// wireUsage is a usage object of any of the three APIs. The numbers are parsed
// one by one, so that an unexpected one doesn't lose the others.
type wireUsage struct {
	InputTokens  jsontext.Value `json:"input_tokens"` // Anthropic and Responses
	OutputTokens jsontext.Value `json:"output_tokens"`

	CacheRead  jsontext.Value `json:"cache_read_input_tokens"` // Anthropic
	CacheWrite jsontext.Value `json:"cache_creation_input_tokens"`
	Iterations jsontext.Value `json:"iterations"`

	PromptTokens     jsontext.Value `json:"prompt_tokens"` // Chat Completions
	CompletionTokens jsontext.Value `json:"completion_tokens"`

	InputDetails  jsontext.Value `json:"input_tokens_details"`
	PromptDetails jsontext.Value `json:"prompt_tokens_details"`
}

type wireDetails struct {
	Cached     jsontext.Value `json:"cached_tokens"`
	CacheWrite jsontext.Value `json:"cache_write_tokens"`
}

// update takes over what w reports, and says whether that includes the output.
func (u *Usage) update(f Format, w wireUsage) (output bool) {
	if f == Anthropic {
		// The top level leaves out compaction, advisor calls and declined
		// attempts; iterations has everything that is billed. The numbers of a
		// stream only grow.
		var all Usage
		var iterations []wireUsage
		_ = json.Unmarshal(w.Iterations, &iterations, lenient)
		for _, i := range iterations {
			all.Input = add(all.Input, number(i.InputTokens))
			all.Output = add(all.Output, number(i.OutputTokens))
			all.CacheRead = add(all.CacheRead, number(i.CacheRead))
			all.CacheWrite = add(all.CacheWrite, number(i.CacheWrite))
		}
		u.Input = max(u.Input, number(w.InputTokens), all.Input)
		u.Output = max(u.Output, number(w.OutputTokens), all.Output)
		u.CacheRead = max(u.CacheRead, number(w.CacheRead), all.CacheRead)
		u.CacheWrite = max(u.CacheWrite, number(w.CacheWrite), all.CacheWrite)
		return w.OutputTokens.Kind() == '0'
	}
	var in, prompt wireDetails
	_ = json.Unmarshal(w.InputDetails, &in, lenient)
	_ = json.Unmarshal(w.PromptDetails, &prompt, lenient)
	u.Output = max(number(w.OutputTokens), number(w.CompletionTokens))
	u.CacheRead = max(number(in.Cached), number(prompt.Cached))
	u.CacheWrite = max(number(in.CacheWrite), number(prompt.CacheWrite))
	// OpenAI's input includes the cached tokens.
	input := max(number(w.InputTokens), number(w.PromptTokens))
	u.Input = max(max(input-u.CacheRead, 0)-u.CacheWrite, 0)
	return w.OutputTokens.Kind() == '0' || w.CompletionTokens.Kind() == '0'
}

// add adds two numbers >= 0 and stops at the largest one.
func add(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
