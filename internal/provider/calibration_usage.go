package provider

import (
	"bytes"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"math"
	"sync/atomic"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Check the original fields before SDK zero filling and cumulative aggregation.
// Invalid evidence must never change the response presented to the caller.
type chatEvidence struct {
	cache    [2]*int64
	finished bool
	wire     *atomic.Int64
	input    int64
	invalid  bool
}

func isZeroChatUsagePlaceholder(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return false
	}
	prompt, ok := fields["prompt_tokens"]
	if !ok || !isJSONZeroInt(prompt) {
		return false
	}
	for k, v := range fields {
		switch k {
		case "prompt_tokens", "completion_tokens", "total_tokens":
			if !isJSONZeroInt(v) {
				return false
			}
		case "prompt_tokens_details", "completion_tokens_details":
			var details map[string]json.RawMessage
			if json.Unmarshal(v, &details) != nil || details == nil {
				return false
			}
			for _, dv := range details {
				if !isJSONZeroInt(dv) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func isJSONZeroInt(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("0"))
}

func (e *chatEvidence) observe(raw any) {
	if e.invalid {
		return
	}
	rawFrame := sdkBody(raw)
	var frame struct {
		Choices []struct {
			Finish *string `json:"finish_reason"`
		} `json:"choices"`

		UsageRaw json.RawMessage `json:"usage"`
	}
	if jsoncheck.RejectDuplicateKeys(rawFrame) != nil || json.Unmarshal(rawFrame, &frame) != nil {
		e.invalid = true
		return
	}
	hasFinish := false
	for _, choice := range frame.Choices {
		if choice.Finish != nil {
			hasFinish = true
			switch *choice.Finish {
			case "stop", "length", "tool_calls", "function_call":
				e.finished = true
			default:
				e.invalid = true
			}
		}
	}
	if e.invalid || len(frame.UsageRaw) == 0 || string(frame.UsageRaw) == "null" {
		return
	}
	if !e.finished && !hasFinish && isZeroChatUsagePlaceholder(frame.UsageRaw) {
		return
	}
	var u *struct {
		Input   *int64                     `json:"prompt_tokens"`
		Output  *int64                     `json:"completion_tokens"`
		Total   *int64                     `json:"total_tokens"`
		Details map[string]json.RawMessage `json:"prompt_tokens_details"`
	}
	if json.Unmarshal(frame.UsageRaw, &u) != nil || u == nil {
		e.invalid = true
		return
	}
	if u.Input == nil || u.Output == nil || u.Total == nil || *u.Input <= 0 || *u.Output < 0 || *u.Input > math.MaxInt64-*u.Output || *u.Total != *u.Input+*u.Output || e.input != 0 && e.input != *u.Input {
		e.invalid = true
		return
	}
	e.input = *u.Input
	remaining := e.input
	for i, keys := range [][2]string{{"cached_tokens", "cached_read_tokens"}, {"cache_write_tokens", "cached_write_tokens"}} {
		var frameVal *int64
		for _, key := range keys {
			if v, ok := u.Details[key]; ok {
				var n *int64
				if json.Unmarshal(v, &n) != nil || n == nil || *n < 0 || frameVal != nil && *frameVal != *n {
					e.invalid = true
					return
				}
				frameVal = n
			}
		}
		count := e.cache[i]
		if frameVal != nil {
			// Providers like StepFun report cached_tokens=0 until the final trailing frame.
			// Allow a single cross-frame promotion from 0 to a positive count within remaining.
			if count != nil && *count != *frameVal && (*count != 0 || *frameVal <= 0) {
				e.invalid = true
				return
			}
			count = frameVal
		}
		if count != nil {
			if *count > remaining {
				e.invalid = true
				return
			}
			e.cache[i] = count
			remaining -= *count
		}
	}
}

func (e *chatEvidence) mark(u *routing.Usage) {
	if u != nil {
		u.Unverified = e.invalid || e.input == 0 || e.input != u.InputTokens
	}
}

// The reader may run ahead of the consumer. Publish only a verified final
// count after the actual upstream terminator, never an SDK-synthesized stop.
func (e *chatEvidence) verified(input int64) int64 {
	if e.wire != nil {
		if e.wire.Load() != input {
			return 0
		}
		return input
	}
	if e.invalid || e.input != input {
		return 0
	}
	return input
}
