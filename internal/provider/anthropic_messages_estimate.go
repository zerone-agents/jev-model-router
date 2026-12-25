package provider

import (
	"bytes"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"math"
	"math/big"
	"sort"
)

func nativeSum(values ...int64) int64 {
	var total int64
	for _, v := range values {
		if v > math.MaxInt64-total {
			return math.MaxInt64
		}
		total += v
	}
	return total
}
func (p *PreparedMessages) Estimate(_ routing.Target) (routing.ContextEstimate, bool, error) {
	var doc messagesDocument
	_ = json.Unmarshal(p.body, &doc)
	limit, _ := new(big.Rat).SetString(string(doc.MaxTokens))
	e := routing.ContextEstimate{ExplicitReserve: true, Method: routing.NativeContextEstimatorVersion, OutputReserve: limit.Num().Int64(), CoverageKnown: true}
	uncovered := map[string]bool{}
	text := func(s string) { e.TextBytes = nativeSum(e.TextBytes, int64(len(s))) }
	structure := func(raw json.RawMessage) {
		var compact bytes.Buffer
		_ = json.Compact(&compact, raw)
		e.StructuredBytes = nativeSum(e.StructuredBytes, int64(compact.Len()))
	}
	var content func(json.RawMessage)
	content = func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			text(s)
			return
		}
		for _, b := range inputBlocks(raw) {
			switch b.Type {
			case "text":
				text(b.Text)
			case "image":
				uncovered["images"] = true
				e.ImageTokens = nativeSum(e.ImageTokens, 8192)
			case "thinking":
				uncovered["unknown_input"] = true
				text(b.Thinking)
				text(b.Signature)
			case "redacted_thinking":
				uncovered["unknown_input"] = true
				text(b.Data)
			case "tool_use":
				uncovered["tool_calls"] = true
				text(b.ID)
				text(b.Name)
				structure(b.Input)
				e.FramingTokens = nativeSum(e.FramingTokens, 8)
			case "tool_result":
				uncovered["tool_results"] = true
				text(b.ToolUseID)
				content(b.Content)
			default:
				uncovered["unknown_input"] = true
			}
			if len(b.Cache) > 0 {
				uncovered["unknown_input"] = true
				structure(b.Cache)
			}
		}
	}
	if len(doc.System) > 0 {
		e.FramingTokens = nativeSum(e.FramingTokens, 4)
		content(doc.System)
	}
	for _, m := range doc.Messages {
		e.FramingTokens = nativeSum(e.FramingTokens, 4)
		content(m.Content)
	}
	for _, raw := range doc.Tools {
		uncovered["tool_definitions"] = true
		var tool map[string]json.RawMessage
		if json.Unmarshal(raw, &tool) != nil || tool["cache_control"] != nil {
			uncovered["unknown_input"] = true
		}
		e.FramingTokens = nativeSum(e.FramingTokens, 8)
		structure(raw)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(p.body, &fields)
	for _, key := range []string{"tool_choice", "output_config", "thinking", "metadata", "stop_sequences"} {
		if raw := fields[key]; len(raw) > 0 {
			switch key {
			case "tool_choice":
				uncovered["tool_choice"] = true
			case "output_config":
				var output map[string]json.RawMessage
				json.Unmarshal(raw, &output)
				if output["format"] != nil {
					uncovered["structured_output"] = true
				}
				for field := range output {
					if field != "format" {
						uncovered["unknown_input"] = true
					}
				}
			default:
				uncovered["unknown_input"] = true
			}
			structure(raw)
		}
	}
	e.InputTokens = nativeSum((e.TextBytes+3)/4, e.StructuredBytes, e.ImageTokens, e.FramingTokens)
	e.TotalTokens = nativeSum(e.InputTokens, e.OutputReserve)
	for category := range uncovered {
		e.UncoveredInputs = append(e.UncoveredInputs, category)
	}
	sort.Strings(e.UncoveredInputs)
	return e, false, nil
}
