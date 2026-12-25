package httptransport

import (
	"encoding/json"
	"math"

	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Repeated cumulative reports count once. A malformed or conflicting report
// permanently invalidates this attempt's evidence without changing its response.
type usageCounter struct {
	creation  provider.CacheCreation
	parts     [3]*int64
	input     int64
	invalid   bool
	seenStart bool
	seenUsage bool
}

func isZeroMessagesStartPlaceholder(u map[string]json.RawMessage) bool {
	rawInput, ok := u["input_tokens"]
	if !ok || !isJSONZeroInt(rawInput) {
		return false
	}
	for k, v := range u {
		switch k {
		case "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens":
			if !isJSONZeroInt(v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isJSONZeroInt(raw json.RawMessage) bool {
	var n *int64
	return json.Unmarshal(raw, &n) == nil && n != nil && *n == 0
}

func (c *usageCounter) add(n int64) {
	if c.invalid || n < 0 || n != 0 && c.input != 0 && n != c.input {
		c.invalid = true
		c.input = 0
	} else if n > 0 {
		c.input = n
	}
}
func (c *usageCounter) chat(u *routing.Usage) {
	if u != nil {
		if u.Unverified || u.InputTokens < 0 || u.OutputTokens < 0 || u.InputTokens > math.MaxInt64-u.OutputTokens || u.TotalTokens != u.InputTokens+u.OutputTokens {
			c.add(-1)
			return
		}
		c.add(u.InputTokens)
	}
}
func (c *usageCounter) messages(body []byte) {
	if jsoncheck.RejectDuplicateKeys(body) != nil {
		c.add(-1)
		return
	}
	var doc struct {
		Type    string
		Message struct{ Usage map[string]json.RawMessage }
		Usage   map[string]json.RawMessage
	}
	if json.Unmarshal(body, &doc) != nil {
		c.add(-1)
		return
	}
	if c.invalid {
		return
	}
	if doc.Type == "message_start" {
		if c.seenStart || c.seenUsage || len(doc.Usage) > 0 {
			c.add(-1)
			return
		}
		c.seenStart = true
		if len(doc.Message.Usage) > 0 && isZeroMessagesStartPlaceholder(doc.Message.Usage) {
			return
		}
	}
	if len(doc.Message.Usage) > 0 || len(doc.Usage) > 0 {
		c.seenUsage = true
	}
	for _, u := range []map[string]json.RawMessage{doc.Message.Usage, doc.Usage} {
		c.creation.Observe(u["cache_creation"])
		for i, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
			if raw, ok := u[k]; ok {
				var n *int64
				if json.Unmarshal(raw, &n) != nil || n == nil || *n < 0 || c.parts[i] != nil && *c.parts[i] != *n {
					c.add(-1)
					return
				}
				c.parts[i] = n
			}
		}
	}
	if c.parts[0] == nil || !c.creation.Matches(c.parts[2]) {
		c.input = 0
		return
	}
	var total int64
	for _, part := range c.parts {
		if part == nil {
			continue
		}
		if *part > math.MaxInt64-total {
			c.add(-1)
			return
		}
		total += *part
	}
	c.input = total
}

func validChatFinish(reason string) bool {
	switch reason {
	case "stop", "length", "tool_calls", "function_call":
		return true
	}
	return false
}

func completedChat(choices []routing.Choice) bool {
	for _, c := range choices {
		if c.FinishReason == nil || c.Message == nil || !validChatFinish(*c.FinishReason) {
			return false
		}
	}
	return len(choices) > 0
}
