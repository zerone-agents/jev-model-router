package httptransport

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"

	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Repeated cumulative reports count once. A malformed or conflicting report
// permanently invalidates this attempt's evidence without changing its response.
type usageCounter struct {
	creation         provider.CacheCreation
	parts            [3]*int64
	input            int64
	invalid          bool
	seenStart        bool
	seenUsage        bool
	startPlaceholder bool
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
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func (c *usageCounter) messages(body []byte) {
	if jsoncheck.RejectDuplicateKeys(body) != nil {
		c.add(-1)
		return
	}
	var env map[string]json.RawMessage
	if json.Unmarshal(body, &env) != nil || env == nil {
		c.add(-1)
		return
	}
	for k := range env {
		if (k != "type" && strings.EqualFold(k, "type")) ||
			(k != "message" && strings.EqualFold(k, "message")) ||
			(k != "usage" && strings.EqualFold(k, "usage")) {
			c.add(-1)
			return
		}
	}
	var typ string
	if rawType, ok := env["type"]; ok && !isJSONNull(rawType) {
		if json.Unmarshal(rawType, &typ) != nil {
			c.add(-1)
			return
		}
	}
	var msgUsage, deltaUsage map[string]json.RawMessage
	if rawMsg, ok := env["message"]; ok && !isJSONNull(rawMsg) {
		var msg map[string]json.RawMessage
		if json.Unmarshal(rawMsg, &msg) != nil || msg == nil {
			c.add(-1)
			return
		}
		for k := range msg {
			if k != "usage" && strings.EqualFold(k, "usage") {
				c.add(-1)
				return
			}
		}
		if rawMU, ok := msg["usage"]; ok && !isJSONNull(rawMU) {
			if json.Unmarshal(rawMU, &msgUsage) != nil || msgUsage == nil {
				c.add(-1)
				return
			}
		}
	}
	hasTopLevelUsage := false
	if rawDU, ok := env["usage"]; ok && !isJSONNull(rawDU) {
		hasTopLevelUsage = true
		if json.Unmarshal(rawDU, &deltaUsage) != nil || deltaUsage == nil {
			c.add(-1)
			return
		}
	}
	if c.invalid {
		return
	}
	if typ == "message_start" {
		if c.seenStart || c.seenUsage || hasTopLevelUsage {
			c.add(-1)
			return
		}
		c.seenStart = true
		if len(msgUsage) > 0 && provider.IsZeroAnthropicStartUsage(msgUsage) {
			c.startPlaceholder = true
		}
	}
	if typ == "message_delta" && len(msgUsage) > 0 {
		c.add(-1)
		return
	}
	if len(msgUsage) > 0 || len(deltaUsage) > 0 {
		c.seenUsage = true
	}
	partitionKeys := [3]string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"}
	if c.startPlaceholder && typ != "message_start" && len(deltaUsage) > 0 {
		replaced := false
		for i, k := range partitionKeys {
			if _, ok := deltaUsage[k]; ok {
				c.parts[i] = nil
				replaced = true
			}
		}
		if replaced {
			c.startPlaceholder = false
		}
	}
	for _, u := range []map[string]json.RawMessage{msgUsage, deltaUsage} {
		c.creation.Observe(u["cache_creation"])
		for i, k := range partitionKeys {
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
