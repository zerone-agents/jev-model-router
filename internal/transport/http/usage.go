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
	creation provider.CacheCreation
	parts    [3]*int64
	input    int64
	invalid  bool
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
