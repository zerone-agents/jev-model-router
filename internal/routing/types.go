package routing

import (
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/health"
)

type ProviderProtocol string

const (
	ProtocolOpenAI          ProviderProtocol = "openai"
	ProtocolAnthropic       ProviderProtocol = "anthropic"
	ProtocolOpenAIResponses ProviderProtocol = "openai_responses"
)

func (p Provider) EffectiveProtocol() ProviderProtocol {
	if p.Protocol == "" {
		return ProtocolOpenAI
	}
	return p.Protocol
}

// MarshalJSON keeps legacy in-memory providers readable as the effective protocol.
func (p Provider) MarshalJSON() ([]byte, error) {
	type plain Provider
	p.Protocol = p.EffectiveProtocol()
	return json.Marshal(plain(p))
}

type Provider struct {
	ProxyURL             *string          `json:"proxy_url"`
	ChatUnsignedThinking *bool            `json:"chat_unsigned_thinking,omitempty"`
	ThinkingFormat       string           `json:"thinking_format,omitempty"`
	Protocol             ProviderProtocol `json:"protocol"`
	ID                   string           `json:"id"`
	BaseURL              string           `json:"base_url"`
	SecretRef            string           `json:"secret_ref"`
}

// ReasoningCombination declares supported controls. Effort entries drive Auto
// selection; explicit requests retain upstream validation and forwarding.
type ReasoningCombination struct {
	EnableThinking *bool  `json:"enable_thinking,omitempty"`
	Effort         string `json:"reasoning_effort,omitempty"`
}

type Capabilities struct {
	Reasoning        []ReasoningCombination `json:"reasoning,omitempty"`
	ContextLimit     int64                  `json:"context_limit"`
	Tools            bool                   `json:"tools"`
	Images           bool                   `json:"images"`
	StructuredOutput bool                   `json:"structured_output"`
}
type Model struct {
	ContextCalibration   *ContextCalibration `json:"context_calibration,omitempty"`
	ChatUnsignedThinking *bool               `json:"chat_unsigned_thinking,omitempty"`
	Revision             string              `json:"-"`
	ID                   string              `json:"id"`
	ProviderID           string              `json:"provider_id"`
	UpstreamName         string              `json:"upstream_name"`
	Description          string              `json:"description"`
	Location             string              `json:"location"`
	Enabled              bool                `json:"enabled"`
	Capabilities         Capabilities        `json:"capabilities"`
}
type DecisionConfig struct {
	Location  string `json:"location,omitempty"`
	Path      string `json:"path,omitempty"`
	BaseURL   string `json:"base_url"`
	Model     string `json:"model"`
	SecretRef string `json:"secret_ref"`
}
type PrivacyConfig struct {
	Enabled bool   `json:"enabled"`
	Prompt  string `json:"prompt"`
}

type Snapshot struct {
	Privacy   PrivacyConfig  `json:"privacy"`
	Version   int64          `json:"version"`
	Providers []Provider     `json:"providers"`
	Models    []Model        `json:"models"`
	Decision  DecisionConfig `json:"decision"`
	Prompt    string         `json:"prompt"`
}
type Message struct {
	ExtraContent     *GoogleExtraContent `json:"extra_content,omitempty"`
	ReasoningContent *string             `json:"reasoning_content,omitempty"`
	Refusal          *string             `json:"refusal,omitempty"`
	Role             string              `json:"role,omitempty"`
	Content          json.RawMessage     `json:"content,omitempty"`
	Name             string              `json:"name,omitempty"`
	ToolCallID       string              `json:"tool_call_id,omitempty"`
	ToolCalls        []ToolCall          `json:"tool_calls,omitempty"`
}
type Function struct {
	Name        string          `json:"name"`
	Description *string         `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict,omitempty"`
}
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type ToolCall struct {
	ExtraContent *GoogleExtraContent `json:"extra_content,omitempty"`
	Index        *int                `json:"index,omitempty"`
	ID           string              `json:"id,omitempty"`
	Type         string              `json:"type,omitempty"`
	Function     CallFunction        `json:"function"`
}

// GoogleExtraContent carries opaque continuation state, not visible reasoning.
// Keep it attached to its original message or tool call when replaying history.
type GoogleExtraContent struct {
	Google GoogleThoughtContent `json:"google"`
}

type GoogleThoughtContent struct {
	ThoughtSignature string `json:"thought_signature"`
}
type CallFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}
type Request struct {
	AutoEffortBlocked bool `json:"-"`
	Model             string
	Messages          []Message
	Tools             []Tool
	Options           map[string]json.RawMessage
	Stream            bool
	raw               json.RawMessage
	privacyRaw        json.RawMessage
}

func (r *Request) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if e := json.Unmarshal(b, &m); e != nil {
		return e
	}
	r.Options = map[string]json.RawMessage{}
	r.raw = append(r.raw[:0], b...)
	for k, v := range m {
		var e error
		switch k {
		case "model":
			e = json.Unmarshal(v, &r.Model)
		case "messages":
			e = json.Unmarshal(v, &r.Messages)
		case "tools":
			e = json.Unmarshal(v, &r.Tools)
		case "stream":
			e = json.Unmarshal(v, &r.Stream)
		default:
			r.Options[k] = v
		}
		if e != nil {
			return Fail("invalid_request", "invalid chat field: "+k)
		}
	}
	// Keep the original for schema and alias conflict validation.
	if top := r.Options["enable_thinking"]; top != nil {
		if r.Options["chat_template_kwargs"] == nil {
			r.Options["chat_template_kwargs"], _ = json.Marshal(map[string]json.RawMessage{"enable_thinking": top})
		}
		delete(r.Options, "enable_thinking")
	}
	// Retain raw input for validation, but expose one output limit internally.
	if value, ok := r.Options["max_tokens"]; ok && r.Options["max_completion_tokens"] == nil {
		r.Options["max_completion_tokens"] = value
		delete(r.Options, "max_tokens")
	}
	// JSON Schema integers also include 1024.0 and 1.024e3. Canonicalize their
	// numeric representation for the adapter's integer decoder without rounding.
	if value := r.Options["max_completion_tokens"]; value != nil && contracts.ValidChatOutputLimit(value) {
		var number float64
		if err := json.Unmarshal(value, &number); err != nil {
			return err
		}
		r.Options["max_completion_tokens"], _ = json.Marshal(int64(number))
	}
	return nil
}
func (r Request) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	for k, v := range r.Options {
		m[k] = v
	}
	m["model"] = r.Model
	m["messages"] = r.Messages
	if len(r.Tools) > 0 {
		m["tools"] = r.Tools
	}
	if r.Stream {
		m["stream"] = true
	}
	return json.Marshal(m)
}

type Usage struct {
	Unverified    bool            `json:"-"`
	TotalTokens   int64           `json:"total_tokens,omitempty"`
	InputDetails  json.RawMessage `json:"input_details,omitempty"`
	OutputDetails json.RawMessage `json:"output_details,omitempty"`
	InputTokens   int64           `json:"input_tokens"`
	OutputTokens  int64           `json:"output_tokens"`
}
type CandidateExclusion struct {
	ModelID string `json:"model_id"`
	Reason  string `json:"reason"`
	Field   string `json:"field,omitempty"`
}

type Error struct {
	CandidateExclusions          []CandidateExclusion     `json:"candidate_exclusions,omitempty"`
	CandidateExclusionsTruncated bool                     `json:"candidate_exclusions_truncated,omitempty"`
	CapacityChecks               []CapacityCheck          `json:"capacity_checks,omitempty"`
	ChatValidation               *contracts.ChatViolation `json:"chat_validation,omitempty"`
	Field                        string                   `json:"-"`
	HealthExclusionsTruncated    bool                     `json:"health_exclusions_truncated,omitempty"`
	HealthExclusions             []HealthExclusion        `json:"health_exclusions,omitempty"`
	Code                         string                   `json:"code"`
	Message                      string                   `json:"message"`
	Retryable                    bool                     `json:"retryable"`
}

func (e *Error) Error() string        { return e.Code + ": " + e.Message }
func Fail(code, message string) error { return &Error{Code: code, Message: message} }

type PreparedCredential interface {
	Identity() string
	Close() error
}
type Target struct {
	HealthWrite *health.AttemptWrite `json:"-"`
	Prepared    PreparedCredential   `json:"-"`
	Provider    Provider             `json:"-"`
	Model       Model                `json:"-"`
}
type Completion struct {
	ID      string   `json:"id"`
	Created int64    `json:"created"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"-"`
}
type Event = Completion
type Delta = Message
type Choice struct {
	Index        int      `json:"index"`
	Message      *Message `json:"message,omitempty"`
	Delta        *Delta   `json:"delta,omitempty"`
	FinishReason *string  `json:"finish_reason"`
}
type EventStream interface {
	Next(context.Context) (Event, error)
	Close() error
}
type Generator interface {
	Complete(context.Context, Target, Request) (Completion, error)
	Stream(context.Context, Target, Request) (EventStream, error)
}

type DecisionInput struct {
	SelectEffort bool
	Retry        *RetryContext
	Prompt       string
	Candidates   []Model
	Request      Request
}
type Decision struct {
	Effort  string
	ModelID string
	Usage   *Usage
}
type Decider interface {
	Choose(context.Context, DecisionConfig, DecisionInput) (Decision, error)
}

// PrivacyInput returns the complete protocol input, not the reduced projection.
func (r Request) PrivacyInput() json.RawMessage {
	if r.privacyRaw != nil {
		return append(json.RawMessage(nil), r.privacyRaw...)
	}
	if r.raw != nil {
		return append(json.RawMessage(nil), r.raw...)
	}
	b, _ := json.Marshal(r)
	return b
}
func (r *Request) SetPrivacyInput(raw json.RawMessage) {
	r.privacyRaw = append(json.RawMessage(nil), raw...)
}
