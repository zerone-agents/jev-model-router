package provider

import (
	"encoding/json"
	"math"

	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
)

// CacheCreation checks the two Anthropic TTL partitions across message_start
// and message_delta. The partitions explain the aggregate, never add to it.
type CacheCreation struct {
	parts   [2]*int64
	invalid bool
}

func (c *CacheCreation) Observe(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	if jsoncheck.RejectDuplicateKeys(raw) != nil {
		c.invalid = true
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		c.invalid = true
		return
	}
	for i, key := range []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"} {
		if value, ok := fields[key]; ok {
			var count *int64
			if json.Unmarshal(value, &count) != nil || count == nil || *count < 0 || c.parts[i] != nil && *count != *c.parts[i] {
				c.invalid = true
				return
			}
			c.parts[i] = count
			delete(fields, key)
		}
	}
	if len(fields) > 0 || c.parts == [2]*int64{} {
		c.invalid = true
	}
}

func (c CacheCreation) Matches(total *int64) bool {
	if c.invalid {
		return false
	}
	if c.parts == [2]*int64{} {
		return true
	}
	var sum int64
	for _, n := range c.parts {
		if n != nil {
			if *n > math.MaxInt64-sum {
				return false
			}
			sum += *n
		}
	}
	return total != nil && *total == sum
}
