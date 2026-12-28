package provider

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"strings"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// PreparedResponses owns immutable validated Responses API request bytes.
// Projection returns a fresh decision-only copy so planning and per-target
// checks cannot mutate the outgoing native request body.
type PreparedResponses struct {
	body                  json.RawMessage
	model                 string
	stream                bool
	hasTools              bool
	hasImages             bool
	hasStructuredOut      bool
	autoEffortBlock       bool
	outputReserve         int64
	explicitOutputReserve bool
	summary               string
}

func TestResponsesRequest(maxOutputTokens int) *PreparedResponses {
	if maxOutputTokens <= 0 {
		maxOutputTokens = 16
	}
	body, _ := json.Marshal(map[string]any{
		"model":             "probe",
		"input":             "Reply OK.",
		"max_output_tokens": maxOutputTokens,
		"store":             false,
	})
	p, _ := PrepareResponses(body)
	return p
}

// PrepareResponses validates raw JSON syntax, rejects duplicate keys at every
// nesting depth, preserves exact JSON numbers, and locally rejects stateful
// or unsupported fields with unsupported_request (422, zero upstream calls).
func PrepareResponses(body json.RawMessage) (*PreparedResponses, error) {
	if uniqueJSON(body) != nil {
		return nil, routing.Fail("invalid_request", "Responses body must be unambiguous valid UTF-8 JSON")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, routing.Fail("invalid_request", "Responses body must be a JSON object")
	}

	var model string
	rawModel, ok := fields["model"]
	if !ok || json.Unmarshal(rawModel, &model) != nil || strings.TrimSpace(model) == "" {
		return nil, routing.Fail("invalid_request", "model must be a non-empty string")
	}

	var stream bool
	if rawStream, ok := fields["stream"]; ok && !isRawNull(rawStream) {
		if json.Unmarshal(rawStream, &stream) != nil {
			return nil, routing.Fail("invalid_request", "stream must be a boolean")
		}
	}

	rawInput, ok := fields["input"]
	if !ok || isRawNull(rawInput) {
		return nil, routing.Fail("invalid_request", "input is required")
	}
	if err := validateResponsesInputShape(rawInput); err != nil {
		return nil, err
	}

	// Reject stateful / unsupported fields locally with 422 unsupported_request.
	if err := rejectStatefulResponsesFields(fields); err != nil {
		return nil, err
	}

	hasTools := false
	if rawTools, ok := fields["tools"]; ok && !isRawNull(rawTools) {
		var tools []json.RawMessage
		if json.Unmarshal(rawTools, &tools) != nil {
			return nil, routing.Fail("invalid_request", "tools must be an array")
		}
		hasTools = len(tools) > 0
	}

	hasStructuredOut := false
	if rawText, ok := fields["text"]; ok && !isRawNull(rawText) {
		var textObj struct {
			Format *struct {
				Type string `json:"type"`
			} `json:"format"`
		}
		if json.Unmarshal(rawText, &textObj) != nil {
			return nil, routing.Fail("invalid_request", "text must be an object")
		}
		if textObj.Format != nil && (textObj.Format.Type == "json_object" || textObj.Format.Type == "json_schema") {
			hasStructuredOut = true
		}
	}

	autoEffortBlock := false
	if rawReasoning, ok := fields["reasoning"]; ok && !isRawNull(rawReasoning) {
		var rObj struct {
			Effort *string `json:"effort"`
		}
		if json.Unmarshal(rawReasoning, &rObj) != nil {
			return nil, routing.Fail("invalid_request", "reasoning must be an object")
		}
		if rObj.Effort != nil && strings.TrimSpace(*rObj.Effort) != "" {
			autoEffortBlock = true
		}
	}

	var outputReserve int64 = 4096
	explicitOutputReserve := false
	if rawMax, ok := fields["max_output_tokens"]; ok && !isRawNull(rawMax) {
		var num json.Number
		dec := json.NewDecoder(bytes.NewReader(rawMax))
		dec.UseNumber()
		if dec.Decode(&num) != nil {
			return nil, routing.Fail("invalid_request", "max_output_tokens must be a positive integer")
		}
		rat, ok := new(big.Rat).SetString(string(num))
		if !ok || !rat.IsInt() || rat.Sign() <= 0 || !rat.Num().IsInt64() {
			return nil, routing.Fail("invalid_request", "max_output_tokens must be a positive integer")
		}
		outputReserve = rat.Num().Int64()
		explicitOutputReserve = true
	}

	hasImages := responsesInputHasImages(rawInput)
	summary := responsesRequestSummary(rawInput)

	return &PreparedResponses{
		body:                  append(json.RawMessage(nil), body...),
		model:                 model,
		stream:                stream,
		hasTools:              hasTools,
		hasImages:             hasImages,
		hasStructuredOut:      hasStructuredOut,
		autoEffortBlock:       autoEffortBlock,
		outputReserve:         outputReserve,
		explicitOutputReserve: explicitOutputReserve,
		summary:               summary,
	}, nil
}

func isRawNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func validateResponsesInputShape(rawInput json.RawMessage) error {
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) == 0 {
		return routing.Fail("invalid_request", "input is required")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return routing.Fail("invalid_request", "input string is invalid")
		}
		return nil
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) != nil {
			return routing.Fail("invalid_request", "input array is invalid")
		}
		for _, item := range items {
			var obj struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(item, &obj) != nil {
				return routing.Fail("invalid_request", "input item must be an object")
			}
			if obj.Type == "item_reference" {
				return routing.Fail("unsupported_request", "input item_reference requires server-side state and is not supported")
			}
		}
		return nil
	}
	return routing.Fail("invalid_request", "input must be a string or an array")
}

func rejectStatefulResponsesFields(fields map[string]json.RawMessage) error {
	if rawStore, ok := fields["store"]; ok && !isRawNull(rawStore) {
		var store bool
		if json.Unmarshal(rawStore, &store) != nil {
			return routing.Fail("invalid_request", "store must be a boolean")
		}
		if store {
			return routing.Fail("unsupported_request", "store: true is not supported in stateless mode")
		}
	}
	if rawPrev, ok := fields["previous_response_id"]; ok && !isRawNull(rawPrev) {
		var prev string
		if json.Unmarshal(rawPrev, &prev) != nil {
			return routing.Fail("invalid_request", "previous_response_id must be a string")
		}
		if strings.TrimSpace(prev) != "" {
			return routing.Fail("unsupported_request", "previous_response_id is not supported in stateless mode")
		}
	}
	if rawConv, ok := fields["conversation"]; ok && !isRawNull(rawConv) {
		return routing.Fail("unsupported_request", "conversation is not supported in stateless mode")
	}
	if rawBg, ok := fields["background"]; ok && !isRawNull(rawBg) {
		var bg bool
		if json.Unmarshal(rawBg, &bg) != nil {
			return routing.Fail("invalid_request", "background must be a boolean")
		}
		if bg {
			return routing.Fail("unsupported_request", "background: true is not supported")
		}
	}
	return nil
}

func responsesInputHasImages(rawInput json.RawMessage) bool {
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	var items []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(trimmed, &items) != nil {
		return false
	}
	for _, item := range items {
		if item.Type == "input_image" {
			return true
		}
		ct := bytes.TrimSpace(item.Content)
		if len(ct) > 0 && ct[0] == '[' {
			var parts []struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(ct, &parts) == nil {
				for _, part := range parts {
					if part.Type == "input_image" {
						return true
					}
				}
			}
		}
	}
	return false
}

func responsesRequestSummary(rawInput json.RawMessage) string {
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return routing.RequestSummary(routing.Request{Messages: []routing.Message{{Role: "user", Content: rawInput}}})
	}
	var items []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(trimmed, &items) != nil {
		return ""
	}
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.Role != "user" {
			continue
		}
		text := extractResponsesContentText(it.Content)
		if text != "" {
			encoded, _ := json.Marshal(text)
			return routing.RequestSummary(routing.Request{Messages: []routing.Message{{Role: "user", Content: encoded}}})
		}
	}
	return ""
}

func extractResponsesContentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var out strings.Builder
	for _, p := range parts {
		if p.Type == "input_text" || p.Type == "output_text" || p.Type == "text" {
			if out.Len() > 0 && p.Text != "" {
				out.WriteByte(' ')
			}
			out.WriteString(p.Text)
		}
	}
	return out.String()
}

// Check enforces protocol isolation, model capability flags, and (for Chat
// Completions and Anthropic Messages upstreams) strict lossless conversion validation.
func (p *PreparedResponses) Check(t routing.Target) error {
	switch t.Provider.EffectiveProtocol() {
	case routing.ProtocolOpenAIResponses:
	case routing.ProtocolOpenAI:
		if _, err := buildChatBodyFromResponses(t, p); err != nil {
			return err
		}
	case routing.ProtocolAnthropic:
		if _, err := buildAnthropicBodyFromResponses(t, p); err != nil {
			return err
		}
	default:
		return routing.Fail("unsupported_request", "responses endpoint does not support upstream protocol: "+string(t.Provider.EffectiveProtocol()))
	}
	if p.hasImages && !t.Model.Capabilities.Images {
		return routing.Fail("unsupported_request", "model does not support images")
	}
	if p.hasTools && !t.Model.Capabilities.Tools {
		return routing.Fail("unsupported_request", "model does not support tools")
	}
	if p.hasStructuredOut && !t.Model.Capabilities.StructuredOutput {
		return routing.Fail("unsupported_request", "model does not support structured output")
	}
	return nil
}

// nativeBody rewrites only model -> upstream_name and forces store: false.
// All other fields and nested JSON numbers are preserved verbatim.
func (p *PreparedResponses) nativeBody(t routing.Target) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(p.body, &fields); err != nil {
		return nil, routing.Fail("internal_error", "cannot build native Responses request")
	}
	fields["model"], _ = json.Marshal(t.Model.UpstreamName)
	fields["store"] = json.RawMessage("false")
	return json.Marshal(fields)
}

func (p *PreparedResponses) Stream() bool    { return p.stream }
func (p *PreparedResponses) Summary() string { return p.summary }
func (p *PreparedResponses) VerifiedInput(input int64) int64 {
	return input
}

// Projection returns a decision-only routing.Request containing only text and
// capability signals. Tool arguments/results, reasoning ciphertext, and image
// URLs/base64 never enter Jev or routing records.
func (p *PreparedResponses) Projection() routing.Request {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(p.body, &fields)

	r := routing.Request{
		Model:             p.model,
		Stream:            p.stream,
		AutoEffortBlocked: p.autoEffortBlock,
		Options:           map[string]json.RawMessage{},
	}
	if p.outputReserve > 0 {
		encoded, _ := json.Marshal(p.outputReserve)
		r.Options["max_completion_tokens"] = encoded
	}
	if p.hasStructuredOut {
		r.Options["response_format"] = json.RawMessage(`{"type":"json_object"}`)
	}
	if rawInst, ok := fields["instructions"]; ok && !isRawNull(rawInst) {
		var inst string
		if json.Unmarshal(rawInst, &inst) == nil && inst != "" {
			encoded, _ := json.Marshal(inst)
			r.Messages = append(r.Messages, routing.Message{Role: "system", Content: encoded})
		}
	}

	imagePlaceholder := json.RawMessage(`{"type":"image_url","image_url":{"url":"https://image.invalid/"}}`)
	textPart := func(s string) json.RawMessage {
		b, _ := json.Marshal(map[string]string{"type": "text", "text": s})
		return b
	}

	rawInput := bytes.TrimSpace(fields["input"])
	if len(rawInput) > 0 && rawInput[0] == '"' {
		r.Messages = append(r.Messages, routing.Message{Role: "user", Content: append(json.RawMessage(nil), rawInput...)})
	} else if len(rawInput) > 0 && rawInput[0] == '[' {
		var items []struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
			CallID  string          `json:"call_id"`
			Name    string          `json:"name"`
		}
		if json.Unmarshal(rawInput, &items) == nil {
			for _, item := range items {
				switch item.Type {
				case "function_call":
					r.Messages = append(r.Messages, routing.Message{
						Role:      "assistant",
						Content:   json.RawMessage(`""`),
						ToolCalls: []routing.ToolCall{{ID: item.CallID, Type: "function", Function: routing.CallFunction{Name: item.Name, Arguments: "{}"}}},
					})
				case "function_call_output":
					r.Messages = append(r.Messages, routing.Message{
						Role:       "tool",
						ToolCallID: item.CallID,
						Content:    json.RawMessage(`""`),
					})
				case "reasoning":
					// Never leak reasoning ciphertext or summaries into Jev.
					continue
				default:
					role := item.Role
					if role == "" {
						continue
					}
					var s string
					if json.Unmarshal(item.Content, &s) == nil {
						r.Messages = append(r.Messages, routing.Message{Role: role, Content: append(json.RawMessage(nil), item.Content...)})
						continue
					}
					var parts []json.RawMessage
					var rawParts []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					}
					if json.Unmarshal(item.Content, &rawParts) == nil {
						for _, part := range rawParts {
							switch part.Type {
							case "input_text", "output_text", "text":
								parts = append(parts, textPart(part.Text))
							case "input_image":
								parts = append(parts, imagePlaceholder)
							}
						}
					}
					var content json.RawMessage
					if len(parts) == 0 {
						content = json.RawMessage(`""`)
					} else {
						content, _ = json.Marshal(parts)
					}
					r.Messages = append(r.Messages, routing.Message{Role: role, Content: content})
				}
			}
		}
	}

	if p.hasTools {
		var tools []struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description *string         `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		}
		if json.Unmarshal(fields["tools"], &tools) == nil {
			for _, tool := range tools {
				name := tool.Name
				if name == "" {
					name = tool.Type
				}
				r.Tools = append(r.Tools, routing.Tool{
					Type: "function",
					Function: routing.Function{
						Name:        name,
						Description: tool.Description,
						Parameters:  tool.Parameters,
					},
				})
			}
		}
	}

	if rawReasoning, ok := fields["reasoning"]; ok && !isRawNull(rawReasoning) {
		var rObj struct {
			Effort *string `json:"effort"`
		}
		if json.Unmarshal(rawReasoning, &rObj) == nil && rObj.Effort != nil && strings.TrimSpace(*rObj.Effort) != "" {
			encoded, _ := json.Marshal(*rObj.Effort)
			r.Options["reasoning_effort"] = encoded
		}
	}
	return r
}

func (p *PreparedResponses) Estimate(_ routing.Target) (routing.ContextEstimate, bool, error) {
	e := routing.ContextEstimate{
		ExplicitReserve: p.explicitOutputReserve,
		Method:          routing.NativeContextEstimatorVersion,
		OutputReserve:   p.outputReserve,
		CoverageKnown:   true,
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(p.body, &fields)
	addText := func(s string) {
		if n := int64(len(s)); n > math.MaxInt64-e.TextBytes {
			e.TextBytes = math.MaxInt64
		} else {
			e.TextBytes += n
		}
	}
	addStruct := func(raw json.RawMessage) {
		var compact bytes.Buffer
		_ = json.Compact(&compact, raw)
		if n := int64(compact.Len()); n > math.MaxInt64-e.StructuredBytes {
			e.StructuredBytes = math.MaxInt64
		} else {
			e.StructuredBytes += n
		}
	}
	if inst, ok := fields["instructions"]; ok && !isRawNull(inst) {
		var s string
		if json.Unmarshal(inst, &s) == nil {
			addText(s)
		} else {
			addStruct(inst)
		}
		e.FramingTokens = nativeSum(e.FramingTokens, 4)
	}
	if rawInput, ok := fields["input"]; ok && !isRawNull(rawInput) {
		var s string
		if json.Unmarshal(rawInput, &s) == nil {
			addText(s)
		} else {
			addStruct(rawInput)
			if p.hasImages {
				e.ImageTokens = nativeSum(e.ImageTokens, 8192)
			}
		}
		e.FramingTokens = nativeSum(e.FramingTokens, 4)
	}
	if rawTools, ok := fields["tools"]; ok && !isRawNull(rawTools) {
		addStruct(rawTools)
	}
	return e, true, nil
}
