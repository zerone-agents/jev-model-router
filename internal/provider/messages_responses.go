package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/url"
	"strings"

	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// buildResponsesBodyFromMessages converts a validated Anthropic Messages request
// into a strict lossless OpenAI Responses API request body.
// Outbound requests always force "store": false and explicit "strict": false
// when strict is omitted (never downgrading an explicit strict: true).
func buildResponsesBodyFromMessages(target routing.Target, p *PreparedMessages) (json.RawMessage, error) {
	fields, err := decodeRawObjectStrict(p.body, "Messages body")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(fields, "Messages",
		"model", "max_tokens", "messages", "system",
		"tools", "tool_choice", "temperature", "top_p",
		"metadata", "stream",
	); err != nil {
		return nil, err
	}

	out := map[string]any{
		"model": target.Model.UpstreamName,
		"store": false,
	}

	if rawStream, ok := fields["stream"]; ok && !isRawNull(rawStream) {
		var stream bool
		if json.Unmarshal(rawStream, &stream) != nil {
			return nil, routing.Fail("invalid_request", "stream must be a boolean")
		}
		if stream {
			out["stream"] = true
		}
	}

	if rawMax, ok := fields["max_tokens"]; ok && !isRawNull(rawMax) {
		maxVal, err := parseStrictPositiveInt64(rawMax, "max_tokens")
		if err != nil {
			return nil, err
		}
		out["max_output_tokens"] = maxVal
	}

	if rawTemp, ok := fields["temperature"]; ok && !isRawNull(rawTemp) {
		out["temperature"] = rawTemp
	}
	if rawTopP, ok := fields["top_p"]; ok && !isRawNull(rawTopP) {
		out["top_p"] = rawTopP
	}

	if rawMeta, ok := fields["metadata"]; ok && !isRawNull(rawMeta) {
		metaObj, err := decodeRawObjectStrict(rawMeta, "metadata")
		if err != nil {
			return nil, err
		}
		if err := checkAllowedKeys(metaObj, "metadata", "user_id"); err != nil {
			return nil, err
		}
		if rawUID, ok := metaObj["user_id"]; ok && !isRawNull(rawUID) {
			var uid string
			if json.Unmarshal(rawUID, &uid) != nil {
				return nil, routing.Fail("invalid_request", "metadata.user_id must be a string")
			}
			if uid != "" {
				out["user"] = uid
			}
		}
	}

	if rawSys, ok := fields["system"]; ok && !isRawNull(rawSys) {
		inst, err := convertMessagesSystemToResponses(rawSys)
		if err != nil {
			return nil, err
		}
		if inst != "" {
			out["instructions"] = inst
		}
	}

	inputItems, hasImages, err := convertMessagesHistoryToResponses(fields["messages"])
	if err != nil {
		return nil, err
	}
	out["input"] = inputItems

	hasTools := false
	if rawTools, ok := fields["tools"]; ok && !isRawNull(rawTools) {
		tools, err := convertMessagesToolsToResponses(rawTools)
		if err != nil {
			return nil, err
		}
		if len(tools) > 0 {
			out["tools"] = tools
			hasTools = true
		}
	}

	if rawChoice, ok := fields["tool_choice"]; ok && !isRawNull(rawChoice) {
		choice, disableParallel, err := convertMessagesToolChoiceToResponses(rawChoice)
		if err != nil {
			return nil, err
		}
		if choice != nil {
			out["tool_choice"] = choice
		}
		if disableParallel {
			out["parallel_tool_calls"] = false
		}
	}

	if hasImages && !target.Model.Capabilities.Images {
		return nil, routing.Fail("unsupported_request", "model does not support images")
	}
	if hasTools && !target.Model.Capabilities.Tools {
		return nil, routing.Fail("unsupported_request", "model does not support tools")
	}

	return json.Marshal(out)
}

func convertMessagesSystemToResponses(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return "", routing.Fail("invalid_request", "system must be a string or block array")
		}
		return s, nil
	}
	var blocks []json.RawMessage
	if json.Unmarshal(trimmed, &blocks) != nil {
		return "", routing.Fail("invalid_request", "system must be a string or block array")
	}
	var b strings.Builder
	for _, rb := range blocks {
		obj, err := decodeRawObjectStrict(rb, "system block")
		if err != nil {
			return "", err
		}
		if err := checkAllowedKeys(obj, "system block", "type", "text"); err != nil {
			return "", err
		}
		var typ string
		if json.Unmarshal(obj["type"], &typ) != nil || typ != "text" {
			return "", routing.Fail("unsupported_request", "system only supports plain text blocks for openai_responses upstream")
		}
		var text string
		if json.Unmarshal(obj["text"], &text) != nil {
			return "", routing.Fail("invalid_request", "system text block must have a string text field")
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

func convertMessagesImageBlockToResponses(block map[string]json.RawMessage) (map[string]any, error) {
	if err := checkAllowedKeys(block, "image block", "type", "source"); err != nil {
		return nil, err
	}
	srcObj, err := decodeRawObjectStrict(block["source"], "image.source")
	if err != nil {
		return nil, err
	}
	var srcType string
	if json.Unmarshal(srcObj["type"], &srcType) != nil {
		return nil, routing.Fail("invalid_request", "image.source.type must be a string")
	}
	switch srcType {
	case "url":
		if err := checkAllowedKeys(srcObj, "image.source", "type", "url"); err != nil {
			return nil, err
		}
		var rawURL string
		if json.Unmarshal(srcObj["url"], &rawURL) != nil || strings.TrimSpace(rawURL) == "" {
			return nil, routing.Fail("invalid_request", "image.source.url must be a non-empty string")
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return nil, routing.Fail("unsupported_request", "openai_responses upstream only accepts https:// or inline base64 images")
		}
		return map[string]any{"type": "input_image", "image_url": rawURL}, nil
	case "base64":
		if err := checkAllowedKeys(srcObj, "image.source", "type", "media_type", "data"); err != nil {
			return nil, err
		}
		var mediaType, data string
		if json.Unmarshal(srcObj["media_type"], &mediaType) != nil || json.Unmarshal(srcObj["data"], &data) != nil {
			return nil, routing.Fail("invalid_request", "image.source base64 requires media_type and data strings")
		}
		switch mediaType {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
		default:
			return nil, routing.Fail("unsupported_request", "unsupported image media type: "+mediaType)
		}
		if data == "" {
			return nil, routing.Fail("invalid_request", "image.source.data must be non-empty")
		}
		if _, err := base64.StdEncoding.DecodeString(data); err != nil {
			return nil, routing.Fail("invalid_request", "image.source.data is not valid base64")
		}
		return map[string]any{"type": "input_image", "image_url": "data:" + mediaType + ";base64," + data}, nil
	default:
		return nil, routing.Fail("unsupported_request", "unsupported image source type: "+srcType)
	}
}

func convertMessagesHistoryToResponses(raw json.RawMessage) ([]any, bool, error) {
	var rawMsgs []json.RawMessage
	if json.Unmarshal(raw, &rawMsgs) != nil || len(rawMsgs) == 0 {
		return nil, false, routing.Fail("invalid_request", "messages must be a non-empty array")
	}

	var items []any
	hasImages := false
	callsSeen := map[string]bool{}
	outputsSeen := map[string]bool{}
	var callOrder []string

	for _, rm := range rawMsgs {
		msg, err := decodeRawObjectStrict(rm, "message")
		if err != nil {
			return nil, false, err
		}
		if err := checkAllowedKeys(msg, "message", "role", "content"); err != nil {
			return nil, false, err
		}
		var role string
		if json.Unmarshal(msg["role"], &role) != nil || (role != "user" && role != "assistant") {
			return nil, false, routing.Fail("unsupported_request", "unsupported message role for openai_responses: "+role)
		}
		contentRaw := bytes.TrimSpace(msg["content"])
		if len(contentRaw) == 0 || isRawNull(contentRaw) {
			return nil, false, routing.Fail("invalid_request", "message content is required")
		}
		if contentRaw[0] == '"' {
			var s string
			if json.Unmarshal(contentRaw, &s) != nil {
				return nil, false, routing.Fail("invalid_request", "message content string is invalid")
			}
			partType := "input_text"
			if role == "assistant" {
				partType = "output_text"
			}
			items = append(items, map[string]any{
				"role":    role,
				"content": []any{map[string]any{"type": partType, "text": s}},
			})
			continue
		}
		var rawBlocks []json.RawMessage
		if json.Unmarshal(contentRaw, &rawBlocks) != nil {
			return nil, false, routing.Fail("invalid_request", "message content must be a string or array")
		}

		var pendingParts []any
		flushMessage := func() {
			if len(pendingParts) == 0 {
				return
			}
			items = append(items, map[string]any{
				"role":    role,
				"content": pendingParts,
			})
			pendingParts = nil
		}

		for _, rb := range rawBlocks {
			block, err := decodeRawObjectStrict(rb, "content block")
			if err != nil {
				return nil, false, err
			}
			var typ string
			if json.Unmarshal(block["type"], &typ) != nil {
				return nil, false, routing.Fail("invalid_request", "content block type must be a string")
			}
			switch typ {
			case "text":
				if err := checkAllowedKeys(block, "text block", "type", "text"); err != nil {
					return nil, false, err
				}
				var text string
				if json.Unmarshal(block["text"], &text) != nil {
					return nil, false, routing.Fail("invalid_request", "text block must have a string text field")
				}
				partType := "input_text"
				if role == "assistant" {
					partType = "output_text"
				}
				pendingParts = append(pendingParts, map[string]any{"type": partType, "text": text})

			case "image":
				if role != "user" {
					return nil, false, routing.Fail("unsupported_request", "image blocks are only supported in user messages")
				}
				imgPart, err := convertMessagesImageBlockToResponses(block)
				if err != nil {
					return nil, false, err
				}
				hasImages = true
				pendingParts = append(pendingParts, imgPart)

			case "tool_use":
				if role != "assistant" {
					return nil, false, routing.Fail("unsupported_request", "tool_use blocks require assistant role")
				}
				if err := checkAllowedKeys(block, "tool_use block", "type", "id", "name", "input"); err != nil {
					return nil, false, err
				}
				var id, name string
				if json.Unmarshal(block["id"], &id) != nil || strings.TrimSpace(id) == "" {
					return nil, false, routing.Fail("unsupported_request", "tool_use.id is required")
				}
				if callsSeen[id] {
					return nil, false, routing.Fail("unsupported_request", "duplicate tool_use id: "+id)
				}
				if json.Unmarshal(block["name"], &name) != nil || strings.TrimSpace(name) == "" {
					return nil, false, routing.Fail("unsupported_request", "tool_use.name is required")
				}
				compactInput, err := parseStrictJSONObjectRaw(block["input"], "tool_use.input")
				if err != nil {
					return nil, false, err
				}
				flushMessage()
				callsSeen[id] = true
				callOrder = append(callOrder, id)
				items = append(items, map[string]any{
					"type":      "function_call",
					"call_id":   id,
					"name":      name,
					"arguments": string(compactInput),
				})

			case "tool_result":
				if role != "user" {
					return nil, false, routing.Fail("unsupported_request", "tool_result blocks require user role")
				}
				if err := checkAllowedKeys(block, "tool_result block", "type", "tool_use_id", "content", "is_error"); err != nil {
					return nil, false, err
				}
				if rawIsErr, ok := block["is_error"]; ok && !isRawNull(rawIsErr) {
					var isErr bool
					if json.Unmarshal(rawIsErr, &isErr) != nil {
						return nil, false, routing.Fail("invalid_request", "tool_result.is_error must be a boolean")
					}
					if isErr {
						return nil, false, routing.Fail("unsupported_request", "tool_result is_error: true cannot be preserved on openai_responses upstream")
					}
				}
				var toolUseID string
				if json.Unmarshal(block["tool_use_id"], &toolUseID) != nil || strings.TrimSpace(toolUseID) == "" {
					return nil, false, routing.Fail("unsupported_request", "tool_result.tool_use_id is required")
				}
				if !callsSeen[toolUseID] {
					return nil, false, routing.Fail("unsupported_request", "orphan tool_result tool_use_id: "+toolUseID)
				}
				if outputsSeen[toolUseID] {
					return nil, false, routing.Fail("unsupported_request", "duplicate tool_result tool_use_id: "+toolUseID)
				}
				rawOut, hasOut := block["content"]
				if !hasOut || isRawNull(rawOut) {
					return nil, false, routing.Fail("unsupported_request", "tool_result.content is required")
				}
				convertedOut, imgInOut, err := convertMessagesToolResultToResponses(rawOut)
				if err != nil {
					return nil, false, err
				}
				if imgInOut {
					hasImages = true
				}
				flushMessage()
				outputsSeen[toolUseID] = true
				items = append(items, map[string]any{
					"type":    "function_call_output",
					"call_id": toolUseID,
					"output":  convertedOut,
				})

			default:
				return nil, false, routing.Fail("unsupported_request", "unsupported content block type for openai_responses: "+typ)
			}
		}
		flushMessage()
	}

	for _, id := range callOrder {
		if !outputsSeen[id] {
			return nil, false, routing.Fail("unsupported_request", "unpaired tool_use id: "+id)
		}
	}

	return items, hasImages, nil
}

func convertMessagesToolResultToResponses(raw json.RawMessage) (any, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return nil, false, routing.Fail("unsupported_request", "tool_result.content is required")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, false, routing.Fail("invalid_request", "tool_result.content string is invalid")
		}
		return s, false, nil
	}
	if trimmed[0] == '[' {
		var rawBlocks []json.RawMessage
		if json.Unmarshal(trimmed, &rawBlocks) != nil {
			return nil, false, routing.Fail("invalid_request", "tool_result.content array is invalid")
		}
		parts := make([]any, 0, len(rawBlocks))
		hasImages := false
		for _, rb := range rawBlocks {
			block, err := decodeRawObjectStrict(rb, "tool_result content block")
			if err != nil {
				return nil, false, err
			}
			var typ string
			if json.Unmarshal(block["type"], &typ) != nil {
				return nil, false, routing.Fail("invalid_request", "tool_result content block type must be a string")
			}
			switch typ {
			case "text":
				if err := checkAllowedKeys(block, "tool_result text block", "type", "text"); err != nil {
					return nil, false, err
				}
				var text string
				if json.Unmarshal(block["text"], &text) != nil {
					return nil, false, routing.Fail("invalid_request", "tool_result text block must have a string text field")
				}
				parts = append(parts, map[string]any{"type": "input_text", "text": text})
			case "image":
				imgPart, err := convertMessagesImageBlockToResponses(block)
				if err != nil {
					return nil, false, err
				}
				hasImages = true
				parts = append(parts, imgPart)
			default:
				return nil, false, routing.Fail("unsupported_request", "unsupported tool_result content block type: "+typ)
			}
		}
		return parts, hasImages, nil
	}
	return nil, false, routing.Fail("unsupported_request", "tool_result.content must be a string or block array")
}

func convertMessagesToolsToResponses(raw json.RawMessage) ([]any, error) {
	var rawTools []json.RawMessage
	if json.Unmarshal(raw, &rawTools) != nil {
		return nil, routing.Fail("invalid_request", "tools must be an array")
	}
	out := make([]any, 0, len(rawTools))
	seen := map[string]bool{}
	for _, rt := range rawTools {
		tool, err := decodeRawObjectStrict(rt, "tool")
		if err != nil {
			return nil, err
		}
		if err := checkAllowedKeys(tool, "tool", "type", "name", "description", "input_schema", "strict"); err != nil {
			return nil, err
		}
		if rawType, ok := tool["type"]; ok && !isRawNull(rawType) {
			var typ string
			if json.Unmarshal(rawType, &typ) != nil || typ != "custom" {
				return nil, routing.Fail("unsupported_request", "only ordinary client tools are supported for openai_responses upstream")
			}
		}
		var name string
		if json.Unmarshal(tool["name"], &name) != nil || strings.TrimSpace(name) == "" {
			return nil, routing.Fail("invalid_request", "tool.name is required")
		}
		if seen[name] {
			return nil, routing.Fail("unsupported_request", "duplicate tool name: "+name)
		}
		seen[name] = true

		// Explicitly emit "strict": false when omitted; never downgrade explicit true.
		strict := false
		if rawStrict, ok := tool["strict"]; ok && !isRawNull(rawStrict) {
			if json.Unmarshal(rawStrict, &strict) != nil {
				return nil, routing.Fail("invalid_request", "tool.strict must be a boolean")
			}
		}
		entry := map[string]any{
			"type":   "function",
			"name":   name,
			"strict": strict,
		}
		if d, ok := tool["description"]; ok && !isRawNull(d) {
			entry["description"] = d
		}
		if schema, ok := tool["input_schema"]; ok && !isRawNull(schema) {
			schemaObj, err := parseStrictJSONObjectRaw(schema, "tool.input_schema")
			if err != nil {
				return nil, err
			}
			entry["parameters"] = schemaObj
		} else {
			entry["parameters"] = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, entry)
	}
	return out, nil
}

func convertMessagesToolChoiceToResponses(raw json.RawMessage) (any, bool, error) {
	obj, err := decodeRawObjectStrict(raw, "tool_choice")
	if err != nil {
		return nil, false, err
	}
	if err := checkAllowedKeys(obj, "tool_choice", "type", "name", "disable_parallel_tool_use"); err != nil {
		return nil, false, err
	}
	var typ string
	if json.Unmarshal(obj["type"], &typ) != nil {
		return nil, false, routing.Fail("invalid_request", "tool_choice.type must be a string")
	}
	disableParallel := false
	if rawDP, ok := obj["disable_parallel_tool_use"]; ok && !isRawNull(rawDP) {
		if json.Unmarshal(rawDP, &disableParallel) != nil {
			return nil, false, routing.Fail("invalid_request", "tool_choice.disable_parallel_tool_use must be a boolean")
		}
	}
	var choice any
	switch typ {
	case "auto":
		choice = "auto"
	case "none":
		if disableParallel {
			return nil, false, routing.Fail("unsupported_request", "disable_parallel_tool_use conflicts with tool_choice: none")
		}
		choice = "none"
	case "any":
		choice = "required"
	case "tool":
		var name string
		if json.Unmarshal(obj["name"], &name) != nil || strings.TrimSpace(name) == "" {
			return nil, false, routing.Fail("invalid_request", "tool_choice.name is required")
		}
		choice = map[string]any{"type": "function", "name": name}
	default:
		return nil, false, routing.Fail("unsupported_request", "unsupported tool_choice type: "+typ)
	}
	return choice, disableParallel, nil
}

type responsesToMessagesUsage struct {
	inputTokens      int64
	hasInput         bool
	cachedTokens     int64
	hasCached        bool
	outputTokens     int64
	hasOutput        bool
	startPlaceholder bool
	invalid          bool
}

func isZeroResponsesStartUsage(rawFields map[string]json.RawMessage) bool {
	if rawFields == nil {
		return false
	}
	rawIn, okIn := rawFields["input_tokens"]
	rawOut, okOut := rawFields["output_tokens"]
	if !okIn || !okOut || !isJSONZeroInt(rawIn) || !isJSONZeroInt(rawOut) {
		return false
	}
	for k, v := range rawFields {
		switch k {
		case "input_tokens", "output_tokens", "total_tokens":
			if !isJSONZeroInt(v) {
				return false
			}
		case "input_tokens_details":
			if isRawNull(v) {
				return false
			}
			var df map[string]json.RawMessage
			if json.Unmarshal(v, &df) != nil || df == nil {
				return false
			}
			for dk, dv := range df {
				if dk != "cached_tokens" || !isJSONZeroInt(dv) {
					return false
				}
			}
		case "output_tokens_details":
			if isRawNull(v) {
				return false
			}
			var df map[string]json.RawMessage
			if json.Unmarshal(v, &df) != nil || df == nil {
				return false
			}
			for _, dv := range df {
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

func (u *responsesToMessagesUsage) apply(raw json.RawMessage) error {
	return u.applyWithMode(raw, false)
}

func (u *responsesToMessagesUsage) applyStart(raw json.RawMessage) error {
	return u.applyWithMode(raw, true)
}

func (u *responsesToMessagesUsage) applyWithMode(raw json.RawMessage, isStart bool) error {
	if len(raw) == 0 {
		return nil
	}
	if isRawNull(raw) {
		u.invalid = true
		return nativeError(502)
	}
	if err := jsoncheck.RejectDuplicateKeys(raw); err != nil {
		u.invalid = true
		return nativeError(502)
	}
	var rawFields map[string]json.RawMessage
	if json.Unmarshal(raw, &rawFields) != nil || rawFields == nil {
		u.invalid = true
		return nativeError(502)
	}
	for _, k := range []string{"input_tokens", "output_tokens", "input_tokens_details"} {
		if v, ok := rawFields[k]; ok && isRawNull(v) {
			u.invalid = true
			return nativeError(502)
		}
	}
	if rawDetails, ok := rawFields["input_tokens_details"]; ok {
		var dFields map[string]json.RawMessage
		if json.Unmarshal(rawDetails, &dFields) != nil || dFields == nil {
			u.invalid = true
			return nativeError(502)
		}
		if v, ok := dFields["cached_tokens"]; ok && isRawNull(v) {
			u.invalid = true
			return nativeError(502)
		}
	}
	var parsed struct {
		InputTokens  *int64 `json:"input_tokens"`
		OutputTokens *int64 `json:"output_tokens"`
		Details      *struct {
			CachedTokens *int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		u.invalid = true
		return nativeError(502)
	}
	if isStart {
		u.startPlaceholder = isZeroResponsesStartUsage(rawFields)
	} else if u.startPlaceholder && (parsed.InputTokens != nil || (parsed.Details != nil && parsed.Details.CachedTokens != nil)) {
		if parsed.InputTokens != nil {
			u.hasInput = false
		}
		if parsed.Details != nil && parsed.Details.CachedTokens != nil {
			u.hasCached = false
		}
		u.startPlaceholder = false
	}
	if parsed.InputTokens != nil {
		if *parsed.InputTokens < 0 || (u.hasInput && *parsed.InputTokens != u.inputTokens) {
			u.invalid = true
			return nativeError(502)
		}
		u.inputTokens = *parsed.InputTokens
		u.hasInput = true
	}
	if parsed.Details != nil && parsed.Details.CachedTokens != nil {
		if *parsed.Details.CachedTokens < 0 || (u.hasCached && *parsed.Details.CachedTokens != u.cachedTokens) {
			u.invalid = true
			return nativeError(502)
		}
		u.cachedTokens = *parsed.Details.CachedTokens
		u.hasCached = true
	}
	if parsed.OutputTokens != nil {
		if *parsed.OutputTokens < 0 || (u.hasOutput && *parsed.OutputTokens < u.outputTokens) {
			u.invalid = true
			return nativeError(502)
		}
		u.outputTokens = *parsed.OutputTokens
		u.hasOutput = true
	}
	if u.hasInput && u.hasCached && u.cachedTokens > u.inputTokens {
		u.invalid = true
		return nativeError(502)
	}
	return nil
}

func (u *responsesToMessagesUsage) build() (map[string]any, error) {
	if u.invalid || !u.hasInput || !u.hasOutput {
		return nil, nativeError(502)
	}
	if u.cachedTokens > u.inputTokens {
		return nil, nativeError(502)
	}
	if u.outputTokens > math.MaxInt64-u.inputTokens {
		return nil, nativeError(502)
	}
	out := map[string]any{
		"input_tokens":  u.inputTokens - u.cachedTokens,
		"output_tokens": u.outputTokens,
	}
	if u.hasCached {
		out["cache_read_input_tokens"] = u.cachedTokens
	}
	return out, nil
}

func mapResponsesStatusToAnthropicStop(status, incompleteReason string, toolCount int) (string, error) {
	switch status {
	case "completed":
		if toolCount > 0 {
			return "tool_use", nil
		}
		return "end_turn", nil
	case "incomplete":
		switch incompleteReason {
		case "max_output_tokens":
			return "max_tokens", nil
		case "content_filter":
			return "refusal", nil
		default:
			return "", nativeError(502)
		}
	default:
		return "", nativeError(502)
	}
}

func convertResponsesToMessages(raw json.RawMessage, externalModel string) (json.RawMessage, error) {
	if jsoncheck.RejectDuplicateKeys(raw) != nil {
		return nil, nativeError(502)
	}
	var env struct {
		ID                string          `json:"id"`
		Object            string          `json:"object"`
		Status            string          `json:"status"`
		Output            json.RawMessage `json:"output"`
		Error             json.RawMessage `json:"error"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Object != "response" || strings.TrimSpace(env.ID) == "" {
		return nil, nativeError(502)
	}
	if len(env.Error) > 0 && !isRawNull(env.Error) {
		return nil, nativeError(502)
	}
	var rawItems []json.RawMessage
	if len(env.Output) == 0 || isRawNull(env.Output) || json.Unmarshal(env.Output, &rawItems) != nil {
		return nil, nativeError(502)
	}

	var content []any
	toolCount := 0
	seenCallIDs := map[string]bool{}

	for _, ri := range rawItems {
		var item struct {
			Type             string            `json:"type"`
			Role             string            `json:"role"`
			CallID           string            `json:"call_id"`
			Name             string            `json:"name"`
			Arguments        *string           `json:"arguments"`
			EncryptedContent string            `json:"encrypted_content"`
			Summary          []json.RawMessage `json:"summary"`
			Content          []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(ri, &item) != nil {
			return nil, nativeError(502)
		}
		switch item.Type {
		case "message":
			for _, rc := range item.Content {
				var part struct {
					Type string  `json:"type"`
					Text *string `json:"text"`
				}
				if json.Unmarshal(rc, &part) != nil {
					return nil, nativeError(502)
				}
				switch part.Type {
				case "output_text":
					if part.Text == nil {
						return nil, nativeError(502)
					}
					content = append(content, map[string]any{"type": "text", "text": *part.Text})
				case "refusal":
					// Anthropic Messages has no lossless refusal content block.
					return nil, nativeError(502)
				default:
					return nil, nativeError(502)
				}
			}

		case "function_call":
			if strings.TrimSpace(item.CallID) == "" || strings.TrimSpace(item.Name) == "" || item.Arguments == nil || seenCallIDs[item.CallID] {
				return nil, nativeError(502)
			}
			compactArgs, err := parseStrictJSONObjectRaw([]byte(*item.Arguments), "function_call.arguments")
			if err != nil {
				return nil, nativeError(502)
			}
			seenCallIDs[item.CallID] = true
			toolCount++
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    item.CallID,
				"name":  item.Name,
				"input": compactArgs,
			})

		default:
			// Reject reasoning (encrypted_content/summary/content), built-in tool outputs, unknown items.
			return nil, nativeError(502)
		}
	}

	incompleteReason := ""
	if env.IncompleteDetails != nil {
		incompleteReason = env.IncompleteDetails.Reason
	}
	stopReason, err := mapResponsesStatusToAnthropicStop(env.Status, incompleteReason, toolCount)
	if err != nil {
		return nil, err
	}
	if len(content) == 0 {
		return nil, nativeError(502)
	}

	resp := map[string]any{
		"id":            env.ID,
		"type":          "message",
		"role":          "assistant",
		"model":         externalModel,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
	}
	if len(env.Usage) > 0 {
		var u responsesToMessagesUsage
		if err := u.apply(env.Usage); err != nil {
			return nil, err
		}
		builtUsage, err := u.build()
		if err != nil {
			return nil, err
		}
		resp["usage"] = builtUsage
	} else {
		resp["usage"] = map[string]any{"input_tokens": int64(0), "output_tokens": int64(0)}
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		return nil, nativeError(502)
	}
	return encoded, nil
}
