package httptransport

import (
	"encoding/json"
	"math"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Repeated cumulative reports count once. A malformed or conflicting report
// permanently invalidates this attempt's evidence without changing its response.
type usageCounter struct {
	input   int64
	invalid bool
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
	var doc struct {
		Message struct{ Usage map[string]json.RawMessage }
		Usage   map[string]json.RawMessage
	}
	if json.Unmarshal(body, &doc) != nil {
		c.add(-1)
		return
	}
	for _, u := range []map[string]json.RawMessage{doc.Message.Usage, doc.Usage} {
		if u["input_tokens"] == nil {
			continue
		}
		var total int64
		for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
			b := u[k]
			if b == nil {
				continue
			}
			var n int64
			if string(b) == "null" || json.Unmarshal(b, &n) != nil || n < 0 || n > math.MaxInt64-total {
				c.add(-1)
				return
			}
			total += n
		}
		c.add(total)
	}
}

func completedChat(choices []routing.Choice) bool {
	for _, c := range choices {
		if c.FinishReason == nil || c.Message == nil {
			return false
		}
		switch *c.FinishReason {
		case "stop", "length", "tool_calls", "function_call":
		default:
			return false
		}
	}
	return len(choices) > 0
}
