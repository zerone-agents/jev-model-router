package routing

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zerone-agents/jev-model-router/contracts"
	"net/url"
	"strconv"
	"strings"
)

func ValidateSnapshot(s Snapshot) error {
	if s.Privacy.Enabled && !validPrivacyPrompt(s.Privacy.Prompt) {
		return Fail("invalid_request", "invalid privacy prompt")
	}
	if s.Privacy.Enabled && (s.Decision.Location != "local" || s.Decision.Model == "" || s.Decision.BaseURL == "") {
		return Fail("invalid_request", "privacy routing requires a local decision service")
	}
	providers := map[string]bool{}
	models := map[string]bool{}
	for _, p := range s.Providers {
		b, _ := json.Marshal(p)
		_, proxyErr := p.CanonicalProxyURL()
		if contracts.Validate("providers.put", b) != nil || providers[p.ID] || !validURL(p.BaseURL) || proxyErr != nil {
			return Fail("invalid_request", "invalid or duplicate provider")
		}
		providers[p.ID] = true
	}
	for _, m := range s.Models {
		b, _ := json.Marshal(m)
		if contracts.Validate("models.put", b) != nil || models[m.ID] || !providers[m.ProviderID] {
			return Fail("invalid_request", "invalid model, reserved ID, or missing provider")
		}
		if m.ContextCalibration != nil {
			for _, p := range s.Providers {
				if p.ID == m.ProviderID && !m.ContextCalibration.Matches(Target{Model: m, Provider: p}) {
					return Fail("invalid_request", "context calibration binding does not match model provider")
				}
			}
		}
		models[m.ID] = true
	}
	if s.Decision != (DecisionConfig{}) {
		b, _ := json.Marshal(s.Decision)
		if contracts.Validate("decision.put", b) != nil || !validURL(s.Decision.BaseURL) {
			return Fail("invalid_request", "invalid decision configuration")
		}
	}
	prompt, _ := json.Marshal(map[string]string{"text": s.Prompt})
	if contracts.Validate("prompt.put", prompt) != nil {
		return Fail("invalid_request", "invalid routing prompt")
	}
	return nil
}
func validURL(s string) bool {
	u, e := url.Parse(s)
	return e == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func ValidateRequest(r Request) error {
	b := r.raw
	if b == nil {
		b, _ = json.Marshal(r)
	}
	if err := ValidateChatSchema(b); err != nil {
		return err
	}
	if len(r.Tools) == 0 && (r.Options["tool_choice"] != nil || r.Options["parallel_tool_calls"] != nil) {
		return Fail("invalid_request", "tool options require tools")
	}
	if !r.Stream && r.Options["stream_options"] != nil {
		return Fail("invalid_request", "stream_options requires streaming")
	}
	pending := map[string]bool{}
	for _, m := range r.Messages {
		if len(pending) > 0 && m.Role != "tool" {
			return Fail("invalid_request", "tool results must follow their calls")
		}
		if m.Role == "tool" {
			if !pending[m.ToolCallID] {
				return Fail("invalid_request", "orphan tool result")
			}
			delete(pending, m.ToolCallID)
		} else if m.ToolCallID != "" {
			return Fail("invalid_request", "tool_call_id only belongs to tool results")
		}
		if len(m.ToolCalls) > 0 {
			if m.Role != "assistant" {
				return Fail("invalid_request", "tool calls require assistant role")
			}
			for _, c := range m.ToolCalls {
				if c.ID == "" || pending[c.ID] {
					return Fail("invalid_request", "duplicate or missing tool call ID")
				}
				pending[c.ID] = true
			}
		}
		if len(m.Content) == 0 && len(m.ToolCalls) == 0 && m.ExtraContent == nil {
			return Fail("invalid_request", "message has no content")
		}
	}
	if len(pending) > 0 {
		return Fail("invalid_request", "missing tool results")
	}
	return nil
}
func HasImages(r Request) bool {
	for _, m := range r.Messages {
		if strings.HasPrefix(strings.TrimSpace(string(m.Content)), "[") {
			var parts []struct {
				Type string `json:"type"`
			}
			json.Unmarshal(m.Content, &parts)
			for _, p := range parts {
				if p.Type == "image_url" {
					return true
				}
			}
		}
	}
	return false
}

// RequiresStructuredOutput separates plain text from JSON output modes.
func RequiresStructuredOutput(r Request) bool {
	var format struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(r.Options["response_format"], &format) != nil {
		return false
	}
	return format.Type == "json_object" || format.Type == "json_schema"
}

// RequiresTools includes historical tool use even when no new tools are offered.
func RequiresTools(r Request) bool {
	if len(r.Tools) > 0 {
		return true
	}
	for _, message := range r.Messages {
		if len(message.ToolCalls) > 0 || message.Role == "tool" {
			return true
		}
	}
	return false
}

// ValidateChatSchema shares field diagnostics across inference and inspection.
func ValidateChatSchema(b json.RawMessage) error {
	var fields map[string]json.RawMessage
	json.Unmarshal(b, &fields)
	if fields["max_tokens"] != nil && fields["max_completion_tokens"] != nil {
		return Fail("invalid_request", "max_tokens and max_completion_tokens are mutually exclusive; send only one")
	}
	for _, name := range []string{"max_tokens", "max_completion_tokens"} {
		if value, present := fields[name]; present {
			if !contracts.ValidChatOutputLimit(value) {
				return &Error{Code: "invalid_request", Message: name + " must be an integer between 16 and 10000000", Field: name}
			}
		}
	}
	if raw, ok := fields["messages"]; ok {
		var messages []json.RawMessage
		if json.Unmarshal(raw, &messages) == nil && len(messages) > contracts.ChatMessageLimit() {
			return &Error{Code: "invalid_request", Message: fmt.Sprintf("messages contains %d items; maximum is %d", len(messages), contracts.ChatMessageLimit()), Field: "messages"}
		}
	}
	if raw, ok := fields["store"]; ok {
		var store bool
		_ = json.Unmarshal(raw, &store)
		if store {
			return &Error{Code: "unsupported_request", Field: "store", Message: "store:true is not supported by stateless routing; omit store or send store:false"}
		}
	}
	if contracts.Validate("chat", b) != nil {
		if field := contracts.ChatInvalidField(b); field != "" {
			name, err := strconv.Unquote(field)
			if err != nil || name == "" {
				name = "unknown_field"
			}
			return &Error{Code: "unsupported_request", Message: "unsupported or invalid chat field: " + field, Field: name, ChatValidation: contracts.ChatSchemaViolation(b)}
		}
		return &Error{Code: "unsupported_request", Message: "request is outside the supported chat schema", ChatValidation: contracts.ChatSchemaViolation(b)}
	}
	if top := fields["enable_thinking"]; top != nil && fields["chat_template_kwargs"] != nil {
		var flag bool
		var nested struct {
			Enable bool `json:"enable_thinking"`
		}
		_ = json.Unmarshal(top, &flag)
		_ = json.Unmarshal(fields["chat_template_kwargs"], &nested)
		if flag != nested.Enable {
			return &Error{Code: "invalid_request", Field: "enable_thinking", Message: "enable_thinking conflicts with chat_template_kwargs.enable_thinking",
				ChatValidation: &contracts.ChatViolation{Path: "enable_thinking", Rule: "alias_conflict", Expected: "same boolean as chat_template_kwargs.enable_thinking", Actual: "boolean"}}
		}
	}
	return nil
}

// SafeErrorField records only fixed protocol field names, never arbitrary input
// names or values. Unknown names are deliberately represented generically.
func SafeErrorField(err error) string {
	var known *Error
	if !errors.As(err, &known) || known.Field == "" {
		return ""
	}
	name := known.Field
	switch name {
	case "model", "messages", "tools", "stream", "temperature", "top_p", "max_completion_tokens", "stop", "tool_choice", "parallel_tool_calls", "response_format", "stream_options", "max_tokens", "reasoning_effort", "enable_thinking", "chat_template_kwargs", "frequency_penalty", "presence_penalty", "logit_bias", "logprobs", "top_logprobs", "n", "seed", "user", "service_tier", "store", "metadata", "modalities", "audio", "prediction", "functions", "function_call", "web_search_options", "prompt_cache_key", "safety_identifier":
		return name
	default:
		return "unknown_field"
	}
}

func validPrivacyPrompt(text string) bool {
	b, _ := json.Marshal(map[string]string{"text": text})
	return contracts.Validate("privacy.prompt.put", b) == nil
}
