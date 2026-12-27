package provider

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func chatTransportRequest(baseURL, model string, body json.RawMessage) *schemas.BifrostPassthroughRequest {
	return &schemas.BifrostPassthroughRequest{
		Model:       model,
		Method:      "POST",
		UpstreamURL: baseURL,
		Path:        "/chat/completions",
		Body:        body,
		SafeHeaders: map[string]string{"Content-Type": "application/json"},
	}
}

func completeResponsesViaChat(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedResponses) (json.RawMessage, error) {
	body, err := buildChatBodyFromResponses(target, p)
	if err != nil {
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	out, failure := client.Passthrough(ctx, schemas.OpenAI, chatTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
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
	return convertChatCompletionToResponses(out.Body, target.Model.ID)
}

func streamResponsesViaChat(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedResponses, release func()) (ResponsesStream, error) {
	body, err := buildChatBodyFromResponses(target, p)
	if err != nil {
		ctx.Cancel()
		release()
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	ch, failure := client.PassthroughStream(ctx, schemas.OpenAI, chatTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
	if ctx.Err() != nil || failure != nil {
		err = anthropicUpstreamError(ctx, failure)
		ctx.Cancel()
		release()
		return nil, err
	}
	return &chatToResponsesStream{
		ctx:       ctx,
		record:    record,
		transport: &nativeTransportReader{ctx: ctx, ch: ch, record: record},
		target:    target,
		release:   release,
		tools:     map[int]*chatToolState{},
	}, nil
}

func completeChatViaResponses(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, r routing.Request) (routing.Completion, error) {
	body, err := buildResponsesBodyFromChat(target, r)
	if err != nil {
		return routing.Completion{}, err
	}
	record := failurecapture.BeginNative(ctx, body)
	out, failure := client.Passthrough(ctx, schemas.OpenAI, nativeResponsesTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
	if ctx.Err() != nil || failure != nil {
		return routing.Completion{}, anthropicUpstreamError(ctx, failure)
	}
	if out == nil {
		return routing.Completion{}, nativeError(502)
	}
	failurecapture.RecordSDKHeaders(record, out.Headers)
	record(out.StatusCode, "application/json", out.Body, "complete")
	if out.StatusCode != 200 {
		err := nativeReportedError(out.StatusCode, out.Body, upstreamSecret(ctx)).(*routing.UpstreamError)
		addUpstreamRequestID(ctx, err.Details, out.Headers)
		err.RetryAfter = retryAfterHeaders(out.Headers)
		return routing.Completion{}, err
	}
	return convertResponsesToChatCompletion(out.Body, target.Model.ID)
}

func streamChatViaResponses(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, r routing.Request, release func()) (routing.EventStream, error) {
	body, err := buildResponsesBodyFromChat(target, r)
	if err != nil {
		ctx.Cancel()
		release()
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	ch, failure := client.PassthroughStream(ctx, schemas.OpenAI, nativeResponsesTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
	if ctx.Err() != nil || failure != nil {
		err = anthropicUpstreamError(ctx, failure)
		ctx.Cancel()
		release()
		return nil, err
	}
	inner := &nativeResponsesStream{
		ctx:       ctx,
		record:    record,
		transport: &nativeTransportReader{ctx: ctx, ch: ch, record: record},
		target:    target,
		release:   release,
	}
	return &responsesToChatStream{
		inner:           inner,
		itemToToolIndex: map[string]int{},
	}, nil
}

type chatToolState struct {
	outputIndex int
	itemID      string
	callID      string
	name        string
	args        strings.Builder
	closed      bool
}

// chatToResponsesStream converts an OpenAI Chat Completions SSE stream into a
// strict Responses API SSE stream, fixing two known Bifrost mux.go defects:
//  1. Empty-argument tools ("") MUST emit arguments.done and output_item.done exactly once.
//  2. finish_reason is buffered until [DONE] + clean EOF so optional trailing usage
//     (including explicit 0) is captured and mid-stream disconnects never emit success.
type chatToResponsesStream struct {
	record       func(int, string, []byte, string)
	ctx          *schemas.BifrostContext
	transport    io.Reader
	scanner      *bufio.Scanner
	zip          *gzip.Reader
	target       routing.Target
	release      func()
	once         sync.Once
	queue        []ResponsesEvent
	seq          int
	respID       string
	created      int64
	started      bool
	msgOpened    bool
	msgClosed    bool
	msgIdx       int
	textIdx      int
	textPartOpen bool
	textBuf      strings.Builder
	refusalBuf   strings.Builder
	tools        map[int]*chatToolState
	toolOrder    []int
	nextOutIdx   int
	finishReason string
	sawDone      bool
	finalized    bool
	usage        *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
	}
	ended bool
}

func (s *chatToResponsesStream) emit(typ string, payload map[string]any) {
	payload["type"] = typ
	payload["sequence_number"] = s.seq
	s.seq++
	b, _ := json.Marshal(payload)
	s.queue = append(s.queue, ResponsesEvent{
		Type:       typ,
		Data:       b,
		Terminal:   typ == "response.completed" || typ == "response.incomplete",
		Incomplete: typ == "response.incomplete",
	})
}

func (s *chatToResponsesStream) ensureStarted(id string, created int64) {
	if s.started {
		return
	}
	s.started = true
	if id == "" {
		id = "resp_stream"
	} else if !strings.HasPrefix(id, "resp_") {
		id = "resp_" + id
	}
	s.respID = id
	s.created = created
	s.emit("response.created", map[string]any{
		"response": map[string]any{
			"id":         s.respID,
			"object":     "response",
			"created_at": s.created,
			"model":      s.target.Model.ID,
			"status":     "in_progress",
			"output":     []any{},
		},
	})
	s.emit("response.in_progress", map[string]any{
		"response": map[string]any{
			"id":         s.respID,
			"object":     "response",
			"created_at": s.created,
			"model":      s.target.Model.ID,
			"status":     "in_progress",
			"output":     []any{},
		},
	})
}

func (s *chatToResponsesStream) ensureMessageOpen() {
	if s.msgOpened {
		return
	}
	s.msgOpened = true
	s.msgIdx = s.nextOutIdx
	s.nextOutIdx++
	s.emit("response.output_item.added", map[string]any{
		"output_index": s.msgIdx,
		"item": map[string]any{
			"id":      "msg_" + s.respID,
			"type":    "message",
			"role":    "assistant",
			"status":  "in_progress",
			"content": []any{},
		},
	})
}

func (s *chatToResponsesStream) ensureTextPartOpen() {
	s.ensureMessageOpen()
	if s.textPartOpen {
		return
	}
	s.textPartOpen = true
	s.textIdx = 0
	s.emit("response.content_part.added", map[string]any{
		"item_id":       "msg_" + s.respID,
		"output_index":  s.msgIdx,
		"content_index": s.textIdx,
		"part": map[string]any{
			"type":        "output_text",
			"text":        "",
			"annotations": []any{},
		},
	})
}

func (s *chatToResponsesStream) finalize() error {
	if s.finalized {
		return nil
	}
	s.finalized = true
	if s.finishReason == "" || !s.sawDone {
		return routing.TemporaryUpstream(routing.Fail("upstream_error", "upstream stream ended without completion"))
	}
	if !s.started {
		s.ensureStarted("", 0)
	}

	output := make([]any, 0, 1+len(s.toolOrder))
	if s.msgOpened && !s.msgClosed {
		s.msgClosed = true
		var parts []any
		if s.textPartOpen {
			fullText := s.textBuf.String()
			s.emit("response.output_text.done", map[string]any{
				"item_id":       "msg_" + s.respID,
				"output_index":  s.msgIdx,
				"content_index": s.textIdx,
				"text":          fullText,
			})
			part := map[string]any{
				"type":        "output_text",
				"text":        fullText,
				"annotations": []any{},
			}
			s.emit("response.content_part.done", map[string]any{
				"item_id":       "msg_" + s.respID,
				"output_index":  s.msgIdx,
				"content_index": s.textIdx,
				"part":          part,
			})
			parts = append(parts, part)
		}
		if s.refusalBuf.Len() > 0 {
			parts = append(parts, map[string]any{
				"type":    "refusal",
				"refusal": s.refusalBuf.String(),
			})
		}
		msgItem := map[string]any{
			"id":      "msg_" + s.respID,
			"type":    "message",
			"role":    "assistant",
			"status":  "completed",
			"content": parts,
		}
		s.emit("response.output_item.done", map[string]any{
			"output_index": s.msgIdx,
			"item":         msgItem,
		})
		output = append(output, msgItem)
	}

	// Close every opened function_call item EXACTLY ONCE, even when arguments == "".
	for _, idx := range s.toolOrder {
		ts := s.tools[idx]
		if ts.closed {
			return nativeError(502)
		}
		ts.closed = true
		fullArgs := ts.args.String()
		s.emit("response.function_call_arguments.done", map[string]any{
			"item_id":      ts.itemID,
			"output_index": ts.outputIndex,
			"arguments":    fullArgs,
		})
		fcItem := map[string]any{
			"id":        ts.itemID,
			"type":      "function_call",
			"call_id":   ts.callID,
			"name":      ts.name,
			"arguments": fullArgs,
			"status":    "completed",
		}
		s.emit("response.output_item.done", map[string]any{
			"output_index": ts.outputIndex,
			"item":         fcItem,
		})
		output = append(output, fcItem)
	}

	status := "completed"
	eventType := "response.completed"
	var incompleteDetails map[string]any
	switch s.finishReason {
	case "stop", "tool_calls":
	case "length":
		status = "incomplete"
		eventType = "response.incomplete"
		incompleteDetails = map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		eventType = "response.incomplete"
		incompleteDetails = map[string]any{"reason": "content_filter"}
	default:
		return nativeError(502)
	}

	resp := map[string]any{
		"id":         s.respID,
		"object":     "response",
		"created_at": s.created,
		"model":      s.target.Model.ID,
		"status":     status,
		"output":     output,
	}
	if incompleteDetails != nil {
		resp["incomplete_details"] = incompleteDetails
	}
	if s.usage != nil {
		resp["usage"] = map[string]any{
			"input_tokens":  s.usage.PromptTokens,
			"output_tokens": s.usage.CompletionTokens,
			"total_tokens":  s.usage.TotalTokens,
		}
	}
	s.emit(eventType, map[string]any{"response": resp})
	return nil
}

func (s *chatToResponsesStream) processChunk(raw []byte) error {
	if string(raw) == "[DONE]" {
		s.sawDone = true
		return nil
	}
	var chunk struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
			Delta        struct {
				Content          *string `json:"content"`
				Refusal          *string `json:"refusal"`
				ReasoningContent *string `json:"reasoning_content"`
				ToolCalls        []struct {
					Index    *int   `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return nativeError(502)
	}
	if len(chunk.Error) > 0 && !isRawNull(chunk.Error) {
		return responsesReportedError(raw, upstreamSecret(s.ctx))
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	s.ensureStarted(chunk.ID, chunk.Created)
	ch := chunk.Choices[0]
	if ch.Delta.ReasoningContent != nil && *ch.Delta.ReasoningContent != "" {
		return routing.Fail("upstream_error", "upstream reasoning_content cannot be mapped to Responses summary")
	}
	if ch.Delta.Content != nil && *ch.Delta.Content != "" {
		s.ensureTextPartOpen()
		s.textBuf.WriteString(*ch.Delta.Content)
		s.emit("response.output_text.delta", map[string]any{
			"item_id":       "msg_" + s.respID,
			"output_index":  s.msgIdx,
			"content_index": s.textIdx,
			"delta":         *ch.Delta.Content,
		})
	}
	if ch.Delta.Refusal != nil && *ch.Delta.Refusal != "" {
		s.ensureMessageOpen()
		s.refusalBuf.WriteString(*ch.Delta.Refusal)
		s.emit("response.refusal.delta", map[string]any{
			"item_id":       "msg_" + s.respID,
			"output_index":  s.msgIdx,
			"content_index": 0,
			"delta":         *ch.Delta.Refusal,
		})
	}
	for _, tc := range ch.Delta.ToolCalls {
		idx := 0
		if tc.Index != nil {
			idx = *tc.Index
		}
		ts, ok := s.tools[idx]
		if !ok {
			callID := tc.ID
			if callID == "" {
				return nativeError(502)
			}
			ts = &chatToolState{
				outputIndex: s.nextOutIdx,
				itemID:      "fc_" + callID,
				callID:      callID,
				name:        tc.Function.Name,
			}
			s.nextOutIdx++
			s.tools[idx] = ts
			s.toolOrder = append(s.toolOrder, idx)
			s.emit("response.output_item.added", map[string]any{
				"output_index": ts.outputIndex,
				"item": map[string]any{
					"id":        ts.itemID,
					"type":      "function_call",
					"call_id":   ts.callID,
					"name":      ts.name,
					"arguments": "",
					"status":    "in_progress",
				},
			})
		} else if ts.name == "" && tc.Function.Name != "" {
			ts.name = tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			ts.args.WriteString(tc.Function.Arguments)
			s.emit("response.function_call_arguments.delta", map[string]any{
				"item_id":      ts.itemID,
				"output_index": ts.outputIndex,
				"delta":        tc.Function.Arguments,
			})
		}
	}
	if ch.FinishReason != nil && *ch.FinishReason != "" {
		s.finishReason = *ch.FinishReason
	}
	return nil
}

func (s *chatToResponsesStream) initScanner() error {
	if s.scanner != nil {
		return nil
	}
	buffered := bufio.NewReader(&messagesBoundedReader{reader: s.transport, remaining: nativeStreamLimit})
	prefix, e := buffered.Peek(2)
	if e != nil {
		return nativeReaderError(e)
	}
	var source io.Reader = buffered
	if prefix[0] == 0x1f && prefix[1] == 0x8b {
		s.zip, e = gzip.NewReader(buffered)
		if e != nil {
			return nativeError(502)
		}
		source = s.zip
	}
	if s.record != nil {
		source = failurecapture.ObserveNativeStream(source, s.record)
	}
	s.scanner = bufio.NewScanner(&nativeBoundedReader{reader: source, remaining: nativeStreamLimit + 1})
	s.scanner.Buffer(make([]byte, 8192), nativeFrameLimit+1)
	return nil
}

func (s *chatToResponsesStream) Next(ctx context.Context) (event ResponsesEvent, err error) {
	if len(s.queue) > 0 {
		ev := s.queue[0]
		s.queue = s.queue[1:]
		if s.ended && len(s.queue) == 0 {
			_ = s.Close()
		}
		return ev, nil
	}
	if s.ended {
		_ = s.Close()
		return event, io.EOF
	}
	stop := context.AfterFunc(ctx, s.ctx.Cancel)
	defer stop()
	defer func() {
		if ctx.Err() != nil {
			err = providerContextError(ctx)
		} else if !s.ended && s.ctx.Err() != nil {
			err = anthropicUpstreamError(s.ctx, nil)
		}
		if err != nil {
			event = ResponsesEvent{}
			s.ended = true
			_ = s.Close()
		}
	}()
	if err = s.initScanner(); err != nil {
		return event, err
	}
	var data strings.Builder
	present := false
	size := 0
	for len(s.queue) == 0 {
		if !s.scanner.Scan() {
			if s.scanner.Err() != nil {
				return event, nativeReaderError(s.scanner.Err())
			}
			if present {
				return event, routing.TemporaryUpstream(routing.Fail("upstream_error", "upstream stream ended with incomplete frame"))
			}
			if err = s.finalize(); err != nil {
				return event, err
			}
			s.ended = true
			if len(s.queue) > 0 {
				ev := s.queue[0]
				s.queue = s.queue[1:]
				if len(s.queue) == 0 {
					_ = s.Close()
				}
				return ev, nil
			}
			_ = s.Close()
			return event, io.EOF
		}
		line := s.scanner.Text()
		size += len(line) + 1
		if size > nativeFrameLimit {
			return event, nativeError(502)
		}
		if line == "" {
			if !present {
				size = 0
				continue
			}
			raw := []byte(data.String())
			data.Reset()
			present = false
			size = 0
			if s.sawDone {
				// Reject trailing data after [DONE].
				return event, nativeError(502)
			}
			if err = s.processChunk(raw); err != nil {
				return event, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			return event, nativeError(502)
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			present = true
		case "event", "id", "retry":
			present = true
		}
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	return ev, nil
}

func (s *chatToResponsesStream) Close() error {
	s.once.Do(func() {
		s.ctx.Cancel()
		if s.record != nil {
			s.record(0, "", nil, "closed")
		}
		if s.zip != nil {
			_ = s.zip.Close()
		}
		s.release()
	})
	return nil
}

// responsesToChatStream converts a Responses API SSE stream into an OpenAI Chat
// Completions EventStream, fixing the Bifrost mux.go:2584-2595, 2649-2652
// parallel tool index bug by maintaining an explicit item_id -> toolIndex map.
type responsesToChatStream struct {
	inner           *nativeResponsesStream
	itemToToolIndex map[string]int
	nextToolIdx     int
	respID          string
	created         int64
	hasToolCalls    bool
	ended           bool
}

func (s *responsesToChatStream) Next(ctx context.Context) (routing.Event, error) {
	if s.ended {
		return routing.Event{}, io.EOF
	}
	for {
		ev, err := s.inner.Next(ctx)
		if err != nil {
			s.ended = true
			return routing.Event{}, err
		}
		if ev.Failed {
			s.ended = true
			if ev.Err != nil {
				return routing.Event{}, ev.Err
			}
			return routing.Event{}, routing.Fail("upstream_error", "upstream response failed")
		}

		switch ev.Type {
		case "response.created":
			var body struct {
				Response struct {
					ID        string `json:"id"`
					CreatedAt int64  `json:"created_at"`
				} `json:"response"`
			}
			if json.Unmarshal(ev.Data, &body) == nil {
				s.respID = body.Response.ID
				s.created = body.Response.CreatedAt
			}
		case "response.output_item.added":
			var body struct {
				Item struct {
					ID               string `json:"id"`
					Type             string `json:"type"`
					CallID           string `json:"call_id"`
					Name             string `json:"name"`
					EncryptedContent string `json:"encrypted_content"`
				} `json:"item"`
			}
			if json.Unmarshal(ev.Data, &body) != nil {
				return routing.Event{}, nativeError(502)
			}
			switch body.Item.Type {
			case "function_call":
				if body.Item.ID == "" || body.Item.CallID == "" {
					return routing.Event{}, nativeError(502)
				}
				idx := s.nextToolIdx
				s.nextToolIdx++
				s.itemToToolIndex[body.Item.ID] = idx
				s.hasToolCalls = true
				return routing.Event{
					ID:      s.respID,
					Created: s.created,
					Choices: []routing.Choice{{
						Index: 0,
						Delta: &routing.Delta{
							Role: "assistant",
							ToolCalls: []routing.ToolCall{{
								Index: &idx,
								ID:    body.Item.CallID, // MUST be call_id, never item.id
								Type:  "function",
								Function: routing.CallFunction{
									Name:      body.Item.Name,
									Arguments: "",
								},
							}},
						},
					}},
				}, nil
			case "message":
				continue
			case "reasoning":
				if body.Item.EncryptedContent != "" {
					return routing.Event{}, routing.Fail("upstream_error", "encrypted reasoning content cannot be converted to Chat Completions")
				}
				continue
			default:
				return routing.Event{}, routing.Fail("upstream_error", "unsupported Responses output item type: "+body.Item.Type)
			}
		case "response.output_text.delta":
			var body struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(ev.Data, &body) != nil {
				return routing.Event{}, nativeError(502)
			}
			encoded, _ := json.Marshal(body.Delta)
			return routing.Event{
				ID:      s.respID,
				Created: s.created,
				Choices: []routing.Choice{{
					Index: 0,
					Delta: &routing.Delta{Role: "assistant", Content: encoded},
				}},
			}, nil
		case "response.refusal.delta":
			var body struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(ev.Data, &body) != nil {
				return routing.Event{}, nativeError(502)
			}
			ref := body.Delta
			return routing.Event{
				ID:      s.respID,
				Created: s.created,
				Choices: []routing.Choice{{
					Index: 0,
					Delta: &routing.Delta{Role: "assistant", Refusal: &ref},
				}},
			}, nil
		case "response.function_call_arguments.delta":
			var body struct {
				ItemID string `json:"item_id"`
				Delta  string `json:"delta"`
			}
			if json.Unmarshal(ev.Data, &body) != nil {
				return routing.Event{}, nativeError(502)
			}
			idx, ok := s.itemToToolIndex[body.ItemID]
			if !ok {
				return routing.Event{}, nativeError(502)
			}
			return routing.Event{
				ID:      s.respID,
				Created: s.created,
				Choices: []routing.Choice{{
					Index: 0,
					Delta: &routing.Delta{
						ToolCalls: []routing.ToolCall{{
							Index: &idx,
							Function: routing.CallFunction{
								Arguments: body.Delta,
							},
						}},
					},
				}},
			}, nil
		case "response.completed", "response.incomplete":
			s.ended = true
			var body struct {
				Response struct {
					ID                string `json:"id"`
					CreatedAt         int64  `json:"created_at"`
					IncompleteDetails *struct {
						Reason string `json:"reason"`
					} `json:"incomplete_details"`
					Output []struct {
						Type             string `json:"type"`
						EncryptedContent string `json:"encrypted_content"`
						Summary          []any  `json:"summary"`
					} `json:"output"`
					Usage *struct {
						InputTokens  int64 `json:"input_tokens"`
						OutputTokens int64 `json:"output_tokens"`
						TotalTokens  int64 `json:"total_tokens"`
					} `json:"usage"`
				} `json:"response"`
			}
			if json.Unmarshal(ev.Data, &body) != nil {
				return routing.Event{}, nativeError(502)
			}
			for _, item := range body.Response.Output {
				if item.Type == "reasoning" && (item.EncryptedContent != "" || len(item.Summary) > 0) {
					return routing.Event{}, routing.Fail("upstream_error", "reasoning ciphertext or summary cannot be converted to Chat Completions")
				}
			}
			finish := "stop"
			if ev.Type == "response.incomplete" {
				if body.Response.IncompleteDetails != nil && body.Response.IncompleteDetails.Reason == "content_filter" {
					finish = "content_filter"
				} else {
					finish = "length"
				}
			} else if s.hasToolCalls {
				finish = "tool_calls"
			}
			out := routing.Event{
				ID:      body.Response.ID,
				Created: body.Response.CreatedAt,
				Choices: []routing.Choice{{
					Index:        0,
					Delta:        &routing.Delta{},
					FinishReason: &finish,
				}},
			}
			if body.Response.Usage != nil {
				out.Usage = &routing.Usage{
					InputTokens:  body.Response.Usage.InputTokens,
					OutputTokens: body.Response.Usage.OutputTokens,
					TotalTokens:  body.Response.Usage.TotalTokens,
				}
			}
			return out, nil
		default:
			// Ignore benign lifecycle events (response.in_progress, output_item.done,
			// content_part.added/done, output_text.done, function_call_arguments.done).
			continue
		}
	}
}

func (s *responsesToChatStream) Close() error { return s.inner.Close() }
