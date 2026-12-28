package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func checkAllowedKeys(obj map[string]json.RawMessage, context string, allowed ...string) error {
	set := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		set[k] = true
	}
	for k := range obj {
		if !set[k] {
			return &routing.Error{
				Code:    "unsupported_request",
				Message: fmt.Sprintf("unsupported %s field for cross-protocol conversion: %s", context, k),
				Field:   k,
			}
		}
	}
	return nil
}

func decodeRawObjectStrict(raw json.RawMessage, ctx string) (map[string]json.RawMessage, error) {
	if uniqueJSON(raw) != nil {
		return nil, routing.Fail("invalid_request", ctx+" must be unambiguous valid JSON")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, routing.Fail("invalid_request", ctx+" must be a JSON object")
	}
	return obj, nil
}

// buildChatBodyFromResponses converts a validated native Responses API request
// into a strict lossless OpenAI Chat Completions request body.
// Any field that cannot be represented losslessly returns 422 unsupported_request.
func buildChatBodyFromResponses(target routing.Target, p *PreparedResponses) (json.RawMessage, error) {
	fields, err := decodeRawObjectStrict(p.body, "Responses body")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(fields, "Responses",
		"model", "instructions", "input", "tools", "tool_choice",
		"parallel_tool_calls", "text", "temperature", "top_p",
		"max_output_tokens", "reasoning", "store", "stream",
		"metadata", "user",
	); err != nil {
		return nil, err
	}

	out := map[string]any{
		"model": target.Model.UpstreamName,
	}
	if rawStream, ok := fields["stream"]; ok && !isRawNull(rawStream) {
		var stream bool
		if json.Unmarshal(rawStream, &stream) != nil {
			return nil, routing.Fail("invalid_request", "stream must be a boolean")
		}
		if stream {
			out["stream"] = true
			out["stream_options"] = map[string]any{"include_usage": true}
		}
	}

	var messages []any
	hasSystem := false
	hasDeveloper := false

	if rawInst, ok := fields["instructions"]; ok && !isRawNull(rawInst) {
		var inst string
		if json.Unmarshal(rawInst, &inst) != nil {
			return nil, routing.Fail("invalid_request", "instructions must be a string")
		}
		if inst != "" {
			hasSystem = true
			messages = append(messages, map[string]any{"role": "system", "content": inst})
		}
	}

	inputMessages, inputHasSystem, inputHasDeveloper, err := convertResponsesInputToChat(fields["input"])
	if err != nil {
		return nil, err
	}
	if inputHasSystem {
		hasSystem = true
	}
	if inputHasDeveloper {
		hasDeveloper = true
	}
	// Explicit documented rule: Chat has no distinct developer role priority.
	// Allowing developer->system is only unambiguous when system/instructions
	// are not simultaneously present in the same request.
	if hasSystem && hasDeveloper {
		return nil, routing.Fail("unsupported_request", "cannot preserve distinct developer and system priority on Chat Completions upstream")
	}
	messages = append(messages, inputMessages...)
	out["messages"] = messages

	if rawTools, ok := fields["tools"]; ok && !isRawNull(rawTools) {
		chatTools, err := convertResponsesToolsToChat(rawTools)
		if err != nil {
			return nil, err
		}
		if len(chatTools) > 0 {
			out["tools"] = chatTools
		}
	}

	if rawChoice, ok := fields["tool_choice"]; ok && !isRawNull(rawChoice) {
		chatChoice, err := convertResponsesToolChoiceToChat(rawChoice)
		if err != nil {
			return nil, err
		}
		out["tool_choice"] = chatChoice
	}

	if rawParallel, ok := fields["parallel_tool_calls"]; ok && !isRawNull(rawParallel) {
		var parallel bool
		if json.Unmarshal(rawParallel, &parallel) != nil {
			return nil, routing.Fail("invalid_request", "parallel_tool_calls must be a boolean")
		}
		out["parallel_tool_calls"] = parallel
	}

	if rawText, ok := fields["text"]; ok && !isRawNull(rawText) {
		rf, err := convertResponsesTextFormatToChat(rawText)
		if err != nil {
			return nil, err
		}
		if rf != nil {
			out["response_format"] = rf
		}
	}

	if rawTemp, ok := fields["temperature"]; ok && !isRawNull(rawTemp) {
		out["temperature"] = rawTemp
	}
	if rawTopP, ok := fields["top_p"]; ok && !isRawNull(rawTopP) {
		out["top_p"] = rawTopP
	}
	if rawMax, ok := fields["max_output_tokens"]; ok && !isRawNull(rawMax) {
		out["max_completion_tokens"] = rawMax
	}

	if rawReasoning, ok := fields["reasoning"]; ok && !isRawNull(rawReasoning) {
		rObj, err := decodeRawObjectStrict(rawReasoning, "reasoning")
		if err != nil {
			return nil, err
		}
		if err := checkAllowedKeys(rObj, "reasoning", "effort"); err != nil {
			return nil, err
		}
		if rawEffort, ok := rObj["effort"]; ok && !isRawNull(rawEffort) {
			var effort string
			if json.Unmarshal(rawEffort, &effort) != nil {
				return nil, routing.Fail("invalid_request", "reasoning.effort must be a string")
			}
			if effort != "" {
				out["reasoning_effort"] = effort
			}
		}
	}

	if rawMeta, ok := fields["metadata"]; ok && !isRawNull(rawMeta) {
		out["metadata"] = rawMeta
	}
	if rawUser, ok := fields["user"]; ok && !isRawNull(rawUser) {
		out["user"] = rawUser
	}
	return json.Marshal(out)
}

func convertResponsesInputToChat(rawInput json.RawMessage) ([]any, bool, bool, error) {
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) == 0 {
		return nil, false, false, routing.Fail("invalid_request", "input is required")
	}
	if trimmed[0] == '"' {
		return []any{map[string]any{"role": "user", "content": rawInput}}, false, false, nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return nil, false, false, routing.Fail("invalid_request", "input must be a string or array")
	}

	var out []any
	hasSystem := false
	hasDeveloper := false
	var pendingReasoning []string
	consumePendingReasoning := func() string {
		if len(pendingReasoning) == 0 {
			return ""
		}
		joined := strings.Join(pendingReasoning, "\n")
		pendingReasoning = nil
		return joined
	}
	for _, rawItem := range rawItems {
		item, err := decodeRawObjectStrict(rawItem, "input item")
		if err != nil {
			return nil, false, false, err
		}
		var itemType string
		if rt, ok := item["type"]; ok && !isRawNull(rt) {
			if json.Unmarshal(rt, &itemType) != nil {
				return nil, false, false, routing.Fail("invalid_request", "input item type must be a string")
			}
		}
		switch itemType {
		case "reasoning":
			// Allow replaying Responses reasoning output items that contain only
			// summary_text entries; reject encrypted_content, raw content, and
			// any other fields that cannot be represented on Chat Completions.
			if rawEnc, ok := item["encrypted_content"]; ok && !isRawNull(rawEnc) {
				return nil, false, false, routing.Fail("unsupported_request", "reasoning.encrypted_content cannot be converted to Chat Completions")
			}
			if rawContent, ok := item["content"]; ok && !isRawNull(rawContent) {
				return nil, false, false, routing.Fail("unsupported_request", "reasoning.content cannot be converted to Chat Completions")
			}
			if err := checkAllowedKeys(item, "reasoning", "type", "id", "summary", "status"); err != nil {
				return nil, false, false, err
			}
			if rawID, ok := item["id"]; ok && !isRawNull(rawID) {
				var id string
				if json.Unmarshal(rawID, &id) != nil {
					return nil, false, false, routing.Fail("invalid_request", "reasoning.id must be a string")
				}
			}
			if rawStatus, ok := item["status"]; ok && !isRawNull(rawStatus) {
				var status string
				if json.Unmarshal(rawStatus, &status) != nil {
					return nil, false, false, routing.Fail("invalid_request", "reasoning.status must be a string")
				}
			}
			if rawSummary, ok := item["summary"]; ok && !isRawNull(rawSummary) {
				var rawParts []json.RawMessage
				if err := json.Unmarshal(rawSummary, &rawParts); err != nil {
					return nil, false, false, routing.Fail("invalid_request", "reasoning.summary must be an array")
				}
				for _, rp := range rawParts {
					part, err := decodeRawObjectStrict(rp, "reasoning summary part")
					if err != nil {
						return nil, false, false, err
					}
					if err := checkAllowedKeys(part, "reasoning summary part", "type", "text"); err != nil {
						return nil, false, false, err
					}
					var pt, text string
					if json.Unmarshal(part["type"], &pt) != nil || pt != "summary_text" {
						return nil, false, false, routing.Fail("unsupported_request", "unsupported reasoning summary part type for Chat conversion: "+pt)
					}
					if json.Unmarshal(part["text"], &text) != nil {
						return nil, false, false, routing.Fail("invalid_request", "reasoning summary text must be a string")
					}
					if text != "" {
						pendingReasoning = append(pendingReasoning, text)
					}
				}
			}
		case "", "message":
			// Allow self-contained historical message.id returned by our own Responses output.
			// Server-side item_reference continues to be rejected unconditionally.
			if err := checkAllowedKeys(item, "input message", "type", "id", "role", "content", "status"); err != nil {
				return nil, false, false, err
			}
			if rawID, ok := item["id"]; ok && !isRawNull(rawID) {
				var id string
				if json.Unmarshal(rawID, &id) != nil {
					return nil, false, false, routing.Fail("invalid_request", "message.id must be a string")
				}
			}
			var role string
			if json.Unmarshal(item["role"], &role) != nil || role == "" {
				return nil, false, false, routing.Fail("invalid_request", "message role is required")
			}
			switch role {
			case "system":
				hasSystem = true
			case "developer":
				// Explicit policy: map developer -> system preserving order.
				hasDeveloper = true
				role = "system"
			case "user", "assistant":
			default:
				return nil, false, false, routing.Fail("unsupported_request", "unsupported message role: "+role)
			}
			content, err := convertResponsesContentToChat(item["content"])
			if err != nil {
				return nil, false, false, err
			}
			msg := map[string]any{"role": role, "content": content}
			if role == "assistant" {
				if rc := consumePendingReasoning(); rc != "" {
					msg["reasoning_content"] = rc
				}
			} else if len(pendingReasoning) > 0 {
				return nil, false, false, routing.Fail("unsupported_request", "reasoning summary cannot be attached without a following assistant message or function_call")
			}
			out = append(out, msg)
		case "function_call":
			if err := checkAllowedKeys(item, "function_call", "type", "id", "call_id", "name", "arguments", "status"); err != nil {
				return nil, false, false, err
			}
			var callID, name, args string
			if json.Unmarshal(item["call_id"], &callID) != nil || callID == "" {
				return nil, false, false, routing.Fail("invalid_request", "function_call.call_id is required")
			}
			if json.Unmarshal(item["name"], &name) != nil || name == "" {
				return nil, false, false, routing.Fail("invalid_request", "function_call.name is required")
			}
			if json.Unmarshal(item["arguments"], &args) != nil {
				return nil, false, false, routing.Fail("invalid_request", "function_call.arguments must be a string")
			}
			tc := map[string]any{
				"id":       callID,
				"type":     "function",
				"function": map[string]any{"name": name, "arguments": args},
			}
			// Coalesce consecutive function_call items into the preceding assistant tool_calls message.
			if len(out) > 0 {
				if prev, ok := out[len(out)-1].(map[string]any); ok && prev["role"] == "assistant" {
					calls, _ := prev["tool_calls"].([]any)
					prev["tool_calls"] = append(calls, tc)
					if rc := consumePendingReasoning(); rc != "" {
						if existing, _ := prev["reasoning_content"].(string); existing != "" {
							prev["reasoning_content"] = existing + "\n" + rc
						} else {
							prev["reasoning_content"] = rc
						}
					}
					continue
				}
			}
			msg := map[string]any{"role": "assistant", "tool_calls": []any{tc}}
			if rc := consumePendingReasoning(); rc != "" {
				msg["reasoning_content"] = rc
			}
			out = append(out, msg)
		case "function_call_output":
			if len(pendingReasoning) > 0 {
				return nil, false, false, routing.Fail("unsupported_request", "reasoning summary cannot be attached without a following assistant message or function_call")
			}
			if err := checkAllowedKeys(item, "function_call_output", "type", "id", "call_id", "output", "status"); err != nil {
				return nil, false, false, err
			}
			var callID string
			if json.Unmarshal(item["call_id"], &callID) != nil || callID == "" {
				return nil, false, false, routing.Fail("invalid_request", "function_call_output.call_id is required")
			}
			if len(item["output"]) == 0 || isRawNull(item["output"]) {
				return nil, false, false, routing.Fail("invalid_request", "function_call_output.output is required")
			}
			content, err := convertToolResultContent(item["output"], false)
			if err != nil {
				return nil, false, false, err
			}
			out = append(out, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      content,
			})
		default:
			return nil, false, false, routing.Fail("unsupported_request", "unsupported Responses input item type for Chat conversion: "+itemType)
		}
	}
	if len(pendingReasoning) > 0 {
		return nil, false, false, routing.Fail("unsupported_request", "reasoning summary cannot be attached without a following assistant message or function_call")
	}
	return out, hasSystem, hasDeveloper, nil
}

func convertResponsesContentToChat(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return "", nil
	}
	if trimmed[0] == '"' {
		return raw, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return nil, routing.Fail("invalid_request", "message content must be a string or array")
	}
	parts := make([]any, 0, len(rawParts))
	for _, rp := range rawParts {
		part, err := decodeRawObjectStrict(rp, "content part")
		if err != nil {
			return nil, err
		}
		var pt string
		if json.Unmarshal(part["type"], &pt) != nil {
			return nil, routing.Fail("invalid_request", "content part type must be a string")
		}
		switch pt {
		case "input_text", "output_text", "text":
			if err := checkAllowedKeys(part, "text content part", "type", "text", "annotations", "logprobs"); err != nil {
				return nil, err
			}
			if v, ok := part["annotations"]; ok && !isRawNull(v) && string(bytes.TrimSpace(v)) != "[]" {
				return nil, routing.Fail("unsupported_request", "content annotations cannot be preserved on Chat Completions")
			}
			if v, ok := part["logprobs"]; ok && !isRawNull(v) && string(bytes.TrimSpace(v)) != "[]" {
				return nil, routing.Fail("unsupported_request", "content logprobs cannot be preserved on Chat Completions")
			}
			parts = append(parts, map[string]any{"type": "text", "text": part["text"]})
		case "input_image":
			if err := checkAllowedKeys(part, "input_image", "type", "image_url", "detail"); err != nil {
				return nil, err
			}
			var imgURL string
			if json.Unmarshal(part["image_url"], &imgURL) != nil || imgURL == "" {
				return nil, routing.Fail("invalid_request", "input_image.image_url must be a non-empty string")
			}
			iu := map[string]any{"url": imgURL}
			if rawDetail, ok := part["detail"]; ok && !isRawNull(rawDetail) {
				iu["detail"] = rawDetail
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": iu})
		default:
			return nil, routing.Fail("unsupported_request", "unsupported Responses content part type for Chat conversion: "+pt)
		}
	}
	return parts, nil
}

func convertResponsesToolsToChat(raw json.RawMessage) ([]any, error) {
	var rawTools []json.RawMessage
	if err := json.Unmarshal(raw, &rawTools); err != nil {
		return nil, routing.Fail("invalid_request", "tools must be an array")
	}
	out := make([]any, 0, len(rawTools))
	for _, rt := range rawTools {
		tool, err := decodeRawObjectStrict(rt, "tool")
		if err != nil {
			return nil, err
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) != nil || typ != "function" {
			return nil, routing.Fail("unsupported_request", "only function tools can be converted to Chat Completions; got: "+typ)
		}
		if err := checkAllowedKeys(tool, "function tool", "type", "name", "description", "parameters", "strict"); err != nil {
			return nil, err
		}
		// Critical r3 rule: Responses defaults to strictifying omitted strict,
		// whereas Chat defaults to non-strict. Omitted strict cannot be proven lossless.
		rawStrict, hasStrict := tool["strict"]
		if !hasStrict || isRawNull(rawStrict) {
			return nil, routing.Fail("unsupported_request", "function tool strict must be explicitly true or false for Responses to Chat conversion")
		}
		var strict bool
		if json.Unmarshal(rawStrict, &strict) != nil {
			return nil, routing.Fail("invalid_request", "tool.strict must be a boolean")
		}
		var name string
		if json.Unmarshal(tool["name"], &name) != nil || name == "" {
			return nil, routing.Fail("invalid_request", "tool.name is required")
		}
		fn := map[string]any{
			"name":   name,
			"strict": strict,
		}
		if d, ok := tool["description"]; ok && !isRawNull(d) {
			fn["description"] = d
		}
		if params, ok := tool["parameters"]; ok && !isRawNull(params) {
			fn["parameters"] = params
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}

func convertResponsesToolChoiceToChat(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, routing.Fail("invalid_request", "tool_choice is empty")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, routing.Fail("invalid_request", "invalid tool_choice string")
		}
		switch s {
		case "auto", "none", "required":
			return s, nil
		default:
			return nil, routing.Fail("unsupported_request", "unsupported tool_choice value: "+s)
		}
	}
	obj, err := decodeRawObjectStrict(trimmed, "tool_choice")
	if err != nil {
		return nil, err
	}
	var typ string
	if json.Unmarshal(obj["type"], &typ) != nil || typ != "function" {
		return nil, routing.Fail("unsupported_request", "unsupported tool_choice type: "+typ)
	}
	if err := checkAllowedKeys(obj, "tool_choice", "type", "name"); err != nil {
		return nil, err
	}
	var name string
	if json.Unmarshal(obj["name"], &name) != nil || name == "" {
		return nil, routing.Fail("invalid_request", "tool_choice.name is required")
	}
	return map[string]any{"type": "function", "function": map[string]any{"name": name}}, nil
}

func convertResponsesTextFormatToChat(raw json.RawMessage) (any, error) {
	textObj, err := decodeRawObjectStrict(raw, "text")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(textObj, "text", "format"); err != nil {
		return nil, err
	}
	rawFmt, ok := textObj["format"]
	if !ok || isRawNull(rawFmt) {
		return nil, nil
	}
	fmtObj, err := decodeRawObjectStrict(rawFmt, "text.format")
	if err != nil {
		return nil, err
	}
	var typ string
	if json.Unmarshal(fmtObj["type"], &typ) != nil {
		return nil, routing.Fail("invalid_request", "text.format.type is required")
	}
	switch typ {
	case "text":
		if err := checkAllowedKeys(fmtObj, "text.format", "type"); err != nil {
			return nil, err
		}
		return map[string]any{"type": "text"}, nil
	case "json_object":
		if err := checkAllowedKeys(fmtObj, "text.format", "type"); err != nil {
			return nil, err
		}
		return map[string]any{"type": "json_object"}, nil
	case "json_schema":
		if err := checkAllowedKeys(fmtObj, "text.format", "type", "name", "description", "schema", "strict"); err != nil {
			return nil, err
		}
		js := map[string]any{}
		for _, k := range []string{"name", "description", "schema", "strict"} {
			if v, ok := fmtObj[k]; ok && !isRawNull(v) {
				js[k] = v
			}
		}
		return map[string]any{"type": "json_schema", "json_schema": js}, nil
	default:
		return nil, routing.Fail("unsupported_request", "unsupported text.format.type: "+typ)
	}
}

// buildResponsesBodyFromChat converts a validated OpenAI Chat Completions request
// into a strict lossless OpenAI Responses API request body, forcing store: false.
func buildResponsesBodyFromChat(target routing.Target, r routing.Request) (json.RawMessage, error) {
	raw := r.PrivacyInput()
	fields, err := decodeRawObjectStrict(raw, "Chat body")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(fields, "Chat",
		"model", "messages", "tools", "tool_choice", "parallel_tool_calls",
		"response_format", "temperature", "top_p", "max_tokens",
		"max_completion_tokens", "reasoning_effort", "n", "stop",
		"logprobs", "top_logprobs", "chat_template_kwargs",
		"stream", "stream_options", "user", "metadata", "store",
	); err != nil {
		return nil, err
	}
	if rawN, ok := fields["n"]; ok && !isRawNull(rawN) {
		var num json.Number
		dec := json.NewDecoder(bytes.NewReader(rawN))
		dec.UseNumber()
		if dec.Decode(&num) != nil {
			return nil, routing.Fail("invalid_request", "n must be an integer")
		}
		rat, ok := new(big.Rat).SetString(string(num))
		if !ok || !rat.IsInt() || rat.Num().Cmp(big.NewInt(1)) != 0 {
			return nil, routing.Fail("unsupported_request", "only n=1 is supported for Chat to Responses conversion")
		}
	}
	if rawStop, ok := fields["stop"]; ok && !isRawNull(rawStop) {
		trimmed := bytes.TrimSpace(rawStop)
		if string(trimmed) != `""` && string(trimmed) != `[]` {
			return nil, routing.Fail("unsupported_request", "stop sequences are not supported on Responses upstream")
		}
	}
	if rawLP, ok := fields["logprobs"]; ok && !isRawNull(rawLP) {
		return nil, routing.Fail("unsupported_request", "logprobs is not supported for Chat to Responses conversion")
	}
	if rawTLP, ok := fields["top_logprobs"]; ok && !isRawNull(rawTLP) {
		return nil, routing.Fail("unsupported_request", "top_logprobs is not supported for Chat to Responses conversion")
	}
	if rawCTK, ok := fields["chat_template_kwargs"]; ok && !isRawNull(rawCTK) {
		return nil, routing.Fail("unsupported_request", "chat_template_kwargs is not supported on Responses upstream")
	}
	if rawStore, ok := fields["store"]; ok && !isRawNull(rawStore) {
		var store bool
		if json.Unmarshal(rawStore, &store) != nil {
			return nil, routing.Fail("invalid_request", "store must be a boolean")
		}
		if store {
			return nil, routing.Fail("unsupported_request", "store: true is not supported in stateless mode")
		}
	}

	input, err := convertChatMessagesToResponses(fields["messages"])
	if err != nil {
		return nil, err
	}

	out := map[string]any{
		"model": target.Model.UpstreamName,
		"store": false, // Always forced stateless!
		"input": input,
	}
	if r.Stream {
		out["stream"] = true
	}
	if rawTools, ok := fields["tools"]; ok && !isRawNull(rawTools) {
		tools, err := convertChatToolsToResponses(rawTools)
		if err != nil {
			return nil, err
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}
	if rawChoice, ok := fields["tool_choice"]; ok && !isRawNull(rawChoice) {
		choice, err := convertChatToolChoiceToResponses(rawChoice)
		if err != nil {
			return nil, err
		}
		out["tool_choice"] = choice
	}
	if rawParallel, ok := fields["parallel_tool_calls"]; ok && !isRawNull(rawParallel) {
		var parallel bool
		if json.Unmarshal(rawParallel, &parallel) != nil {
			return nil, routing.Fail("invalid_request", "parallel_tool_calls must be a boolean")
		}
		out["parallel_tool_calls"] = parallel
	}
	if rawRF, ok := fields["response_format"]; ok && !isRawNull(rawRF) {
		textFmt, err := convertChatResponseFormatToResponses(rawRF)
		if err != nil {
			return nil, err
		}
		out["text"] = map[string]any{"format": textFmt}
	}
	if rawTemp, ok := fields["temperature"]; ok && !isRawNull(rawTemp) {
		out["temperature"] = rawTemp
	}
	if rawTopP, ok := fields["top_p"]; ok && !isRawNull(rawTopP) {
		out["top_p"] = rawTopP
	}
	if rawMax, ok := fields["max_completion_tokens"]; ok && !isRawNull(rawMax) {
		out["max_output_tokens"] = rawMax
	} else if rawMax, ok := fields["max_tokens"]; ok && !isRawNull(rawMax) {
		out["max_output_tokens"] = rawMax
	}
	if rawEffort, ok := fields["reasoning_effort"]; ok && !isRawNull(rawEffort) {
		var effort string
		if json.Unmarshal(rawEffort, &effort) != nil {
			return nil, routing.Fail("invalid_request", "reasoning_effort must be a string")
		}
		if effort != "" {
			out["reasoning"] = map[string]any{"effort": effort}
		}
	}
	if rawUser, ok := fields["user"]; ok && !isRawNull(rawUser) {
		out["user"] = rawUser
	}
	if rawMeta, ok := fields["metadata"]; ok && !isRawNull(rawMeta) {
		out["metadata"] = rawMeta
	}
	return json.Marshal(out)
}

func convertChatMessagesToResponses(raw json.RawMessage) ([]any, error) {
	var rawMsgs []json.RawMessage
	if err := json.Unmarshal(raw, &rawMsgs); err != nil || len(rawMsgs) == 0 {
		return nil, routing.Fail("invalid_request", "messages must be a non-empty array")
	}
	var out []any
	for _, rm := range rawMsgs {
		msg, err := decodeRawObjectStrict(rm, "message")
		if err != nil {
			return nil, err
		}
		if err := checkAllowedKeys(msg, "message", "role", "content", "tool_calls", "tool_call_id", "refusal", "reasoning_content", "extra_content"); err != nil {
			return nil, err
		}
		if v, ok := msg["extra_content"]; ok && !isRawNull(v) {
			return nil, routing.Fail("unsupported_request", "extra_content / thought signature cannot be converted to Responses")
		}
		if v, ok := msg["reasoning_content"]; ok && !isRawNull(v) {
			return nil, routing.Fail("unsupported_request", "reasoning_content history cannot be converted losslessly to Responses")
		}
		var role string
		if json.Unmarshal(msg["role"], &role) != nil || role == "" {
			return nil, routing.Fail("invalid_request", "message.role is required")
		}
		switch role {
		case "system", "developer", "user":
			content, err := convertChatContentToResponses(msg["content"], false)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{"role": role, "content": content})
		case "assistant":
			content, err := convertChatContentToResponses(msg["content"], true)
			if err != nil {
				return nil, err
			}
			if rawRefusal, ok := msg["refusal"]; ok && !isRawNull(rawRefusal) {
				var refusal string
				if json.Unmarshal(rawRefusal, &refusal) != nil {
					return nil, routing.Fail("invalid_request", "message.refusal must be a string")
				}
				if refusal != "" {
					var parts []any
					switch c := content.(type) {
					case []any:
						parts = c
					case json.RawMessage:
						var s string
						if json.Unmarshal(c, &s) == nil && s != "" {
							parts = append(parts, map[string]any{"type": "output_text", "text": s})
						}
					}
					parts = append(parts, map[string]any{"type": "refusal", "refusal": refusal})
					content = parts
				}
			}
			hasContent := content != nil && content != ""
			if rawCalls, ok := msg["tool_calls"]; ok && !isRawNull(rawCalls) {
				var calls []json.RawMessage
				if json.Unmarshal(rawCalls, &calls) != nil {
					return nil, routing.Fail("invalid_request", "tool_calls must be an array")
				}
				if hasContent {
					out = append(out, map[string]any{"role": "assistant", "content": content})
				}
				for _, rc := range calls {
					call, err := decodeRawObjectStrict(rc, "tool_call")
					if err != nil {
						return nil, err
					}
					if err := checkAllowedKeys(call, "tool_call", "id", "type", "function", "index", "extra_content"); err != nil {
						return nil, err
					}
					if v, ok := call["extra_content"]; ok && !isRawNull(v) {
						return nil, routing.Fail("unsupported_request", "tool_call.extra_content / thought signature cannot be converted to Responses")
					}
					var id, typ string
					if json.Unmarshal(call["id"], &id) != nil || id == "" {
						return nil, routing.Fail("invalid_request", "tool_call.id is required")
					}
					if json.Unmarshal(call["type"], &typ) != nil || typ != "function" {
						return nil, routing.Fail("unsupported_request", "unsupported tool_call type: "+typ)
					}
					fn, err := decodeRawObjectStrict(call["function"], "tool_call.function")
					if err != nil {
						return nil, err
					}
					var name, args string
					if json.Unmarshal(fn["name"], &name) != nil || name == "" {
						return nil, routing.Fail("invalid_request", "tool_call.function.name is required")
					}
					if json.Unmarshal(fn["arguments"], &args) != nil {
						return nil, routing.Fail("invalid_request", "tool_call.function.arguments must be a string")
					}
					out = append(out, map[string]any{
						"type":      "function_call",
						"call_id":   id,
						"name":      name,
						"arguments": args,
					})
				}
				continue
			}
			out = append(out, map[string]any{"role": "assistant", "content": content})
		case "tool":
			var callID string
			if json.Unmarshal(msg["tool_call_id"], &callID) != nil || callID == "" {
				return nil, routing.Fail("invalid_request", "tool_call_id is required for tool message")
			}
			output := msg["content"]
			if len(output) == 0 || isRawNull(output) {
				output = json.RawMessage(`""`)
			}
			convertedOutput, err := convertToolResultContent(output, true)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  convertedOutput,
			})
		default:
			return nil, routing.Fail("unsupported_request", "unsupported message role: "+role)
		}
	}
	return out, nil
}

func convertChatContentToResponses(raw json.RawMessage, assistant bool) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return "", nil
	}
	if trimmed[0] == '"' {
		return raw, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return nil, routing.Fail("invalid_request", "content must be a string or array")
	}
	parts := make([]any, 0, len(rawParts))
	for _, rp := range rawParts {
		part, err := decodeRawObjectStrict(rp, "content block")
		if err != nil {
			return nil, err
		}
		var pt string
		if json.Unmarshal(part["type"], &pt) != nil {
			return nil, routing.Fail("invalid_request", "content block type is required")
		}
		switch pt {
		case "text":
			if err := checkAllowedKeys(part, "text block", "type", "text"); err != nil {
				return nil, err
			}
			t := "input_text"
			if assistant {
				t = "output_text"
			}
			parts = append(parts, map[string]any{"type": t, "text": part["text"]})
		case "image_url":
			if assistant {
				return nil, routing.Fail("unsupported_request", "assistant image_url block is not supported on Responses")
			}
			if err := checkAllowedKeys(part, "image_url block", "type", "image_url"); err != nil {
				return nil, err
			}
			iu, err := decodeRawObjectStrict(part["image_url"], "image_url")
			if err != nil {
				return nil, err
			}
			if err := checkAllowedKeys(iu, "image_url", "url", "detail"); err != nil {
				return nil, err
			}
			res := map[string]any{"type": "input_image", "image_url": iu["url"]}
			if d, ok := iu["detail"]; ok && !isRawNull(d) {
				res["detail"] = d
			}
			parts = append(parts, res)
		default:
			return nil, routing.Fail("unsupported_request", "unsupported Chat content block type for Responses conversion: "+pt)
		}
	}
	return parts, nil
}

func convertChatToolsToResponses(raw json.RawMessage) ([]any, error) {
	var rawTools []json.RawMessage
	if err := json.Unmarshal(raw, &rawTools); err != nil {
		return nil, routing.Fail("invalid_request", "tools must be an array")
	}
	out := make([]any, 0, len(rawTools))
	for _, rt := range rawTools {
		tool, err := decodeRawObjectStrict(rt, "tool")
		if err != nil {
			return nil, err
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) != nil || typ != "function" {
			return nil, routing.Fail("unsupported_request", "only function tools can be converted to Responses; got: "+typ)
		}
		if err := checkAllowedKeys(tool, "tool", "type", "function"); err != nil {
			return nil, err
		}
		fn, err := decodeRawObjectStrict(tool["function"], "tool.function")
		if err != nil {
			return nil, err
		}
		if err := checkAllowedKeys(fn, "tool.function", "name", "description", "parameters", "strict"); err != nil {
			return nil, err
		}
		var name string
		if json.Unmarshal(fn["name"], &name) != nil || name == "" {
			return nil, routing.Fail("invalid_request", "tool.function.name is required")
		}
		// Critical r3 rule: Chat defaults to non-strict. Explicitly write
		// "strict": false when omitted so Responses does not default to strictifying.
		strict := false
		if rawStrict, ok := fn["strict"]; ok && !isRawNull(rawStrict) {
			if json.Unmarshal(rawStrict, &strict) != nil {
				return nil, routing.Fail("invalid_request", "tool.function.strict must be a boolean")
			}
		}
		item := map[string]any{
			"type":   "function",
			"name":   name,
			"strict": strict,
		}
		if d, ok := fn["description"]; ok && !isRawNull(d) {
			item["description"] = d
		}
		if p, ok := fn["parameters"]; ok && !isRawNull(p) {
			item["parameters"] = p
		}
		out = append(out, item)
	}
	return out, nil
}

func convertChatToolChoiceToResponses(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, routing.Fail("invalid_request", "tool_choice is empty")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, routing.Fail("invalid_request", "invalid tool_choice string")
		}
		switch s {
		case "auto", "none", "required":
			return s, nil
		default:
			return nil, routing.Fail("unsupported_request", "unsupported tool_choice value: "+s)
		}
	}
	obj, err := decodeRawObjectStrict(trimmed, "tool_choice")
	if err != nil {
		return nil, err
	}
	var typ string
	if json.Unmarshal(obj["type"], &typ) != nil || typ != "function" {
		return nil, routing.Fail("unsupported_request", "unsupported tool_choice type: "+typ)
	}
	if err := checkAllowedKeys(obj, "tool_choice", "type", "function"); err != nil {
		return nil, err
	}
	fn, err := decodeRawObjectStrict(obj["function"], "tool_choice.function")
	if err != nil {
		return nil, err
	}
	var name string
	if json.Unmarshal(fn["name"], &name) != nil || name == "" {
		return nil, routing.Fail("invalid_request", "tool_choice.function.name is required")
	}
	return map[string]any{"type": "function", "name": name}, nil
}

func convertChatResponseFormatToResponses(raw json.RawMessage) (any, error) {
	rf, err := decodeRawObjectStrict(raw, "response_format")
	if err != nil {
		return nil, err
	}
	var typ string
	if json.Unmarshal(rf["type"], &typ) != nil {
		return nil, routing.Fail("invalid_request", "response_format.type is required")
	}
	switch typ {
	case "text":
		if err := checkAllowedKeys(rf, "response_format", "type"); err != nil {
			return nil, err
		}
		return map[string]any{"type": "text"}, nil
	case "json_object":
		if err := checkAllowedKeys(rf, "response_format", "type"); err != nil {
			return nil, err
		}
		return map[string]any{"type": "json_object"}, nil
	case "json_schema":
		if err := checkAllowedKeys(rf, "response_format", "type", "json_schema"); err != nil {
			return nil, err
		}
		js, err := decodeRawObjectStrict(rf["json_schema"], "response_format.json_schema")
		if err != nil {
			return nil, err
		}
		if err := checkAllowedKeys(js, "json_schema", "name", "description", "schema", "strict"); err != nil {
			return nil, err
		}
		res := map[string]any{"type": "json_schema"}
		for _, k := range []string{"name", "description", "schema", "strict"} {
			if v, ok := js[k]; ok && !isRawNull(v) {
				res[k] = v
			}
		}
		return res, nil
	default:
		return nil, routing.Fail("unsupported_request", "unsupported response_format.type: "+typ)
	}
}

func convertToolResultContent(raw json.RawMessage, toResponses bool) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return "", nil
	}
	if trimmed[0] == '"' {
		return raw, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return nil, routing.Fail("invalid_request", "tool result content must be a string or array")
	}
	parts := make([]any, 0, len(rawParts))
	for _, rp := range rawParts {
		part, err := decodeRawObjectStrict(rp, "tool result block")
		if err != nil {
			return nil, err
		}
		var pt string
		if json.Unmarshal(part["type"], &pt) != nil {
			return nil, routing.Fail("invalid_request", "tool result block type is required")
		}
		switch pt {
		case "text", "input_text":
			if err := checkAllowedKeys(part, "tool result text block", "type", "text"); err != nil {
				return nil, err
			}
			targetType := "text"
			if toResponses {
				targetType = "input_text"
			}
			parts = append(parts, map[string]any{"type": targetType, "text": part["text"]})
		default:
			return nil, routing.Fail("unsupported_request", "unsupported tool result block type for cross-protocol conversion: "+pt)
		}
	}
	return parts, nil
}

func rejectRawChatExtraContent(raw json.RawMessage, field string) error {
	var env struct {
		Choices []struct {
			Message *struct {
				ExtraContent json.RawMessage `json:"extra_content"`
				ToolCalls    []struct {
					ExtraContent json.RawMessage `json:"extra_content"`
				} `json:"tool_calls"`
			} `json:"message"`
			Delta *struct {
				ExtraContent json.RawMessage `json:"extra_content"`
				ToolCalls    []struct {
					ExtraContent json.RawMessage `json:"extra_content"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil
	}
	for _, ch := range env.Choices {
		if ch.Message != nil {
			if len(ch.Message.ExtraContent) > 0 && !isRawNull(ch.Message.ExtraContent) {
				return routing.Fail("upstream_error", "upstream "+field+" extra_content / thought signature cannot be mapped to Responses")
			}
			for _, tc := range ch.Message.ToolCalls {
				if len(tc.ExtraContent) > 0 && !isRawNull(tc.ExtraContent) {
					return routing.Fail("upstream_error", "upstream tool_calls.extra_content / thought signature cannot be mapped to Responses")
				}
			}
		}
		if ch.Delta != nil {
			if len(ch.Delta.ExtraContent) > 0 && !isRawNull(ch.Delta.ExtraContent) {
				return routing.Fail("upstream_error", "upstream "+field+" extra_content / thought signature cannot be mapped to Responses")
			}
			for _, tc := range ch.Delta.ToolCalls {
				if len(tc.ExtraContent) > 0 && !isRawNull(tc.ExtraContent) {
					return routing.Fail("upstream_error", "upstream tool_calls.extra_content / thought signature cannot be mapped to Responses")
				}
			}
		}
	}
	return nil
}

func validateResponsesReasoningItem(encryptedContent string, summary []any, content []json.RawMessage) error {
	if encryptedContent != "" {
		return routing.Fail("upstream_error", "encrypted reasoning content cannot be converted to Chat Completions")
	}
	if len(summary) > 0 {
		return routing.Fail("upstream_error", "reasoning summary cannot be mapped to Chat reasoning_content")
	}
	if len(content) > 0 {
		return routing.Fail("upstream_error", "reasoning content cannot be mapped to Chat Completions")
	}
	return nil
}

// convertChatCompletionToResponses converts a non-streaming Chat Completions JSON
// response into a strict Responses API JSON response.
func convertChatCompletionToResponses(raw json.RawMessage, externalModel string) (json.RawMessage, error) {
	// Reject unmappable thought signatures / extra_content before typed decoding drops them.
	if err := rejectRawChatExtraContent(raw, "message"); err != nil {
		return nil, err
	}
	var resp struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
			Message      *struct {
				Role             string  `json:"role"`
				Content          *string `json:"content"`
				Refusal          *string `json:"refusal"`
				ReasoningContent *string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) != 1 || resp.Choices[0].Message == nil {
		return nil, nativeError(502)
	}
	choice := resp.Choices[0]
	msg := choice.Message
	if choice.FinishReason == nil {
		return nil, nativeError(502)
	}
	status := "completed"
	var incompleteDetails map[string]any
	switch *choice.FinishReason {
	case "stop", "tool_calls":
		status = "completed"
	case "length":
		status = "incomplete"
		incompleteDetails = map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incompleteDetails = map[string]any{"reason": "content_filter"}
	default:
		return nil, nativeError(502)
	}

	respID := resp.ID
	if !strings.HasPrefix(respID, "resp_") {
		if respID == "" {
			respID = "resp_unknown"
		} else {
			respID = "resp_" + respID
		}
	}

	output := make([]any, 0, 3)
	if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
		output = append(output, map[string]any{
			"id":     "rs_" + respID,
			"type":   "reasoning",
			"status": "completed",
			"summary": []any{
				map[string]any{
					"type": "summary_text",
					"text": *msg.ReasoningContent,
				},
			},
		})
	}
	var contentParts []any
	if msg.Content != nil && *msg.Content != "" {
		contentParts = append(contentParts, map[string]any{
			"type":        "output_text",
			"text":        *msg.Content,
			"annotations": []any{},
		})
	}
	if msg.Refusal != nil && *msg.Refusal != "" {
		contentParts = append(contentParts, map[string]any{
			"type":    "refusal",
			"refusal": *msg.Refusal,
		})
	}
	if len(contentParts) > 0 {
		output = append(output, map[string]any{
			"id":      "msg_" + respID,
			"type":    "message",
			"role":    "assistant",
			"status":  "completed",
			"content": contentParts,
		})
	}
	for _, tc := range msg.ToolCalls {
		if tc.ID == "" || tc.Function.Name == "" {
			return nil, nativeError(502)
		}
		output = append(output, map[string]any{
			"id":        "fc_" + tc.ID,
			"type":      "function_call",
			"call_id":   tc.ID,
			"name":      tc.Function.Name,
			"arguments": tc.Function.Arguments,
			"status":    "completed",
		})
	}

	out := map[string]any{
		"id":         respID,
		"object":     "response",
		"created_at": resp.Created,
		"model":      externalModel,
		"status":     status,
		"output":     output,
	}
	if incompleteDetails != nil {
		out["incomplete_details"] = incompleteDetails
	}
	if resp.Usage != nil {
		out["usage"] = map[string]any{
			"input_tokens":  resp.Usage.PromptTokens,
			"output_tokens": resp.Usage.CompletionTokens,
			"total_tokens":  resp.Usage.TotalTokens,
		}
	}
	return json.Marshal(out)
}

// convertResponsesToChatCompletion converts a non-streaming Responses API JSON
// response into a strict OpenAI Chat Completions routing.Completion.
func convertResponsesToChatCompletion(raw json.RawMessage, externalModel string) (routing.Completion, error) {
	if err := validateNonStreamResponses(raw); err != nil {
		return routing.Completion{}, err
	}
	var resp struct {
		ID                string `json:"id"`
		CreatedAt         int64  `json:"created_at"`
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output []struct {
			ID               string            `json:"id"`
			Type             string            `json:"type"`
			CallID           string            `json:"call_id"`
			Name             string            `json:"name"`
			Arguments        string            `json:"arguments"`
			EncryptedContent string            `json:"encrypted_content"`
			Summary          []any             `json:"summary"`
			RawContent       []json.RawMessage `json:"content"`
		} `json:"output"`
		Usage *struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
			TotalTokens  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return routing.Completion{}, nativeError(502)
	}

	var textBuf strings.Builder
	var refusalBuf strings.Builder
	var toolCalls []routing.ToolCall
	for _, item := range resp.Output {
		switch item.Type {
		case "message":
			for _, rawPart := range item.RawContent {
				var part struct {
					Type    string `json:"type"`
					Text    string `json:"text"`
					Refusal string `json:"refusal"`
				}
				if json.Unmarshal(rawPart, &part) != nil {
					return routing.Completion{}, nativeError(502)
				}
				switch part.Type {
				case "output_text":
					textBuf.WriteString(part.Text)
				case "refusal":
					refusalBuf.WriteString(part.Refusal)
				default:
					return routing.Completion{}, routing.Fail("upstream_error", "unsupported Responses output content type: "+part.Type)
				}
			}
		case "function_call":
			if item.CallID == "" || item.Name == "" {
				return routing.Completion{}, nativeError(502)
			}
			// Chat tool_calls[].id MUST use call_id, never item.id.
			toolCalls = append(toolCalls, routing.ToolCall{
				ID:   item.CallID,
				Type: "function",
				Function: routing.CallFunction{
					Name:      item.Name,
					Arguments: item.Arguments,
				},
			})
		case "reasoning":
			if err := validateResponsesReasoningItem(item.EncryptedContent, item.Summary, item.RawContent); err != nil {
				return routing.Completion{}, err
			}
		default:
			return routing.Completion{}, routing.Fail("upstream_error", "unsupported Responses output item type: "+item.Type)
		}
	}

	msg := &routing.Message{
		Role:      "assistant",
		ToolCalls: toolCalls,
	}
	if textBuf.Len() > 0 || (len(toolCalls) == 0 && refusalBuf.Len() == 0) {
		encoded, _ := json.Marshal(textBuf.String())
		msg.Content = encoded
	}
	if refusalBuf.Len() > 0 {
		s := refusalBuf.String()
		msg.Refusal = &s
	}

	finish := "stop"
	switch resp.Status {
	case "incomplete":
		if resp.IncompleteDetails != nil && resp.IncompleteDetails.Reason == "content_filter" {
			finish = "content_filter"
		} else {
			finish = "length"
		}
	case "completed":
		if len(toolCalls) > 0 {
			finish = "tool_calls"
		}
	}

	out := routing.Completion{
		ID:      resp.ID,
		Created: resp.CreatedAt,
		Choices: []routing.Choice{{
			Index:        0,
			Message:      msg,
			FinishReason: &finish,
		}},
	}
	if resp.Usage != nil {
		out.Usage = &routing.Usage{
			InputTokens:  resp.Usage.InputTokens,
			OutputTokens: resp.Usage.OutputTokens,
			TotalTokens:  resp.Usage.TotalTokens,
		}
	}
	_ = externalModel
	return out, nil
}
