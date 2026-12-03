package provider

import (
	"context"
	"sort"
	"sync"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const signatureRedactionCountLimit = 64
const signatureRedactionBytesLimit = 64 << 10

type signatureRedactionKey struct{}

// Signatures remain opaque on the generation wire. Remember only a bounded
// set for sanitizing upstream diagnostics, which may echo them without labels.
// If the set cannot be represented completely, omit diagnostic text instead
// of exposing the signatures that did not fit. Generation remains unaffected.
type signatureRedaction struct {
	mu       sync.Mutex
	values   map[string]struct{}
	bytes    int
	overflow bool
}

func (s *signatureRedaction) add(extra *routing.GoogleExtraContent) bool {
	if extra == nil || extra.Google.ThoughtSignature == "" {
		return true
	}
	value := extra.Google.ThoughtSignature
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overflow {
		return false
	}
	if _, ok := s.values[value]; ok {
		return true
	}
	if len(s.values) >= signatureRedactionCountLimit || len(value) > signatureRedactionBytesLimit-s.bytes {
		s.overflow = true
		s.values = nil
		return false
	}
	if s.values == nil {
		s.values = make(map[string]struct{})
	}
	s.values[value] = struct{}{}
	s.bytes += len(value)
	return true
}

func withSignatureRedaction(ctx context.Context, request routing.Request) context.Context {
	state := &signatureRedaction{}
	for _, message := range request.Messages {
		if !state.add(message.ExtraContent) {
			break
		}
		for _, call := range message.ToolCalls {
			if !state.add(call.ExtraContent) {
				return context.WithValue(ctx, signatureRedactionKey{}, state)
			}
		}
	}
	return context.WithValue(ctx, signatureRedactionKey{}, state)
}

func upstreamRedactionSecrets(ctx context.Context) ([]string, bool) {
	secrets := []string{upstreamSecret(ctx)}
	state, _ := ctx.Value(signatureRedactionKey{}).(*signatureRedaction)
	if state == nil {
		return secrets, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.overflow {
		return nil, true
	}
	for value := range state.values {
		secrets = append(secrets, value)
	}
	// Redact longer values first, including an API key that overlaps a signature.
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return secrets, false
}

func sanitizeProviderUpstream(ctx context.Context, raw any) *routing.UpstreamDetails {
	secrets, overflow := upstreamRedactionSecrets(ctx)
	if overflow {
		return &routing.UpstreamDetails{Body: "[upstream error details omitted: signature redaction limit exceeded]", Truncated: true}
	}
	return routing.SanitizeUpstream(raw, secrets...)
}

type signatureResponseMessage struct {
	ExtraContent *routing.GoogleExtraContent `json:"extra_content"`
	ToolCalls    []struct {
		ExtraContent *routing.GoogleExtraContent `json:"extra_content"`
	} `json:"tool_calls"`
}

type signatureErrorEnvelope struct {
	Error   map[string]any `json:"error"`
	Choices []struct {
		Message *signatureResponseMessage `json:"message"`
		Delta   *signatureResponseMessage `json:"delta"`
	} `json:"choices"`
}

func (s *signatureRedaction) observe(frame signatureErrorEnvelope) {
	for _, choice := range frame.Choices {
		for _, message := range []*signatureResponseMessage{choice.Message, choice.Delta} {
			if message == nil {
				continue
			}
			if !s.add(message.ExtraContent) {
				return
			}
			for _, call := range message.ToolCalls {
				if !s.add(call.ExtraContent) {
					return
				}
			}
		}
	}
}
