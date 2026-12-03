package service

import (
	"math"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// Presence is distinct from a positive token count: an explicit zero is a valid
// report, while an absent, empty or unrecognized usage object is not.
func hasAnthropicUsageFields(node gjson.Result) bool {
	if !node.IsObject() {
		return false
	}
	for _, path := range []string{
		"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens",
		"cached_tokens", "prompt_tokens", "completion_tokens", "prompt_cache_hit_tokens", "prompt_cache_miss_tokens",
		"prompt_tokens_details.cached_tokens", "cache_creation.ephemeral_5m_input_tokens",
		"cache_creation.ephemeral_1h_input_tokens",
	} {
		value := node.Get(path)
		switch value.Type {
		case gjson.Number:
			number := value.Float()
			if !math.IsNaN(number) && !math.IsInf(number, 0) && number >= 0 &&
				number < math.Ldexp(1, strconv.IntSize-1) && math.Trunc(number) == number {
				return true
			}
		case gjson.String:
			if number, err := strconv.ParseInt(strings.TrimSpace(value.String()), 10, strconv.IntSize); err == nil && number >= 0 {
				return true
			}
		}
	}
	return false
}

func (u *ClaudeUsage) hasReportedUsage() bool {
	return u != nil && (u.usageReported || u.hasObservedTokens())
}
