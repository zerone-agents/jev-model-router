package provider

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type ResponsesEvent struct {
	Type       string
	Data       json.RawMessage
	Terminal   bool
	Failed     bool
	Incomplete bool
}

type ResponsesStream interface {
	Next(context.Context) (ResponsesEvent, error)
	Close() error
}

func nativeResponsesTransportRequest(baseURL, model string, body json.RawMessage) *schemas.BifrostPassthroughRequest {
	return &schemas.BifrostPassthroughRequest{
		Model:       model,
		Method:      "POST",
		UpstreamURL: baseURL,
		Path:        "/responses",
		Body:        body,
		SafeHeaders: map[string]string{"Content-Type": "application/json"},
	}
}

func (g *bifrostGenerator) completeResponses(ctx context.Context, t routing.Target, p *PreparedResponses) (json.RawMessage, error) {
	if err := p.Check(t); err != nil {
		return nil, err
	}
	client, release, secret, err := g.acquire(t)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx = failurecapture.WithUpstreamOrigin(ctx, t.Provider.BaseURL)
	ctx = context.WithValue(ctx, upstreamSecretKey{}, secret)
	bc := schemas.NewBifrostContext(ctx, time.Time{})
	defer bc.Cancel()
	bc.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, true)
	bc.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	return completeNativeResponses(bc, client, t, p)
}

func (g *bifrostGenerator) streamResponses(ctx context.Context, t routing.Target, p *PreparedResponses) (ResponsesStream, error) {
	if err := p.Check(t); err != nil {
		return nil, err
	}
	client, release, secret, err := g.acquire(t)
	if err != nil {
		return nil, err
	}
	ctx = failurecapture.WithUpstreamOrigin(ctx, t.Provider.BaseURL)
	ctx = context.WithValue(ctx, upstreamSecretKey{}, secret)
	bc := schemas.NewBifrostContext(ctx, time.Time{})
	bc.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, true)
	bc.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	return streamNativeResponses(bc, client, t, p, release)
}

func completeNativeResponses(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, prepared *PreparedResponses) (json.RawMessage, error) {
	body, err := prepared.nativeBody(target)
	if err != nil {
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	out, failure := client.Passthrough(ctx, schemas.OpenAI, nativeResponsesTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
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
	return rewriteResponsesModel(out.Body, target.Model.ID)
}

func rewriteResponsesModel(raw json.RawMessage, externalModel string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, nativeError(502)
	}
	encodedModel, _ := json.Marshal(externalModel)
	if _, ok := fields["model"]; ok {
		fields["model"] = encodedModel
	}
	if respRaw, ok := fields["response"]; ok && !isRawNull(respRaw) {
		var respFields map[string]json.RawMessage
		if json.Unmarshal(respRaw, &respFields) == nil && respFields != nil {
			if _, hasModel := respFields["model"]; hasModel {
				respFields["model"] = encodedModel
				fields["response"], _ = json.Marshal(respFields)
			}
		}
	}
	return json.Marshal(fields)
}

type nativeResponsesStream struct {
	record    func(int, string, []byte, string)
	ctx       *schemas.BifrostContext
	transport io.Reader
	scanner   *bufio.Scanner
	zip       *gzip.Reader
	target    routing.Target
	release   func()
	once      sync.Once
	ended     bool
	terminal  bool
	frames    int
}

func streamNativeResponses(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedResponses, release func()) (ResponsesStream, error) {
	body, err := p.nativeBody(target)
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
	return &nativeResponsesStream{
		ctx:       ctx,
		record:    record,
		transport: &nativeTransportReader{ctx: ctx, ch: ch, record: record},
		target:    target,
		release:   release,
	}, nil
}

func (s *nativeResponsesStream) Close() error {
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

func (s *nativeResponsesStream) Next(ctx context.Context) (event ResponsesEvent, err error) {
	if s.ended {
		return event, io.EOF
	}
	stop := context.AfterFunc(ctx, s.ctx.Cancel)
	defer stop()
	defer func() {
		if ctx.Err() != nil {
			err = providerContextError(ctx)
		} else if s.ctx.Err() != nil {
			err = anthropicUpstreamError(s.ctx, nil)
		}
		if err != nil {
			event = ResponsesEvent{}
			s.ended = true
			_ = s.Close()
		} else if event.Terminal {
			s.terminal = true
			s.ended = true
			_ = s.Close()
		}
	}()
	if ctx.Err() != nil {
		return event, providerContextError(ctx)
	}
	if s.ctx.Err() != nil {
		return event, anthropicUpstreamError(s.ctx, nil)
	}
	if s.scanner == nil {
		buffered := bufio.NewReader(&messagesBoundedReader{reader: s.transport, remaining: nativeStreamLimit})
		prefix, e := buffered.Peek(2)
		if e != nil {
			return event, nativeReaderError(e)
		}
		var source io.Reader = buffered
		if prefix[0] == 0x1f && prefix[1] == 0x8b {
			s.zip, e = gzip.NewReader(buffered)
			if e != nil {
				return event, nativeError(502)
			}
			source = s.zip
		}
		if s.record != nil {
			source = failurecapture.ObserveNativeStream(source, s.record)
		}
		s.scanner = bufio.NewScanner(&nativeBoundedReader{reader: source, remaining: nativeStreamLimit + 1})
		s.scanner.Buffer(make([]byte, 8192), nativeFrameLimit+1)
	}

	typ, raw, err := s.readEvent()
	if err != nil {
		return event, err
	}
	if typ == "" {
		var env struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &env)
		typ = env.Type
	}
	rewritten, err := rewriteResponsesModel(raw, s.target.Model.ID)
	if err != nil {
		return event, err
	}
	switch typ {
	case "response.completed":
		return ResponsesEvent{Type: typ, Data: rewritten, Terminal: true}, nil
	case "response.incomplete":
		return ResponsesEvent{Type: typ, Data: rewritten, Terminal: true, Incomplete: true}, nil
	case "response.failed":
		return ResponsesEvent{Type: typ, Data: rewritten, Terminal: true, Failed: true}, nil
	case "error":
		return ResponsesEvent{Type: typ, Data: rewritten, Terminal: true, Failed: true}, nil
	default:
		return ResponsesEvent{Type: typ, Data: rewritten}, nil
	}
}

func (s *nativeResponsesStream) readEvent() (string, []byte, error) {
	typ := ""
	var data strings.Builder
	present := false
	size := 0
	for s.scanner.Scan() {
		line := s.scanner.Text()
		size += len(line) + 1
		if size > nativeFrameLimit {
			return "", nil, nativeError(502)
		}
		if line == "" {
			if !present {
				size = 0
				continue
			}
			raw := []byte(data.String())
			if len(raw) == 0 || !json.Valid(raw) {
				return "", nil, nativeError(502)
			}
			s.frames++
			if s.frames > maxMessagesStreamFrames {
				return "", nil, nativeError(502)
			}
			return typ, raw, nil
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			return "", nil, nativeError(502)
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			if typ != "" {
				return "", nil, nativeError(502)
			}
			typ = value
			present = true
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			present = true
		case "id", "retry":
			present = true
		default:
			return "", nil, nativeError(502)
		}
	}
	if s.scanner.Err() != nil {
		return "", nil, nativeReaderError(s.scanner.Err())
	}
	if present {
		return "", nil, routing.TemporaryUpstream(routing.Fail("upstream_error", "upstream stream ended with incomplete frame"))
	}
	if !s.terminal {
		return "", nil, routing.TemporaryUpstream(routing.Fail("upstream_error", "upstream stream ended without completion"))
	}
	return "", nil, io.EOF
}
