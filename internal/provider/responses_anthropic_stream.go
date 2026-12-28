package provider

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func completeResponsesViaAnthropic(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedResponses) (json.RawMessage, error) {
	body, err := buildAnthropicBodyFromResponses(target, p)
	if err != nil {
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	out, failure := client.Passthrough(ctx, schemas.Anthropic, nativeMessagesTransportRequest(target.Model.UpstreamName, body))
	if ctx.Err() != nil || failure != nil {
		return nil, anthropicUpstreamError(ctx, failure)
	}
	if out == nil {
		return nil, nativeError(502)
	}
	failurecapture.RecordSDKHeaders(record, out.Headers)
	record(out.StatusCode, "application/json", out.Body, "complete")
	if out.StatusCode != 200 {
		err := nativeReportedError(out.StatusCode, out.Body, upstreamSecret(ctx)).(*routing.UpstreamError)
		addUpstreamRequestID(ctx, err.Details, out.Headers)
		err.RetryAfter = retryAfterHeaders(out.Headers)
		return nil, err
	}
	return convertAnthropicToResponses(out.Body, target.Model.ID)
}

func streamResponsesViaAnthropic(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedResponses, release func()) (ResponsesStream, error) {
	body, err := buildAnthropicBodyFromResponses(target, p)
	if err != nil {
		ctx.Cancel()
		release()
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	raw, failure := client.PassthroughStream(ctx, schemas.Anthropic, nativeMessagesTransportRequest(target.Model.UpstreamName, body))
	if failure != nil {
		err := anthropicUpstreamError(ctx, failure)
		ctx.Cancel()
		release()
		return nil, err
	}
	s := &anthropicToResponsesStream{
		ctx:           ctx,
		transport:     &nativeTransportReader{ctx: ctx, ch: raw, record: record},
		record:        record,
		externalModel: target.Model.ID,
		secret:        upstreamSecret(ctx),
		release:       release,
		createdAt:     time.Now().Unix(),
		openIndex:     -1,
		seenToolIDs:   map[string]bool{},
	}
	return s, nil
}

type anthropicStreamBlock struct {
	typ           string
	id            string
	name          string
	itemID        string
	outputIndex   int
	textBuf       strings.Builder
	argBuf        strings.Builder
	startEmptyObj bool
	hasStartObj   bool
	startObjRaw   string
}

type anthropicToResponsesStream struct {
	ctx       *schemas.BifrostContext
	transport *nativeTransportReader
	record    func(int, string, []byte, string)
	reader    interface {
		ReadEvent() (string, []byte, error)
	}
	zip           *gzip.Reader
	externalModel string
	secret        string
	release       func()
	once          sync.Once

	started         bool
	stopped         bool
	finished        bool
	msgID           string
	respID          string
	createdAt       int64
	seq             int
	stopReason      string
	usage           anthropicToResponsesUsage
	hasUsage        bool
	openIndex       int
	blocks          []*anthropicStreamBlock
	outputItems     []any
	seenToolIDs     map[string]bool
	toolCount       int
	hasNonEmptyText bool

	pending []ResponsesEvent
}

func (s *anthropicToResponsesStream) initReader() error {
	if s.reader != nil {
		return nil
	}
	buffered := bufio.NewReader(&nativeBoundedReader{reader: s.transport, remaining: nativeStreamLimit + 1})
	prefix, err := buffered.Peek(2)
	if err != nil {
		return nativeReaderError(err)
	}
	var source io.Reader = buffered
	if prefix[0] == 0x1f && prefix[1] == 0x8b {
		z, err := gzip.NewReader(buffered)
		if err != nil {
			return nativeError(502)
		}
		s.zip = z
		source = z
	}
	s.reader = newAnthropicSSEEventReader(failurecapture.ObserveNativeStream(source, s.record), s.accept)
	return nil
}

func (s *anthropicToResponsesStream) emit(typ string, payload map[string]any, terminal, incomplete bool) {
	payload["type"] = typ
	payload["sequence_number"] = s.seq
	s.seq++
	b, _ := json.Marshal(payload)
	s.pending = append(s.pending, ResponsesEvent{
		Type:       typ,
		Data:       b,
		Terminal:   terminal,
		Incomplete: incomplete,
	})
}

func (s *anthropicToResponsesStream) baseResponse(status, incompleteReason string, output []any) map[string]any {
	resp := map[string]any{
		"id":                  s.respID,
		"object":              "response",
		"created_at":          s.createdAt,
		"status":              status,
		"model":               s.externalModel,
		"output":              output,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
		"store":               false,
	}
	if incompleteReason != "" {
		resp["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	return resp
}

func (s *anthropicToResponsesStream) accept(typ string, raw []byte) error {
	if jsoncheck.RejectDuplicateKeys(raw) != nil {
		return nativeError(502)
	}
	var event struct {
		Type    string `json:"type"`
		Message *struct {
			ID      string          `json:"id"`
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content []nativeBlock   `json:"content"`
			Stop    string          `json:"stop_reason"`
			Usage   json.RawMessage `json:"usage"`
		} `json:"message"`
		Index *int         `json:"index"`
		Block *nativeBlock `json:"content_block"`
		Delta struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
			JSON *string `json:"partial_json"`
			Stop *string `json:"stop_reason"`
		} `json:"delta"`
		Usage json.RawMessage `json:"usage"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &event) != nil || event.Type != typ {
		return nativeError(502)
	}
	switch typ {
	case "error":
		return nativeReportedEventError(event.Error.Type, raw, s.secret)
	case "ping":
		return nil
	case "message_start":
		if s.started || event.Message == nil || event.Message.ID == "" || event.Message.Type != "message" || event.Message.Role != "assistant" || len(event.Message.Content) > 0 || event.Message.Stop != "" {
			return nativeError(502)
		}
		s.started = true
		s.msgID = event.Message.ID
		s.respID = "resp_" + s.msgID
		if len(event.Message.Usage) > 0 && !isRawNull(event.Message.Usage) {
			s.hasUsage = true
			if err := s.usage.apply(event.Message.Usage); err != nil {
				return err
			}
		}
		base := s.baseResponse("in_progress", "", []any{})
		s.emit("response.created", map[string]any{"response": base}, false, false)
		s.emit("response.in_progress", map[string]any{"response": base}, false, false)
		return nil

	case "content_block_start":
		if !s.started || s.stopped || s.stopReason != "" || s.openIndex != -1 || event.Index == nil || *event.Index != len(s.blocks) || event.Block == nil {
			return nativeError(502)
		}
		b := event.Block
		outIdx := len(s.blocks)
		switch b.Type {
		case "text":
			if b.Text == nil {
				return nativeError(502)
			}
			if strings.TrimSpace(*b.Text) != "" {
				s.hasNonEmptyText = true
			}
			itemID := fmt.Sprintf("msg_%s_%d", s.msgID, outIdx)
			sb := &anthropicStreamBlock{
				typ:         "text",
				itemID:      itemID,
				outputIndex: outIdx,
			}
			s.blocks = append(s.blocks, sb)
			s.openIndex = outIdx
			s.emit("response.output_item.added", map[string]any{
				"output_index": outIdx,
				"item": map[string]any{
					"id":      itemID,
					"type":    "message",
					"role":    "assistant",
					"status":  "in_progress",
					"content": []any{},
				},
			}, false, false)
			s.emit("response.content_part.added", map[string]any{
				"item_id":       itemID,
				"output_index":  outIdx,
				"content_index": 0,
				"part": map[string]any{
					"type":        "output_text",
					"text":        "",
					"annotations": []any{},
				},
			}, false, false)
			if *b.Text != "" {
				sb.textBuf.WriteString(*b.Text)
				s.emit("response.output_text.delta", map[string]any{
					"item_id":       itemID,
					"output_index":  outIdx,
					"content_index": 0,
					"delta":         *b.Text,
				}, false, false)
			}
			return nil

		case "tool_use":
			if b.ID == "" || b.Name == "" || s.seenToolIDs[b.ID] {
				return nativeError(502)
			}
			sb := &anthropicStreamBlock{
				typ:         "tool_use",
				id:          b.ID,
				name:        b.Name,
				itemID:      "fc_" + b.ID,
				outputIndex: outIdx,
			}
			trimmedIn := bytes.TrimSpace(b.Input)
			if len(trimmedIn) > 0 && !isRawNull(trimmedIn) {
				compact, err := parseStrictJSONObjectRaw(trimmedIn, "tool_use.input")
				if err != nil {
					return nativeError(502)
				}
				if string(compact) == "{}" {
					sb.startEmptyObj = true
				} else {
					sb.hasStartObj = true
					sb.startObjRaw = string(compact)
				}
			}
			s.seenToolIDs[b.ID] = true
			s.toolCount++
			s.blocks = append(s.blocks, sb)
			s.openIndex = outIdx
			s.emit("response.output_item.added", map[string]any{
				"output_index": outIdx,
				"item": map[string]any{
					"id":        sb.itemID,
					"type":      "function_call",
					"call_id":   sb.id,
					"name":      sb.name,
					"arguments": "",
					"status":    "in_progress",
				},
			}, false, false)
			return nil

		default:
			// Reject thinking, redacted_thinking, server_tool_use, tool_result, unknown blocks.
			return nativeError(502)
		}

	case "content_block_delta":
		if !s.started || s.stopped || s.stopReason != "" || s.openIndex == -1 || event.Index == nil || *event.Index != s.openIndex {
			return nativeError(502)
		}
		sb := s.blocks[s.openIndex]
		switch sb.typ {
		case "text":
			if event.Delta.Type != "text_delta" || event.Delta.Text == nil {
				return nativeError(502)
			}
			if *event.Delta.Text != "" {
				if strings.TrimSpace(*event.Delta.Text) != "" {
					s.hasNonEmptyText = true
				}
				sb.textBuf.WriteString(*event.Delta.Text)
				s.emit("response.output_text.delta", map[string]any{
					"item_id":       sb.itemID,
					"output_index":  sb.outputIndex,
					"content_index": 0,
					"delta":         *event.Delta.Text,
				}, false, false)
			}
			return nil

		case "tool_use":
			if event.Delta.Type != "input_json_delta" || event.Delta.JSON == nil {
				return nativeError(502)
			}
			if sb.hasStartObj && *event.Delta.JSON != "" {
				return nativeError(502)
			}
			if *event.Delta.JSON != "" {
				sb.argBuf.WriteString(*event.Delta.JSON)
				s.emit("response.function_call_arguments.delta", map[string]any{
					"item_id":      sb.itemID,
					"output_index": sb.outputIndex,
					"delta":        *event.Delta.JSON,
				}, false, false)
			}
			return nil

		default:
			return nativeError(502)
		}

	case "content_block_stop":
		if !s.started || s.stopped || s.openIndex == -1 || event.Index == nil || *event.Index != s.openIndex {
			return nativeError(502)
		}
		sb := s.blocks[s.openIndex]
		s.openIndex = -1
		switch sb.typ {
		case "text":
			finalText := sb.textBuf.String()
			s.emit("response.output_text.done", map[string]any{
				"item_id":       sb.itemID,
				"output_index":  sb.outputIndex,
				"content_index": 0,
				"text":          finalText,
			}, false, false)
			part := map[string]any{
				"type":        "output_text",
				"text":        finalText,
				"annotations": []any{},
			}
			s.emit("response.content_part.done", map[string]any{
				"item_id":       sb.itemID,
				"output_index":  sb.outputIndex,
				"content_index": 0,
				"part":          part,
			}, false, false)
			item := map[string]any{
				"id":      sb.itemID,
				"type":    "message",
				"role":    "assistant",
				"status":  "completed",
				"content": []any{part},
			}
			s.emit("response.output_item.done", map[string]any{
				"output_index": sb.outputIndex,
				"item":         item,
			}, false, false)
			s.outputItems = append(s.outputItems, item)
			return nil

		case "tool_use":
			var finalArgs string
			switch {
			case sb.hasStartObj:
				finalArgs = sb.startObjRaw
			case sb.argBuf.Len() == 0:
				// Only allow finalizing as "{}" when the upstream explicitly confirmed
				// an empty object input in content_block_start.
				if !sb.startEmptyObj {
					return nativeError(502)
				}
				finalArgs = "{}"
			default:
				rawArgs := sb.argBuf.String()
				// Strictly validate: reject incomplete JSON (e.g. "{"), duplicate keys,
				// and non-object JSON. Never turn truncated JSON into "{}".
				compact, err := parseStrictJSONObjectRaw([]byte(rawArgs), "tool_use.input")
				if err != nil {
					return nativeError(502)
				}
				finalArgs = string(compact)
			}
			s.emit("response.function_call_arguments.done", map[string]any{
				"item_id":      sb.itemID,
				"output_index": sb.outputIndex,
				"name":         sb.name,
				"arguments":    finalArgs,
			}, false, false)
			item := map[string]any{
				"id":        sb.itemID,
				"type":      "function_call",
				"call_id":   sb.id,
				"name":      sb.name,
				"arguments": finalArgs,
				"status":    "completed",
			}
			s.emit("response.output_item.done", map[string]any{
				"output_index": sb.outputIndex,
				"item":         item,
			}, false, false)
			s.outputItems = append(s.outputItems, item)
			return nil

		default:
			return nativeError(502)
		}

	case "message_delta":
		if !s.started || s.stopped || s.openIndex != -1 {
			return nativeError(502)
		}
		if event.Delta.Stop != nil && *event.Delta.Stop != "" {
			if _, _, err := mapAnthropicStopReasonToResponses(*event.Delta.Stop); err != nil {
				return err
			}
			if s.stopReason != "" && s.stopReason != *event.Delta.Stop {
				return nativeError(502)
			}
			s.stopReason = *event.Delta.Stop
		}
		if len(event.Usage) > 0 && !isRawNull(event.Usage) {
			s.hasUsage = true
			if err := s.usage.applyDelta(event.Usage); err != nil {
				return err
			}
		}
		return nil

	case "message_stop":
		if !s.started || s.stopped || s.openIndex != -1 || s.stopReason == "" {
			return nativeError(502)
		}
		if s.stopReason == "tool_use" && s.toolCount == 0 {
			return nativeError(502)
		}
		if s.stopReason == "refusal" && !s.hasNonEmptyText {
			return nativeError(502)
		}
		if len(s.outputItems) == 0 {
			return nativeError(502)
		}
		s.stopped = true
		return nil

	default:
		return nativeError(502)
	}
}

func (s *anthropicToResponsesStream) buildTerminalEvent() (ResponsesEvent, error) {
	status, incompleteReason, err := mapAnthropicStopReasonToResponses(s.stopReason)
	if err != nil {
		return ResponsesEvent{}, err
	}
	resp := s.baseResponse(status, incompleteReason, s.outputItems)
	if s.hasUsage {
		u, err := s.usage.build()
		if err != nil {
			return ResponsesEvent{}, err
		}
		resp["usage"] = u
	}
	eventType := "response.completed"
	incomplete := false
	if status == "incomplete" {
		eventType = "response.incomplete"
		incomplete = true
	}
	payload := map[string]any{
		"type":            eventType,
		"sequence_number": s.seq,
		"response":        resp,
	}
	s.seq++
	b, _ := json.Marshal(payload)
	return ResponsesEvent{
		Type:       eventType,
		Data:       b,
		Terminal:   true,
		Incomplete: incomplete,
	}, nil
}

func (s *anthropicToResponsesStream) Next(ctx context.Context) (ResponsesEvent, error) {
	for {
		if len(s.pending) > 0 {
			e := s.pending[0]
			s.pending = s.pending[1:]
			return e, nil
		}
		if s.finished {
			return ResponsesEvent{}, io.EOF
		}
		if ctx.Err() != nil {
			return ResponsesEvent{}, anthropicUpstreamError(s.ctx, nil)
		}
		if err := s.initReader(); err != nil {
			return ResponsesEvent{}, err
		}
		_, _, err := s.reader.ReadEvent()
		if err == io.EOF {
			if !s.stopped {
				return ResponsesEvent{}, nativeError(502)
			}
			// Emit the success terminal only after anthropicUpstreamReader confirmed
			// clean EOF following message_stop (no trailing frames or errors).
			term, err := s.buildTerminalEvent()
			if err != nil {
				return ResponsesEvent{}, err
			}
			s.finished = true
			return term, nil
		}
		if err != nil {
			return ResponsesEvent{}, err
		}
	}
}

func (s *anthropicToResponsesStream) Close() error {
	s.once.Do(func() {
		if s.zip != nil {
			_ = s.zip.Close()
		}
		if s.record != nil {
			s.record(0, "", nil, "closed")
		}
		s.ctx.Cancel()
		if s.release != nil {
			s.release()
		}
	})
	return nil
}
