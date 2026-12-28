package httptransport

import (
	"context"
	"encoding/json"
	"io"

	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// responsesSemanticEvent determines whether an SSE event commits the stream.
// Leading lifecycle events (response.created, response.in_progress, empty item/part
// additions) are buffered until semantic output arrives so pre-commit fallback
// exposes only a single response.id and monotonic sequence_number.
func responsesSemanticEvent(e provider.ResponsesEvent) bool {
	if e.Terminal || e.Failed || e.Incomplete {
		return true
	}
	switch e.Type {
	case "response.created", "response.in_progress", "response.queued", "keepalive":
		return false
	case "response.output_item.added":
		var body struct {
			Item struct {
				Type    string            `json:"type"`
				Content []json.RawMessage `json:"content"`
				Summary []json.RawMessage `json:"summary"`
			} `json:"item"`
		}
		if json.Unmarshal(e.Data, &body) != nil {
			return true
		}
		if body.Item.Type == "message" && len(body.Item.Content) == 0 {
			return false
		}
		if body.Item.Type == "reasoning" && len(body.Item.Content) == 0 && len(body.Item.Summary) == 0 {
			return false
		}
		return true
	case "response.content_part.added":
		var body struct {
			Part struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"part"`
		}
		if json.Unmarshal(e.Data, &body) != nil {
			return true
		}
		if (body.Part.Type == "output_text" || body.Part.Type == "reasoning_text") && body.Part.Text == "" {
			return false
		}
		return true
	case "response.reasoning_summary_part.added":
		var body struct {
			Part struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"part"`
		}
		if json.Unmarshal(e.Data, &body) != nil {
			return true
		}
		if body.Part.Type == "summary_text" && body.Part.Text == "" {
			return false
		}
		return true
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.refusal.delta":
		var body struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(e.Data, &body) != nil {
			return true
		}
		return body.Delta != ""
	default:
		return true
	}
}

type replayResponses struct {
	events []provider.ResponsesEvent
	source provider.ResponsesStream
	ended  bool
}

func (s *replayResponses) Next(ctx context.Context) (provider.ResponsesEvent, error) {
	if len(s.events) > 0 {
		e := s.events[0]
		s.events = s.events[1:]
		return e, nil
	}
	if s.ended {
		return provider.ResponsesEvent{}, io.EOF
	}
	return s.source.Next(ctx)
}

func (s *replayResponses) Close() error { return s.source.Close() }

func prepareResponsesStream(ctx context.Context, source provider.ResponsesStream) (provider.ResponsesStream, error) {
	out := &replayResponses{source: source}
	var budget preambleBudget
	terminal := false
	for {
		e, err := source.Next(ctx)
		if err == io.EOF {
			if !terminal {
				return nil, routing.TemporaryUpstream(routing.Fail("upstream_error", "stream ended without completion"))
			}
			out.ended = true
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		// Pre-commit upstream failure events can trigger Auto Fallback only when
		// the sanitized error itself is eligible (not client/parameter errors).
		if e.Failed {
			if e.Err != nil {
				return nil, e.Err
			}
			return nil, routing.Fail("upstream_error", "upstream response failed")
		}
		if responsesSemanticEvent(e) {
			out.events = append(out.events, e)
			return out, nil
		}
		if err = budget.add(len(e.Data) + len(e.Type) + 16); err != nil {
			return nil, err
		}
		out.events = append(out.events, e)
		terminal = e.Terminal
	}
}
