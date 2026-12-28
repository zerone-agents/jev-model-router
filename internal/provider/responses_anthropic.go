package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const defaultResponsesAnthropicMaxTokens int64 = 4096

// buildAnthropicBodyFromResponses converts a validated Responses API request
// into a strict lossless Anthropic Messages API request body.
// Any field or combination that cannot be represented losslessly fails with
// 422 unsupported_request (or 400 invalid_request for malformed JSON/types).
func buildAnthropicBodyFromResponses(target routing.Target, p *PreparedResponses) (json.RawMessage, error) {
	fields, err := decodeRawObjectStrict(p.body, "Responses body")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(fields, "Responses",
		"model", "instructions", "input", "tools", "tool_choice",
		"parallel_tool_calls", "text", "temperature", "top_p",
		"max_output_tokens", "store", "stream", "metadata", "user",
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
		}
	}

	// Default max_tokens locked to 4096 (aligned with PreparedResponses planning reserve).
	if rawMax, ok := fields["max_output_tokens"]; ok && !isRawNull(rawMax) {
		maxVal, err := parseStrictPositiveInt64(rawMax, "max_output_tokens")
		if err != nil {
			return nil, err
		}
		out["max_tokens"] = maxVal
	} else {
		out["max_tokens"] = defaultResponsesAnthropicMaxTokens
	}

	if rawTemp, ok := fields["temperature"]; ok && !isRawNull(rawTemp) {
		if err := checkStrictJSONNumberRange(rawTemp, "temperature", 0, 1); err != nil {
			return nil, err
		}
		out["temperature"] = rawTemp
	}
	if rawTopP, ok := fields["top_p"]; ok && !isRawNull(rawTopP) {
		if err := checkStrictJSONNumberNumberRange(rawTopP, "top_p", 0, 1); err != nil {
			return nil, err
		}
		out["top_p"] = rawTopP
	}

	if rawText, ok := fields["text"]; ok && !isRawNull(rawText) {
		if err := validateResponsesTextFormatForAnthropic(rawText); err != nil {
			return nil, err
		}
	}

	if rawMeta, ok := fields["metadata"]; ok && !isRawNull(rawMeta) {
		metaObj, err := decodeRawObjectStrict(rawMeta, "metadata")
		if err != nil {
			return nil, err
		}
		if len(metaObj) > 0 {
			return nil, routing.Fail("unsupported_request", "metadata keys cannot be preserved on Anthropic upstream")
		}
	}
	if rawUser, ok := fields["user"]; ok && !isRawNull(rawUser) {
		var user string
		if json.Unmarshal(rawUser, &user) != nil {
			return nil, routing.Fail("invalid_request", "user must be a string")
		}
		if user != "" {
			out["metadata"] = map[string]any{"user_id": user}
		}
	}

	var systemParts []string
	hasSystem := false
	hasDeveloper := false
	if rawInst, ok := fields["instructions"]; ok && !isRawNull(rawInst) {
		var inst string
		if json.Unmarshal(rawInst, &inst) != nil {
			return nil, routing.Fail("invalid_request", "instructions must be a string")
		}
		if inst != "" {
			hasSystem = true
			systemParts = append(systemParts, inst)
		}
	}

	messages, inputSystems, inputHasSystem, inputHasDeveloper, err := convertResponsesInputToAnthropic(fields["input"])
	if err != nil {
		return nil, err
	}
	if inputHasSystem {
		hasSystem = true
	}
	if inputHasDeveloper {
		hasDeveloper = true
	}
	if hasSystem && hasDeveloper {
		return nil, routing.Fail("unsupported_request", "cannot preserve distinct developer and system priority on Anthropic upstream")
	}
	systemParts = append(systemParts, inputSystems...)
	if len(systemParts) > 0 {
		out["system"] = strings.Join(systemParts, "\n\n")
	}
	if len(messages) == 0 {
		return nil, routing.Fail("unsupported_request", "Anthropic upstream requires at least one user or assistant message")
	}
	out["messages"] = messages

	if rawTools, ok := fields["tools"]; ok && !isRawNull(rawTools) {
		tools, err := convertResponsesToolsToAnthropic(rawTools)
		if err != nil {
			return nil, err
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}

	var toolChoice map[string]any
	if rawChoice, ok := fields["tool_choice"]; ok && !isRawNull(rawChoice) {
		tc, err := convertResponsesToolChoiceToAnthropic(rawChoice)
		if err != nil {
			return nil, err
		}
		toolChoice = tc
	}

	if rawParallel, ok := fields["parallel_tool_calls"]; ok && !isRawNull(rawParallel) {
		var parallel bool
		if json.Unmarshal(rawParallel, &parallel) != nil {
			return nil, routing.Fail("invalid_request", "parallel_tool_calls must be a boolean")
		}
		if !parallel {
			if toolChoice != nil && toolChoice["type"] == "none" {
				return nil, routing.Fail("unsupported_request", "parallel_tool_calls: false conflicts with tool_choice: none")
			}
			if toolChoice == nil {
				toolChoice = map[string]any{"type": "auto"}
			}
			toolChoice["disable_parallel_tool_use"] = true
		}
	}
	if toolChoice != nil {
		out["tool_choice"] = toolChoice
	}

	return json.Marshal(out)
}

func parseStrictPositiveInt64(raw json.RawMessage, field string) (int64, error) {
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&num) != nil {
		return 0, routing.Fail("invalid_request", field+" must be a positive integer")
	}
	rat, ok := new(big.Rat).SetString(string(num))
	if !ok || !rat.IsInt() || rat.Sign() <= 0 || !rat.Num().IsInt64() {
		return 0, routing.Fail("invalid_request", field+" must be a positive integer")
	}
	return rat.Num().Int64(), nil
}

func checkStrictJSONNumberRange(raw json.RawMessage, field string, minVal, maxVal int64) error {
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&num) != nil {
		return routing.Fail("invalid_request", field+" must be a number")
	}
	rat, ok := new(big.Rat).SetString(string(num))
	if !ok {
		return routing.Fail("invalid_request", field+" must be a valid number")
	}
	if rat.Cmp(big.NewRat(minVal, 1)) < 0 || rat.Cmp(big.NewRat(maxVal, 1)) > 0 {
		return routing.Fail("unsupported_request", field+" is out of range for Anthropic upstream")
	}
	return nil
}

func checkStrictJSONNumberNumberRange(raw json.RawMessage, field string, minVal, maxVal int64) error {
	return checkStrictJSONNumberRange(raw, field, minVal, maxVal)
}

func validateResponsesTextFormatForAnthropic(raw json.RawMessage) error {
	obj, err := decodeRawObjectStrict(raw, "text")
	if err != nil {
		return err
	}
	if err := checkAllowedKeys(obj, "text", "format"); err != nil {
		return err
	}
	rawFmt, ok := obj["format"]
	if !ok || isRawNull(rawFmt) {
		return nil
	}
	fmtObj, err := decodeRawObjectStrict(rawFmt, "text.format")
	if err != nil {
		return err
	}
	var typ string
	if json.Unmarshal(fmtObj["type"], &typ) != nil {
		return routing.Fail("invalid_request", "text.format.type must be a string")
	}
	if typ != "text" {
		return routing.Fail("unsupported_request", "text.format.type "+typ+" cannot be preserved on Anthropic upstream")
	}
	return checkAllowedKeys(fmtObj, "text.format", "type")
}

type anthropicMessageDraft struct {
	role   string
	blocks []any
}

func appendAnthropicMessageBlock(msgs []anthropicMessageDraft, role string, blocks ...any) []anthropicMessageDraft {
	if len(blocks) == 0 {
		return msgs
	}
	if len(msgs) > 0 && msgs[len(msgs)-1].role == role {
		msgs[len(msgs)-1].blocks = append(msgs[len(msgs)-1].blocks, blocks...)
		return msgs
	}
	return append(msgs, anthropicMessageDraft{role: role, blocks: append([]any(nil), blocks...)})
}

func convertResponsesInputToAnthropic(rawInput json.RawMessage) ([]any, []string, bool, bool, error) {
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) == 0 {
		return nil, nil, false, false, routing.Fail("invalid_request", "input is required")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, nil, false, false, routing.Fail("invalid_request", "input string is invalid")
		}
		msgs := []any{map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": s}},
		}}
		return msgs, nil, false, false, nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return nil, nil, false, false, routing.Fail("invalid_request", "input must be a string or array")
	}

	var drafts []anthropicMessageDraft
	var systemTexts []string
	hasSystem := false
	hasDeveloper := false
	seenOrdinary := false

	callsSeen := map[string]bool{}
	outputsSeen := map[string]bool{}
	var callOrder []string

	for _, rawItem := range rawItems {
		item, err := decodeRawObjectStrict(rawItem, "input item")
		if err != nil {
			return nil, nil, false, false, err
		}
		var itemType string
		if rt, ok := item["type"]; ok && !isRawNull(rt) {
			if json.Unmarshal(rt, &itemType) != nil {
				return nil, nil, false, false, routing.Fail("invalid_request", "input item type must be a string")
			}
		}
		switch itemType {
		case "", "message":
			if err := checkAllowedKeys(item, "input message", "type", "id", "role", "content", "status"); err != nil {
				return nil, nil, false, false, err
			}
			if rawID, ok := item["id"]; ok && !isRawNull(rawID) {
				var id string
				if json.Unmarshal(rawID, &id) != nil {
					return nil, nil, false, false, routing.Fail("invalid_request", "message.id must be a string")
				}
			}
			var role string
			if json.Unmarshal(item["role"], &role) != nil || role == "" {
				return nil, nil, false, false, routing.Fail("invalid_request", "message role is required")
			}
			switch role {
			case "system", "developer":
				if seenOrdinary {
					return nil, nil, false, false, routing.Fail("unsupported_request", "system or developer messages after conversation items cannot be preserved on Anthropic upstream")
				}
				if role == "system" {
					hasSystem = true
				} else {
					hasDeveloper = true
				}
				text, err := extractStrictTextOnlyContent(item["content"])
				if err != nil {
					return nil, nil, false, false, err
				}
				if text != "" {
					systemTexts = append(systemTexts, text)
				}
			case "user", "assistant":
				seenOrdinary = true
				blocks, err := convertResponsesContentToAnthropic(item["content"])
				if err != nil {
					return nil, nil, false, false, err
				}
				drafts = appendAnthropicMessageBlock(drafts, role, blocks...)
			default:
				return nil, nil, false, false, routing.Fail("unsupported_request", "unsupported message role: "+role)
			}

		case "function_call":
			seenOrdinary = true
			if err := checkAllowedKeys(item, "function_call", "type", "id", "call_id", "name", "arguments", "status"); err != nil {
				return nil, nil, false, false, err
			}
			var callID, name, args string
			if json.Unmarshal(item["call_id"], &callID) != nil || strings.TrimSpace(callID) == "" {
				return nil, nil, false, false, routing.Fail("unsupported_request", "function_call.call_id is required")
			}
			if callsSeen[callID] {
				return nil, nil, false, false, routing.Fail("unsupported_request", "duplicate function_call call_id: "+callID)
			}
			if json.Unmarshal(item["name"], &name) != nil || strings.TrimSpace(name) == "" {
				return nil, nil, false, false, routing.Fail("unsupported_request", "function_call.name is required")
			}
			if json.Unmarshal(item["arguments"], &args) != nil {
				return nil, nil, false, false, routing.Fail("invalid_request", "function_call.arguments must be a string")
			}
			rawArgsObj, err := parseStrictJSONObjectRaw([]byte(args), "function_call.arguments")
			if err != nil {
				return nil, nil, false, false, err
			}
			callsSeen[callID] = true
			callOrder = append(callOrder, callID)
			drafts = appendAnthropicMessageBlock(drafts, "assistant", map[string]any{
				"type":  "tool_use",
				"id":    callID,
				"name":  name,
				"input": rawArgsObj,
			})

		case "function_call_output":
			seenOrdinary = true
			if err := checkAllowedKeys(item, "function_call_output", "type", "id", "call_id", "output", "status"); err != nil {
				return nil, nil, false, false, err
			}
			var callID string
			if json.Unmarshal(item["call_id"], &callID) != nil || strings.TrimSpace(callID) == "" {
				return nil, nil, false, false, routing.Fail("unsupported_request", "function_call_output.call_id is required")
			}
			if !callsSeen[callID] {
				return nil, nil, false, false, routing.Fail("unsupported_request", "orphan function_call_output call_id: "+callID)
			}
			if outputsSeen[callID] {
				return nil, nil, false, false, routing.Fail("unsupported_request", "duplicate function_call_output call_id: "+callID)
			}
			rawOut, hasOut := item["output"]
			if !hasOut || isRawNull(rawOut) {
				return nil, nil, false, false, routing.Fail("unsupported_request", "function_call_output.output is required")
			}
			content, err := convertResponsesToolOutputToAnthropic(rawOut)
			if err != nil {
				return nil, nil, false, false, err
			}
			outputsSeen[callID] = true
			drafts = appendAnthropicMessageBlock(drafts, "user", map[string]any{
				"type":        "tool_result",
				"tool_use_id": callID,
				"content":     content,
			})

		default:
			return nil, nil, false, false, routing.Fail("unsupported_request", "unsupported Responses input item type for Anthropic conversion: "+itemType)
		}
	}

	for _, id := range callOrder {
		if !outputsSeen[id] {
			return nil, nil, false, false, routing.Fail("unsupported_request", "unpaired function_call call_id: "+id)
		}
	}

	out := make([]any, 0, len(drafts))
	for _, d := range drafts {
		out = append(out, map[string]any{
			"role":    d.role,
			"content": d.blocks,
		})
	}
	return out, systemTexts, hasSystem, hasDeveloper, nil
}

func extractStrictTextOnlyContent(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return "", routing.Fail("invalid_request", "message content string is invalid")
		}
		return s, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return "", routing.Fail("invalid_request", "message content must be a string or array")
	}
	var b strings.Builder
	for _, rp := range rawParts {
		part, err := decodeRawObjectStrict(rp, "content part")
		if err != nil {
			return "", err
		}
		var pt string
		if json.Unmarshal(part["type"], &pt) != nil {
			return "", routing.Fail("invalid_request", "content part type must be a string")
		}
		if pt != "input_text" && pt != "output_text" && pt != "text" {
			return "", routing.Fail("unsupported_request", "system/developer messages only support text blocks")
		}
		if err := validateResponsesTextPartMeta(part); err != nil {
			return "", err
		}
		var text string
		if json.Unmarshal(part["text"], &text) != nil {
			return "", routing.Fail("invalid_request", "text content part must have a string text field")
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

func validateResponsesTextPartMeta(part map[string]json.RawMessage) error {
	if err := checkAllowedKeys(part, "text content part", "type", "text", "annotations", "logprobs"); err != nil {
		return err
	}
	if v, ok := part["annotations"]; ok && !isRawNull(v) && string(bytes.TrimSpace(v)) != "[]" {
		return routing.Fail("unsupported_request", "content annotations cannot be preserved on Anthropic upstream")
	}
	if v, ok := part["logprobs"]; ok && !isRawNull(v) && string(bytes.TrimSpace(v)) != "[]" {
		return routing.Fail("unsupported_request", "content logprobs cannot be preserved on Anthropic upstream")
	}
	return nil
}

func convertResponsesContentToAnthropic(raw json.RawMessage) ([]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return []any{map[string]any{"type": "text", "text": ""}}, nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, routing.Fail("invalid_request", "message content string is invalid")
		}
		return []any{map[string]any{"type": "text", "text": s}}, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return nil, routing.Fail("invalid_request", "message content must be a string or array")
	}
	blocks := make([]any, 0, len(rawParts))
	for _, rp := range rawParts {
		block, err := convertResponsesPartToAnthropicBlock(rp)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func convertResponsesPartToAnthropicBlock(raw json.RawMessage) (any, error) {
	part, err := decodeRawObjectStrict(raw, "content part")
	if err != nil {
		return nil, err
	}
	var pt string
	if json.Unmarshal(part["type"], &pt) != nil {
		return nil, routing.Fail("invalid_request", "content part type must be a string")
	}
	switch pt {
	case "input_text", "output_text", "text":
		if err := validateResponsesTextPartMeta(part); err != nil {
			return nil, err
		}
		var text string
		if json.Unmarshal(part["text"], &text) != nil {
			return nil, routing.Fail("invalid_request", "text content part must have a string text field")
		}
		return map[string]any{"type": "text", "text": text}, nil
	case "input_image":
		if err := checkAllowedKeys(part, "input_image", "type", "image_url", "detail"); err != nil {
			return nil, err
		}
		if rawDetail, ok := part["detail"]; ok && !isRawNull(rawDetail) {
			return nil, routing.Fail("unsupported_request", "input_image.detail cannot be preserved on Anthropic upstream")
		}
		var imgURL string
		if json.Unmarshal(part["image_url"], &imgURL) != nil || strings.TrimSpace(imgURL) == "" {
			return nil, routing.Fail("invalid_request", "input_image.image_url must be a non-empty string")
		}
		return convertImageURLToAnthropicBlock(imgURL)
	default:
		return nil, routing.Fail("unsupported_request", "unsupported Responses content part type for Anthropic conversion: "+pt)
	}
}

func convertImageURLToAnthropicBlock(rawURL string) (any, error) {
	if strings.HasPrefix(rawURL, "data:") {
		rest := strings.TrimPrefix(rawURL, "data:")
		meta, payload, ok := strings.Cut(rest, ",")
		if !ok || !strings.HasSuffix(meta, ";base64") {
			return nil, routing.Fail("unsupported_request", "inline image data URI must use base64 encoding")
		}
		mediaType := strings.TrimSuffix(meta, ";base64")
		switch mediaType {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
		default:
			return nil, routing.Fail("unsupported_request", "unsupported image media type for Anthropic upstream: "+mediaType)
		}
		if payload == "" {
			return nil, routing.Fail("invalid_request", "inline image base64 data is empty")
		}
		if _, err := base64.StdEncoding.DecodeString(payload); err != nil {
			return nil, routing.Fail("invalid_request", "inline image data is not valid base64")
		}
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mediaType,
				"data":       payload,
			},
		}, nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, routing.Fail("unsupported_request", "Anthropic upstream only accepts https:// or inline base64 data: image URLs")
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  rawURL,
		},
	}, nil
}

func convertResponsesToolOutputToAnthropic(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isRawNull(trimmed) {
		return nil, routing.Fail("unsupported_request", "function_call_output.output is required")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, routing.Fail("invalid_request", "function_call_output.output string is invalid")
		}
		return s, nil
	}
	if trimmed[0] == '[' {
		var rawParts []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawParts); err != nil {
			return nil, routing.Fail("invalid_request", "function_call_output.output array is invalid")
		}
		blocks := make([]any, 0, len(rawParts))
		for _, rp := range rawParts {
			block, err := convertResponsesPartToAnthropicBlock(rp)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		}
		return blocks, nil
	}
	return nil, routing.Fail("unsupported_request", "function_call_output.output must be a string or content block array")
}

func parseStrictJSONObjectRaw(raw []byte, field string) (json.RawMessage, error) {
	if err := jsoncheck.RejectDuplicateKeys(raw); err != nil {
		return nil, routing.Fail("unsupported_request", field+" must be a valid JSON object without duplicate keys")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, routing.Fail("unsupported_request", field+" must be a JSON object")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, routing.Fail("unsupported_request", field+" must be a valid JSON object")
	}
	return json.RawMessage(compact.Bytes()), nil
}

func convertResponsesToolsToAnthropic(raw json.RawMessage) ([]any, error) {
	var rawTools []json.RawMessage
	if err := json.Unmarshal(raw, &rawTools); err != nil {
		return nil, routing.Fail("invalid_request", "tools must be an array")
	}
	out := make([]any, 0, len(rawTools))
	seen := map[string]bool{}
	for _, rt := range rawTools {
		tool, err := decodeRawObjectStrict(rt, "tool")
		if err != nil {
			return nil, err
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) != nil || typ != "function" {
			return nil, routing.Fail("unsupported_request", "only function tools can be converted to Anthropic upstream; got: "+typ)
		}
		if err := checkAllowedKeys(tool, "function tool", "type", "name", "description", "parameters", "strict"); err != nil {
			return nil, err
		}
		// Anthropic non-beta tools are non-strict. Require explicit strict: false
		// so omitted strict (Responses default) or strict: true is never downgraded.
		rawStrict, hasStrict := tool["strict"]
		if !hasStrict || isRawNull(rawStrict) {
			return nil, routing.Fail("unsupported_request", "function tool strict must be explicitly false for Responses to Anthropic conversion")
		}
		var strict bool
		if json.Unmarshal(rawStrict, &strict) != nil {
			return nil, routing.Fail("invalid_request", "tool.strict must be a boolean")
		}
		if strict {
			return nil, routing.Fail("unsupported_request", "function tool strict: true cannot be preserved on non-beta Anthropic upstream")
		}
		var name string
		if json.Unmarshal(tool["name"], &name) != nil || strings.TrimSpace(name) == "" {
			return nil, routing.Fail("invalid_request", "tool.name is required")
		}
		if seen[name] {
			return nil, routing.Fail("unsupported_request", "duplicate tool name: "+name)
		}
		seen[name] = true
		entry := map[string]any{
			"name": name,
		}
		if d, ok := tool["description"]; ok && !isRawNull(d) {
			entry["description"] = d
		}
		if params, ok := tool["parameters"]; ok && !isRawNull(params) {
			schemaObj, err := parseStrictJSONObjectRaw(params, "tool.parameters")
			if err != nil {
				return nil, err
			}
			entry["input_schema"] = schemaObj
		} else {
			entry["input_schema"] = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, entry)
	}
	return out, nil
}

func convertResponsesToolChoiceToAnthropic(raw json.RawMessage) (map[string]any, error) {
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
		case "auto":
			return map[string]any{"type": "auto"}, nil
		case "none":
			return map[string]any{"type": "none"}, nil
		case "required":
			return map[string]any{"type": "any"}, nil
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
	if json.Unmarshal(obj["name"], &name) != nil || strings.TrimSpace(name) == "" {
		return nil, routing.Fail("invalid_request", "tool_choice.name is required")
	}
	return map[string]any{"type": "tool", "name": name}, nil
}

type anthropicToResponsesUsage struct {
	inputTokens      int64
	hasInput         bool
	cacheReadTokens  int64
	hasCacheRead     bool
	cacheWriteTokens int64
	hasCacheWrite    bool
	outputTokens     int64
	hasOutput        bool
	startPlaceholder bool
	invalid          bool
}

func (u *anthropicToResponsesUsage) apply(raw json.RawMessage) error {
	return u.applyWithMode(raw, true)
}

func (u *anthropicToResponsesUsage) applyDelta(raw json.RawMessage) error {
	return u.applyWithMode(raw, false)
}

func (u *anthropicToResponsesUsage) applyWithMode(raw json.RawMessage, isStart bool) error {
	if len(raw) == 0 || isRawNull(raw) {
		return nil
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
	for _, k := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if v, ok := rawFields[k]; ok && isRawNull(v) {
			u.invalid = true
			return nativeError(502)
		}
	}
	var parsed struct {
		InputTokens              *int64 `json:"input_tokens"`
		OutputTokens             *int64 `json:"output_tokens"`
		CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
		CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		u.invalid = true
		return nativeError(502)
	}
	for _, v := range []*int64{parsed.InputTokens, parsed.OutputTokens, parsed.CacheReadInputTokens, parsed.CacheCreationInputTokens} {
		if v != nil && *v < 0 {
			u.invalid = true
			return nativeError(502)
		}
	}
	if isStart {
		u.startPlaceholder = IsZeroAnthropicStartUsage(rawFields)
	} else if u.startPlaceholder && (parsed.InputTokens != nil || parsed.CacheReadInputTokens != nil || parsed.CacheCreationInputTokens != nil) {
		// Mirror anthropic_upstream_reader: an all-zero message_start placeholder
		// may be replaced once by fields actually provided in message_delta.
		if parsed.InputTokens != nil {
			u.hasInput = false
		}
		if parsed.CacheReadInputTokens != nil {
			u.hasCacheRead = false
		}
		if parsed.CacheCreationInputTokens != nil {
			u.hasCacheWrite = false
		}
		u.startPlaceholder = false
	}
	// Non-placeholder input and cache partitions must remain consistent across frames.
	if parsed.InputTokens != nil {
		if u.hasInput && *parsed.InputTokens != u.inputTokens {
			u.invalid = true
			return nativeError(502)
		}
		u.inputTokens = *parsed.InputTokens
		u.hasInput = true
	}
	if parsed.CacheReadInputTokens != nil {
		if u.hasCacheRead && *parsed.CacheReadInputTokens != u.cacheReadTokens {
			u.invalid = true
			return nativeError(502)
		}
		u.cacheReadTokens = *parsed.CacheReadInputTokens
		u.hasCacheRead = true
	}
	if parsed.CacheCreationInputTokens != nil {
		if u.hasCacheWrite && *parsed.CacheCreationInputTokens != u.cacheWriteTokens {
			u.invalid = true
			return nativeError(502)
		}
		u.cacheWriteTokens = *parsed.CacheCreationInputTokens
		u.hasCacheWrite = true
	}
	// output_tokens is cumulative and may increase, but must never regress.
	if parsed.OutputTokens != nil {
		if u.hasOutput && *parsed.OutputTokens < u.outputTokens {
			u.invalid = true
			return nativeError(502)
		}
		u.outputTokens = *parsed.OutputTokens
		u.hasOutput = true
	}
	return nil
}

func (u *anthropicToResponsesUsage) build() (map[string]any, error) {
	if u.invalid || !u.hasInput || !u.hasOutput {
		return nil, nativeError(502)
	}
	totalInput := u.inputTokens
	if u.cacheReadTokens > math.MaxInt64-totalInput {
		return nil, nativeError(502)
	}
	totalInput += u.cacheReadTokens
	if u.cacheWriteTokens > math.MaxInt64-totalInput {
		return nil, nativeError(502)
	}
	totalInput += u.cacheWriteTokens
	if u.outputTokens > math.MaxInt64-totalInput {
		return nil, nativeError(502)
	}
	return map[string]any{
		"input_tokens": totalInput,
		"input_tokens_details": map[string]any{
			"cached_tokens": u.cacheReadTokens,
		},
		"output_tokens": u.outputTokens,
		"output_tokens_details": map[string]any{
			"reasoning_tokens": int64(0),
		},
		"total_tokens": totalInput + u.outputTokens,
	}, nil
}

func mapAnthropicStopReasonToResponses(stopReason string) (status string, incompleteReason string, err error) {
	switch stopReason {
	case "end_turn", "stop_sequence", "tool_use":
		return "completed", "", nil
	case "max_tokens":
		return "incomplete", "max_output_tokens", nil
	case "refusal":
		return "incomplete", "content_filter", nil
	default:
		return "", "", nativeError(502)
	}
}

func convertAnthropicToResponses(raw json.RawMessage, externalModel string) (json.RawMessage, error) {
	if jsoncheck.RejectDuplicateKeys(raw) != nil {
		return nil, nativeError(502)
	}
	var body struct {
		ID      string          `json:"id"`
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content []nativeBlock   `json:"content"`
		Stop    string          `json:"stop_reason"`
		Usage   json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Type != "message" || body.Role != "assistant" || body.ID == "" {
		return nil, nativeError(502)
	}
	status, incompleteReason, err := mapAnthropicStopReasonToResponses(body.Stop)
	if err != nil {
		return nil, err
	}

	var output []any
	var textParts []any
	toolCount := 0
	hasNonEmptyText := false
	seenIDs := map[string]bool{}
	msgSeq := 0
	flushText := func() {
		if len(textParts) == 0 {
			return
		}
		msgSeq++
		msgID := "msg_" + body.ID
		if msgSeq > 1 {
			msgID = fmt.Sprintf("%s_%d", msgID, msgSeq)
		}
		output = append(output, map[string]any{
			"id":      msgID,
			"type":    "message",
			"role":    "assistant",
			"status":  status,
			"content": textParts,
		})
		textParts = nil
	}

	for _, b := range body.Content {
		switch b.Type {
		case "text":
			if b.Text == nil {
				return nil, nativeError(502)
			}
			if strings.TrimSpace(*b.Text) != "" {
				hasNonEmptyText = true
			}
			textParts = append(textParts, map[string]any{
				"type":        "output_text",
				"text":        *b.Text,
				"annotations": []any{},
			})
		case "tool_use":
			flushText()
			if b.ID == "" || b.Name == "" || seenIDs[b.ID] {
				return nil, nativeError(502)
			}
			compactArgs, err := parseStrictJSONObjectRaw(b.Input, "tool_use.input")
			if err != nil {
				return nil, nativeError(502)
			}
			seenIDs[b.ID] = true
			toolCount++
			output = append(output, map[string]any{
				"id":        "fc_" + b.ID,
				"type":      "function_call",
				"call_id":   b.ID,
				"name":      b.Name,
				"arguments": string(compactArgs),
				"status":    "completed",
			})
		default:
			// Reject thinking, redacted_thinking, server_tool_use, tool_result, unknown blocks.
			return nil, nativeError(502)
		}
	}
	flushText()

	if body.Stop == "tool_use" && toolCount == 0 {
		return nil, nativeError(502)
	}
	if body.Stop == "refusal" && !hasNonEmptyText {
		return nil, nativeError(502)
	}
	if len(output) == 0 {
		return nil, nativeError(502)
	}

	resp := map[string]any{
		"id":                  "resp_" + body.ID,
		"object":              "response",
		"created_at":          time.Now().Unix(),
		"status":              status,
		"model":               externalModel,
		"output":              output,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
		"store":               false,
	}
	if incompleteReason != "" {
		resp["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	if len(body.Usage) > 0 && !isRawNull(body.Usage) {
		var u anthropicToResponsesUsage
		if err := u.apply(body.Usage); err != nil {
			return nil, err
		}
		builtUsage, err := u.build()
		if err != nil {
			return nil, err
		}
		resp["usage"] = builtUsage
	}

	encoded, err := json.Marshal(resp)
	if err != nil {
		return nil, nativeError(502)
	}
	return encoded, nil
}
