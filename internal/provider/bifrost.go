package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

type clientEntry struct {
	client *bifrost.Bifrost
	active int
	last   time.Time
}
type bifrostGenerator struct {
	health  *health.Service
	resolve func(string) ([]byte, error)
	mu      sync.Mutex
	clients map[[32]byte]*clientEntry
	closed  bool
}

func New(resolve func(string) ([]byte, error)) (routing.Generator, error) {
	return &bifrostGenerator{resolve: resolve, clients: map[[32]byte]*clientEntry{}}, nil
}
func (g *bifrostGenerator) acquire(t routing.Target) (*bifrost.Bifrost, func(), string, error) {
	proxy, e := t.Provider.CanonicalProxyURL()
	if e != nil {
		return nil, nil, "", e
	}
	key, e := g.credential(t)
	if e != nil {
		return nil, nil, "", routing.Fail("config_missing", "provider credential unavailable")
	}
	baseURL := t.Provider.Endpoint()
	// External credential references can resolve to arbitrary bytes. Encode the
	// credential as bytes, preserving distinctions JSON strings would replace.
	encodedIdentity, _ := json.Marshal(struct {
		Transport  [4]string
		Credential []byte
	}{[4]string{string(t.Provider.EffectiveProtocol()), baseURL, "v1:timeout300:concurrency8:retries0", proxy}, key})
	identity := sha256.Sum256(encodedIdentity)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, nil, "", routing.Fail("upstream_error", "generation service stopped")
	}
	entry := g.clients[identity]
	if entry == nil {
		if len(g.clients) >= 16 {
			var victim [32]byte
			var oldest *clientEntry
			for k, v := range g.clients {
				if v.active == 0 && (oldest == nil || v.last.Before(oldest.last)) {
					victim = k
					oldest = v
				}
			}
			if oldest == nil {
				return nil, nil, "", routing.ErrGenerationCapacity
			}
			delete(g.clients, victim)
			oldest.client.Shutdown()
		}
		c, e := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: fixedAccount{url: baseURL, key: string(key), proxy: proxy, protocol: t.Provider.EffectiveProtocol()}, Logger: quietLogger{}, InitialPoolSize: 8})
		if e != nil {
			return nil, nil, "", routing.Fail("upstream_error", "generation initialization failed")
		}
		entry = &clientEntry{client: c}
		g.clients[identity] = entry
	}
	entry.active++
	return entry.client, func() { g.mu.Lock(); entry.active--; entry.last = time.Now(); g.mu.Unlock() }, string(key), nil
}
func (g *bifrostGenerator) Close() error {
	g.mu.Lock()
	g.closed = true
	clients := g.clients
	g.clients = map[[32]byte]*clientEntry{}
	g.mu.Unlock()
	for _, e := range clients {
		e.client.Shutdown()
	}
	return nil
}
func (g *bifrostGenerator) complete(ctx context.Context, t routing.Target, r routing.Request) (routing.Completion, error) {
	if e := Check(t, r); e != nil {
		return routing.Completion{}, e
	}
	client, release, secret, e := g.acquire(t)
	if e != nil {
		return routing.Completion{}, e
	}
	defer release()
	ctx = failurecapture.WithUpstreamOrigin(ctx, t.Provider.BaseURL)
	ctx = context.WithValue(ctx, upstreamSecretKey{}, secret)
	ctx = withSignatureRedaction(ctx, r)
	bc := schemas.NewBifrostContext(ctx, time.Time{})
	defer bc.Cancel()
	bc.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, true)
	bc.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	if t.Provider.EffectiveProtocol() == routing.ProtocolOpenAIResponses {
		return completeChatViaResponses(bc, client, t, r)
	}
	req, e := encode(bc, t, r)
	if e != nil {
		return routing.Completion{}, e
	}
	if t.Provider.EffectiveProtocol() == routing.ProtocolAnthropic {
		return completeNativePassthrough(bc, client, req, routing.RequiresTools(r), chatSignatureOptional(t))
	}
	record := failurecapture.BeginNative(bc, nil)
	bc.SetValue(schemas.BifrostContextKeySendBackRawRequest, true)
	out, fail := client.ChatCompletionRequest(bc, req)
	if out != nil {
		recordSDKRequest(record, out.ExtraFields.RawRequest)
		failurecapture.RecordSDKHeaders(record, out.ExtraFields.ProviderResponseHeaders)
		record(200, "application/json", sdkBody(out.ExtraFields.RawResponse), "complete")
	}
	if fail != nil {
		recordSDKFailure(record, fail)
	}
	if fail != nil {
		return routing.Completion{}, providerError(bc, fail)
	}
	result, err := completion(out)
	if result.Usage != nil {
		var evidence chatEvidence
		evidence.observe(out.ExtraFields.RawResponse)
		evidence.mark(result.Usage)
	}
	return result, err
}
func (g *bifrostGenerator) stream(ctx context.Context, t routing.Target, r routing.Request) (routing.EventStream, error) {
	if e := Check(t, r); e != nil {
		return nil, e
	}
	client, release, secret, e := g.acquire(t)
	if e != nil {
		return nil, e
	}
	ctx = failurecapture.WithUpstreamOrigin(ctx, t.Provider.BaseURL)
	ctx = context.WithValue(ctx, upstreamSecretKey{}, secret)
	ctx = withSignatureRedaction(ctx, r)
	bc := schemas.NewBifrostContext(ctx, time.Time{})
	// Inspect original usage presence: the pinned SDK otherwise invents a zero
	// aggregate at stream completion. Raw frames stay inside this adapter.
	bc.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, true)
	bc.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	if t.Provider.EffectiveProtocol() == routing.ProtocolOpenAIResponses {
		return streamChatViaResponses(bc, client, t, r, release)
	}
	req, e := encode(bc, t, r)
	if e != nil {
		bc.Cancel()
		release()
		return nil, e
	}
	if t.Provider.EffectiveProtocol() == routing.ProtocolAnthropic {
		return streamNativePassthrough(bc, client, req, routing.RequiresTools(r), chatSignatureOptional(t), release)
	}
	record := failurecapture.BeginNative(bc, nil)
	bc.SetValue(schemas.BifrostContextKeySendBackRawRequest, true)
	wire := captureStreamErrors(bc, record)
	ch, fail := client.ChatCompletionStreamRequest(bc, req)
	if fail != nil {
		recordSDKFailure(record, fail)
		err := providerError(bc, fail)
		bc.Cancel()
		release()
		return nil, err
	}
	return &stream{evidence: chatEvidence{wire: wire}, ctx: bc, ch: ch, release: release, record: record}, nil
}

type stream struct {
	toolIndexes   toolCallIndexes
	record        func(int, string, []byte, string)
	ctx           *schemas.BifrostContext
	ch            chan *schemas.BifrostStreamChunk
	release       func()
	once          sync.Once
	finished      bool
	reportedUsage bool
	evidence      chatEvidence
}

func (s *stream) Next(ctx context.Context) (routing.Event, error) {
	select {
	case <-ctx.Done():
		s.Close()
		return routing.Event{}, safeError(ctx)
	case <-s.ctx.Done():
		return routing.Event{}, safeError(s.ctx)
	case chunk, ok := <-s.ch:
		if !ok {
			if !s.finished {
				return routing.Event{}, routing.TemporaryUpstream(routing.Fail("upstream_error", "upstream stream ended without completion"))
			}
			return routing.Event{}, io.EOF
		}
		if chunk.BifrostError != nil {
			if s.record != nil {
				fail := chunk.BifrostError
				recordSDKFailure(s.record, fail)
			}
			return routing.Event{}, providerError(s.ctx, chunk.BifrostError)
		}
		if chunk.BifrostChatResponse == nil {
			return routing.Event{}, routing.TemporaryUpstream(routing.Fail("upstream_error", "invalid stream event"))
		}
		if s.record != nil {
			recordSDKRequest(s.record, chunk.BifrostChatResponse.ExtraFields.RawRequest)
			failurecapture.RecordSDKHeaders(s.record, chunk.BifrostChatResponse.ExtraFields.ProviderResponseHeaders)
		}
		s.reportedUsage = s.reportedUsage || hasReportedUsage(chunk.BifrostChatResponse.ExtraFields.RawResponse)
		if err := s.toolIndexes.normalize(chunk.BifrostChatResponse); err != nil {
			return routing.Event{}, err
		}
		out, e := completion(chunk.BifrostChatResponse)
		if !s.reportedUsage {
			out.Usage = nil
		}
		for _, c := range out.Choices {
			if c.FinishReason != nil {
				s.finished = true
			}
		}
		return out, e
	}
}
func (s *stream) Close() error {
	s.once.Do(func() {
		s.ctx.Cancel()
		if s.record != nil {
			s.record(0, "", nil, "closed")
		}
		s.release()
	})
	return nil
}
func completion(in *schemas.BifrostChatResponse) (routing.Completion, error) {
	if in == nil {
		return routing.Completion{}, routing.TemporaryUpstream(routing.Fail("upstream_error", "empty generation result"))
	}
	if err := checkThoughtSignatures(in, false); err != nil {
		return routing.Completion{}, err
	}
	safe := *in
	safe.ExtraFields = schemas.BifrostResponseExtraFields{}
	b, e := json.Marshal(&safe)
	if e != nil {
		return routing.Completion{}, routing.TemporaryUpstream(routing.Fail("upstream_error", "invalid generation result"))
	}
	var out routing.Completion
	if json.Unmarshal(b, &out) != nil {
		return out, routing.TemporaryUpstream(routing.Fail("upstream_error", "invalid generation result"))
	}
	// Historical assistant tool calls use array order; index belongs only to
	// streaming deltas. Strip the SDK-added index from complete messages.
	for _, choice := range out.Choices {
		if choice.Message != nil {
			for i := range choice.Message.ToolCalls {
				choice.Message.ToolCalls[i].Index = nil
			}
		}
	}
	if in.Usage != nil {
		u := in.Usage
		out.Usage = &routing.Usage{InputTokens: int64(u.PromptTokens), OutputTokens: int64(u.CompletionTokens), TotalTokens: int64(u.TotalTokens)}
		if u.PromptTokensDetails != nil {
			out.Usage.InputDetails, _ = json.Marshal(u.PromptTokensDetails)
		}
		if u.CompletionTokensDetails != nil {
			out.Usage.OutputDetails, _ = json.Marshal(u.CompletionTokensDetails)
		}
	}
	return out, nil
}

// Only provider error fields cross the boundary. Do not serialize BifrostError:
// its diagnostics can include raw requests, credentials and transport details.
func providerError(ctx context.Context, fail *schemas.BifrostError) error {
	if ctx.Err() == nil {
		if captured, ok := ctx.Value(capturedErrorKey{}).(*capturedError); ok {
			captured.Lock()
			defer captured.Unlock()
			if captured.err != nil {
				return captured.err
			}
		}
	}
	if ctx.Err() == nil && sdkNetworkFailure(fail) {
		return routing.TemporaryUpstream(safeError(ctx))
	}
	if ctx.Err() != nil || fail == nil || fail.IsBifrostError || fail.Error == nil {
		return safeError(ctx)
	}
	status := 502
	if fail.StatusCode != nil && *fail.StatusCode >= 400 && *fail.StatusCode <= 599 {
		status = *fail.StatusCode
	}
	// Only actual failed HTTP response bodies cross this boundary. SDK messages
	// and raw requests are never used as fallback error details.
	details := sanitizeProviderUpstream(ctx, fail.ExtraFields.RawResponse)
	if details != nil {
		addUpstreamRequestID(ctx, details, nil)
	}
	body := map[string]any{"message": "upstream rejected request", "type": "upstream_error", "code": "upstream_error", "param": nil}
	reported := ""
	var sanitized any
	if details != nil {
		sanitized = details.Body
	}
	if envelope, ok := sanitized.(map[string]any); ok {
		if upstream, ok := envelope["error"].(map[string]any); ok {
			reported = routing.ReportedErrorCode(upstream)
			for _, field := range []string{"message", "type", "code", "param"} {
				if v, ok := upstream[field].(string); ok {
					body[field] = v
				}
			}
		}
	}
	return &routing.UpstreamError{Status: status, Body: body, ReportedCode: reported, Details: details, RetryAfter: retryAfter(ctx)}
}

func sdkNetworkFailure(fail *schemas.BifrostError) bool {
	if fail == nil || fail.Error == nil {
		return false
	}
	var network net.Error
	return errors.As(fail.Error.Error, &network) || errors.Is(fail.Error.Error, io.ErrUnexpectedEOF)
}

func safeError(ctx context.Context) error {
	if ctx.Err() == context.DeadlineExceeded {
		return routing.Fail("timeout", "upstream request timed out")
	}
	if ctx.Err() != nil {
		return routing.Fail("cancelled", "request cancelled")
	}
	return routing.Fail("upstream_error", "generation provider failed")
}

type fixedAccount struct {
	url, key, proxy string
	protocol        routing.ProviderProtocol
}

func (a fixedAccount) provider() schemas.ModelProvider {
	if a.protocol == routing.ProtocolAnthropic {
		return schemas.Anthropic
	}
	return schemas.OpenAI
}

func (a fixedAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{a.provider()}, nil
}
func (a fixedAccount) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return []schemas.Key{{ID: "selected", Value: *schemas.NewSecretVar(a.key), Models: schemas.WhiteList{"*"}, Weight: 1}}, nil
}
func (a fixedAccount) GetConfigForProvider(schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	var p routing.Provider
	if a.proxy != "" {
		p.ProxyURL = &a.proxy
	}
	proxy, err := proxyConfig(p)
	if err != nil {
		return nil, err
	}
	// Provider BaseURL is the API prefix for either protocol.
	path := "/chat/completions"
	switch a.protocol {
	case routing.ProtocolAnthropic:
		path = "/messages"
	case routing.ProtocolOpenAIResponses:
		path = "/responses"
	}
	return &schemas.ProviderConfig{ProxyConfig: proxy, CustomProviderConfig: &schemas.CustomProviderConfig{
		BaseProviderType: a.provider(),
		RequestPathOverrides: map[schemas.RequestType]string{
			schemas.ChatCompletionRequest:       path,
			schemas.ChatCompletionStreamRequest: path,
		},
	}, NetworkConfig: schemas.NetworkConfig{BaseURL: a.url, MaxRetries: 0, DefaultRequestTimeoutInSeconds: 300}, ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 8, BufferSize: 8}}, nil
}

type quietLogger struct{}

func (quietLogger) Debug(string, ...any)                   {}
func (quietLogger) Info(string, ...any)                    {}
func (quietLogger) Warn(string, ...any)                    {}
func (quietLogger) Error(string, ...any)                   {}
func (quietLogger) Fatal(string, ...any)                   {}
func (quietLogger) SetLevel(schemas.LogLevel)              {}
func (quietLogger) SetOutputType(schemas.LoggerOutputType) {}
func (quietLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// Captured SSE payloads are consecutive JSON values separated by whitespace.
// A genuine reported zero object is distinct from an absent or null usage.
func hasReportedUsage(raw any) bool {
	text, ok := raw.(string)
	if !ok {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	for {
		var frame struct {
			Usage *json.RawMessage `json:"usage"`
		}
		if decoder.Decode(&frame) != nil {
			return false
		}
		if frame.Usage != nil {
			return true
		}
	}
}

// The credential used by this exact client lease remains available until the
// stream closes, including after a concurrent provider credential rotation.
type upstreamSecretKey struct{}

func upstreamSecret(ctx context.Context) string {
	secret, _ := ctx.Value(upstreamSecretKey{}).(string)
	return secret
}

func addUpstreamRequestID(ctx context.Context, details *routing.UpstreamDetails, headers map[string]string) {
	secrets, overflow := upstreamRedactionSecrets(ctx)
	if overflow {
		return
	}
	if headers == nil {
		headers, _ = ctx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string)
	}
	for _, name := range []string{"request-id", "x-request-id", "cf-ray"} {
		for key, id := range headers {
			if strings.EqualFold(key, name) {
				details.SetRequestID(id, secrets...)
				return
			}
		}
	}
}

func sdkBody(value any) []byte {
	switch body := value.(type) {
	case string:
		return []byte(body)
	case []byte:
		return body
	case json.RawMessage:
		return body
	case map[string]any:
		encoded, _ := json.Marshal(body)
		return encoded
	default:
		return nil
	}
}

func recordSDKRequest(record func(int, string, []byte, string), value any) {
	if _, reencoded := value.(map[string]any); reencoded {
		return
	}
	if body := sdkBody(value); body != nil {
		record(0, "request", body, "complete")
	}
}

func recordSDKFailure(record func(int, string, []byte, string), fail *schemas.BifrostError) {
	recordSDKRequest(record, fail.ExtraFields.RawRequest)
	if sdkNetworkFailure(fail) {
		return // No upstream HTTP response exists for a transport failure.
	}
	if fail.StatusCode != nil {
		record(*fail.StatusCode, "application/json", sdkBody(fail.ExtraFields.RawResponse), "complete")
	}
	if fail.Error != nil && fail.Error.Type != nil {
		record(0, "parsed_error_type", []byte(*fail.Error.Type), "")
	}
}

func (s *stream) VerifiedInput(input int64) int64 { return s.evidence.verified(input) }
