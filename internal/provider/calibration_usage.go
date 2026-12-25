package provider

import (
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

func (e *chatEvidence) observe(raw any) {
	if e.invalid {
		return
	}
	rawFrame := sdkBody(raw)
	var frame struct {
		Choices []struct {
			Finish *string `json:"finish_reason"`
		} `json:"choices"`

		Usage *struct {
			Input   *int64                     `json:"prompt_tokens"`
			Output  *int64                     `json:"completion_tokens"`
			Total   *int64                     `json:"total_tokens"`
			Details map[string]json.RawMessage `json:"prompt_tokens_details"`
		}
	}
	if json.Unmarshal(rawFrame, &frame) != nil {
		e.invalid = true
		return
	}
	if frame.Usage != nil && jsoncheck.RejectDuplicateKeys(rawFrame) != nil {
		e.invalid = true
		return
	}
	for _, choice := range frame.Choices {
		if choice.Finish != nil {
			switch *choice.Finish {
			case "stop", "length", "tool_calls", "function_call":
				e.finished = true
			default:
				e.invalid = true
			}
		}
	}
	u := frame.Usage
	if u == nil {
		return
	}
	if u.Input == nil || u.Output == nil || u.Total == nil || *u.Input <= 0 || *u.Output < 0 || *u.Input > math.MaxInt64-*u.Output || *u.Total != *u.Input+*u.Output || e.input != 0 && e.input != *u.Input {
		e.invalid = true
		return
	}
	e.input = *u.Input
	remaining := e.input
	for i, keys := range [][2]string{{"cached_tokens", "cached_read_tokens"}, {"cache_write_tokens", "cached_write_tokens"}} {
		count := e.cache[i]
		for _, key := range keys {
			if v, ok := u.Details[key]; ok {
				var n *int64
				if json.Unmarshal(v, &n) != nil || n == nil || *n < 0 || count != nil && *count != *n {
					e.invalid = true
					return
				}
				count = n
			}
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
