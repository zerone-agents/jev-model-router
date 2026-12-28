package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/inference"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type responsesTestStore struct {
	snapshot routing.Snapshot
}

func (s responsesTestStore) Snapshot(context.Context) (routing.Snapshot, error) {
	return s.snapshot, nil
}
func (s responsesTestStore) Apply(context.Context, string, management.Call, func(routing.Snapshot) error) (management.Result, error) {
	return management.Result{}, nil
}

type fakeResponsesGen struct {
	upstreamCalls atomic.Int32
	completeFn    func(context.Context, routing.Target, *provider.PreparedResponses) (json.RawMessage, error)
	streamFn      func(context.Context, routing.Target, *provider.PreparedResponses) (provider.ResponsesStream, error)
}

func (f *fakeResponsesGen) Complete(context.Context, routing.Target, routing.Request) (routing.Completion, error) {
	f.upstreamCalls.Add(1)
	return routing.Completion{}, routing.Fail("upstream_error", "unexpected chat call")
}
func (f *fakeResponsesGen) Stream(context.Context, routing.Target, routing.Request) (routing.EventStream, error) {
	f.upstreamCalls.Add(1)
	return nil, routing.Fail("upstream_error", "unexpected chat stream")
}
func (f *fakeResponsesGen) CompleteResponses(ctx context.Context, t routing.Target, p *provider.PreparedResponses) (json.RawMessage, error) {
	f.upstreamCalls.Add(1)
	if f.completeFn != nil {
		return f.completeFn(ctx, t, p)
	}
	return json.RawMessage(`{"id":"resp_ok","model":"` + t.Model.ID + `","status":"completed","output":[]}`), nil
}
func (f *fakeResponsesGen) StreamResponses(ctx context.Context, t routing.Target, p *provider.PreparedResponses) (provider.ResponsesStream, error) {
	f.upstreamCalls.Add(1)
	return f.streamFn(ctx, t, p)
}

type sliceResponsesStream struct {
	events []provider.ResponsesEvent
	err    error
	i      int
}

func (s *sliceResponsesStream) Next(context.Context) (provider.ResponsesEvent, error) {
	if s.i < len(s.events) {
		e := s.events[s.i]
		s.i++
		return e, nil
	}
	if s.err != nil {
		return provider.ResponsesEvent{}, s.err
	}
	return provider.ResponsesEvent{}, io.EOF
}
func (s *sliceResponsesStream) Close() error { return nil }

func newResponsesTestHandler(snap routing.Snapshot, gen *fakeResponsesGen) http.Handler {
	store := responsesTestStore{snapshot: snap}
	planner := &routing.Planner{Check: provider.Check, PrepareCheck: provider.PrepareCheck}
	exec := &routing.Executor{Generator: gen}
	auth := func(header string) (management.Principal, error) {
		if header == "Bearer test-inference" {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}
		return management.Principal{}, routing.Fail("unauthorized", "unauthorized")
	}
	return NewHandler(nil, store, planner, exec, auth, Limits{})
}

func baseResponsesSnapshot() routing.Snapshot {
	return routing.Snapshot{
		Version:  1,
		Decision: routing.DecisionConfig{BaseURL: "http://decision", Model: "jev", SecretRef: "env:DECISION"},
		Providers: []routing.Provider{
			{ID: "p-resp-1", BaseURL: "http://upstream-1", Protocol: routing.ProtocolOpenAIResponses},
			{ID: "p-resp-2", BaseURL: "http://upstream-2", Protocol: routing.ProtocolOpenAIResponses},
			{ID: "p-chat", BaseURL: "http://upstream-chat", Protocol: routing.ProtocolOpenAI},
			{ID: "p-anth", BaseURL: "http://upstream-anth", Protocol: routing.ProtocolAnthropic},
		},
		Models: []routing.Model{
			{ID: "resp-a", ProviderID: "p-resp-1", UpstreamName: "up-a", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
			{ID: "resp-b", ProviderID: "p-resp-2", UpstreamName: "up-b", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
			{ID: "chat-only", ProviderID: "p-chat", UpstreamName: "up-chat", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
			{ID: "anth-only", ProviderID: "p-anth", UpstreamName: "up-anth", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
		},
	}
}

func TestResponsesStatefulRejectionsZeroUpstreamCalls(t *testing.T) {
	gen := &fakeResponsesGen{}
	h := newResponsesTestHandler(baseResponsesSnapshot(), gen)

	cases := []struct {
		name string
		body string
		want int
		code string
	}{
		{"store true", `{"model":"resp-a","input":"hi","store":true}`, 422, "unsupported_request"},
		{"previous_response_id", `{"model":"resp-a","input":"hi","previous_response_id":"resp_prev"}`, 422, "unsupported_request"},
		{"conversation", `{"model":"resp-a","input":"hi","conversation":"conv_1"}`, 422, "unsupported_request"},
		{"item_reference", `{"model":"resp-a","input":[{"type":"item_reference","id":"it_1"}]}`, 422, "unsupported_request"},
		{"background true", `{"model":"resp-a","input":"hi","background":true}`, 422, "unsupported_request"},
		{"duplicate key", `{"model":"resp-a","model":"resp-b","input":"hi"}`, 400, "invalid_request"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(tc.body))
			req.Header.Set("Authorization", "Bearer test-inference")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("expected status %d, got %d body=%s", tc.want, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.code) {
				t.Fatalf("expected error code %s, got %s", tc.code, rec.Body.String())
			}
		})
	}

	// Stateful paths must return 501 with 0 upstream calls.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/responses/resp_1"},
		{http.MethodDelete, "/v1/responses/resp_1"},
		{http.MethodPost, "/v1/responses/resp_1/cancel"},
		{http.MethodGet, "/v1/responses/resp_1/input_items"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer test-inference")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotImplemented {
				t.Fatalf("expected 501, got %d body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "unsupported_request") {
				t.Fatalf("expected unsupported_request, got %s", rec.Body.String())
			}
		})
	}

	if gen.upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls, got %d", gen.upstreamCalls.Load())
	}
}

func TestResponsesExplicitIsolationAndStreamFallback(t *testing.T) {
	t.Run("explicit anthropic target accepts compatible request in P2 PR-1", func(t *testing.T) {
		gen := &fakeResponsesGen{}
		h := newResponsesTestHandler(baseResponsesSnapshot(), gen)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"anth-only","input":"hi"}`))
		req.Header.Set("Authorization", "Bearer test-inference")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("model anth-only: expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		if gen.upstreamCalls.Load() != 1 {
			t.Fatalf("expected 1 upstream call, got %d", gen.upstreamCalls.Load())
		}
	})

	t.Run("explicit anthropic target rejects incompatible reasoning field with 422", func(t *testing.T) {
		gen := &fakeResponsesGen{}
		h := newResponsesTestHandler(baseResponsesSnapshot(), gen)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"anth-only","input":"hi","reasoning":{"effort":"high"}}`))
		req.Header.Set("Authorization", "Bearer test-inference")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 422 {
			t.Fatalf("model anth-only with reasoning: expected 422, got %d body=%s", rec.Code, rec.Body.String())
		}
		if gen.upstreamCalls.Load() != 0 {
			t.Fatalf("expected 0 upstream calls, got %d", gen.upstreamCalls.Load())
		}
	})

	t.Run("preamble buffering exposes single response id across auto fallback", func(t *testing.T) {
		snap := baseResponsesSnapshot()
		// Keep only resp-a and resp-b, with a decider picking resp-a first.
		snap.Models = snap.Models[:2]
		var attempt atomic.Int32
		gen := &fakeResponsesGen{
			streamFn: func(_ context.Context, target routing.Target, _ *provider.PreparedResponses) (provider.ResponsesStream, error) {
				if attempt.Add(1) == 1 {
					return &sliceResponsesStream{
						events: []provider.ResponsesEvent{
							{Type: "response.created", Data: json.RawMessage(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_fail","model":"` + target.Model.ID + `"}}`)},
							{Type: "response.in_progress", Data: json.RawMessage(`{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_fail","model":"` + target.Model.ID + `"}}`)},
						},
						err: routing.TemporaryUpstream(routing.Fail("upstream_error", "temporary failure")),
					}, nil
				}
				return &sliceResponsesStream{
					events: []provider.ResponsesEvent{
						{Type: "response.created", Data: json.RawMessage(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_ok","model":"` + target.Model.ID + `"}}`)},
						{Type: "response.output_text.delta", Data: json.RawMessage(`{"type":"response.output_text.delta","sequence_number":1,"delta":"hello"}`)},
						{Type: "response.completed", Data: json.RawMessage(`{"type":"response.completed","sequence_number":2,"response":{"id":"resp_ok","model":"` + target.Model.ID + `","status":"completed"}}`), Terminal: true},
					},
				}, nil
			},
		}
		store := responsesTestStore{snapshot: snap}
		planner := &routing.Planner{
			Decider: deciderFunc(func(_ context.Context, _ routing.DecisionConfig, in routing.DecisionInput) (routing.Decision, error) {
				return routing.Decision{ModelID: in.Candidates[0].ID}, nil
			}),
			Check:        provider.Check,
			PrepareCheck: provider.PrepareCheck,
		}
		exec := &routing.Executor{Generator: gen}
		auth := func(header string) (management.Principal, error) {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}
		h := NewHandler(nil, store, planner, exec, auth, Limits{Fallback: inference.FallbackConfig{Enabled: true, MaxRetries: 1, Timeout: 5 * time.Second}})

		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"auto","input":"hi","stream":true}`))
		req.Header.Set("Authorization", "Bearer test-inference")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, "resp_fail") {
			t.Fatalf("expected failed pre-commit response.id to be buffered/discarded, got:\n%s", body)
		}
		if !strings.Contains(body, "resp_ok") || !strings.Contains(body, "response.completed") {
			t.Fatalf("expected resp_ok and response.completed, got:\n%s", body)
		}
	})

	t.Run("committed stream failure emits error without response.completed", func(t *testing.T) {
		gen := &fakeResponsesGen{
			streamFn: func(_ context.Context, target routing.Target, _ *provider.PreparedResponses) (provider.ResponsesStream, error) {
				return &sliceResponsesStream{
					events: []provider.ResponsesEvent{
						{Type: "response.created", Data: json.RawMessage(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_mid","model":"` + target.Model.ID + `"}}`)},
						{Type: "response.output_text.delta", Data: json.RawMessage(`{"type":"response.output_text.delta","sequence_number":1,"delta":"partial"}`)},
					},
					err: routing.Fail("upstream_error", "mid-stream break"),
				}, nil
			},
		}
		h := newResponsesTestHandler(baseResponsesSnapshot(), gen)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"resp-a","input":"hi","stream":true}`))
		req.Header.Set("Authorization", "Bearer test-inference")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("expected committed HTTP 200, got %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "event: error") {
			t.Fatalf("expected in-stream error event, got:\n%s", body)
		}
		if strings.Contains(body, "response.completed") {
			t.Fatalf("must not emit response.completed after committed failure, got:\n%s", body)
		}
	})

	t.Run("non-retryable pre-commit response.failed does not trigger fallback", func(t *testing.T) {
		snap := baseResponsesSnapshot()
		snap.Models = snap.Models[:2]
		var calls atomic.Int32
		gen := &fakeResponsesGen{
			streamFn: func(_ context.Context, target routing.Target, _ *provider.PreparedResponses) (provider.ResponsesStream, error) {
				calls.Add(1)
				return &sliceResponsesStream{
					events: []provider.ResponsesEvent{
						{Type: "response.created", Data: json.RawMessage(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_bad","model":"` + target.Model.ID + `"}}`)},
						{
							Type:     "response.failed",
							Data:     json.RawMessage(`{"type":"response.failed","sequence_number":1,"response":{"id":"resp_bad","model":"` + target.Model.ID + `","status":"failed","error":{"code":"invalid_request_error","message":"bad param"}}}`),
							Terminal: true,
							Failed:   true,
							Err:      &routing.UpstreamError{Status: 400, ReportedCode: "invalid_request_error", Body: map[string]any{"message": "bad param", "type": "invalid_request_error", "code": "invalid_request_error", "param": nil}},
						},
					},
				}, nil
			},
		}
		store := responsesTestStore{snapshot: snap}
		planner := &routing.Planner{
			Decider: deciderFunc(func(_ context.Context, _ routing.DecisionConfig, in routing.DecisionInput) (routing.Decision, error) {
				return routing.Decision{ModelID: in.Candidates[0].ID}, nil
			}),
			Check:        provider.Check,
			PrepareCheck: provider.PrepareCheck,
		}
		exec := &routing.Executor{Generator: gen}
		auth := func(header string) (management.Principal, error) {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}
		h := NewHandler(nil, store, planner, exec, auth, Limits{Fallback: inference.FallbackConfig{Enabled: true, MaxRetries: 1, Timeout: 5 * time.Second}})

		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"auto","input":"hi","stream":true}`))
		req.Header.Set("Authorization", "Bearer test-inference")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("expected 400 for non-retryable failed event, got %d body=%s", rec.Code, rec.Body.String())
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 upstream call (no fallback on non-retryable error), got %d", calls.Load())
		}
	})
}

type deciderFunc func(context.Context, routing.DecisionConfig, routing.DecisionInput) (routing.Decision, error)

func (f deciderFunc) Choose(ctx context.Context, c routing.DecisionConfig, in routing.DecisionInput) (routing.Decision, error) {
	return f(ctx, c, in)
}

func TestResponsesFlatSSEErrorEndToEndNoFallback(t *testing.T) {
	var primaryCalls, backupCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_flat\",\"model\":\"up-a\"}}\n\n" +
				"event: error\ndata: {\"type\":\"error\",\"code\":\"invalid_request_error\",\"message\":\"bad\",\"sequence_number\":1}\n\n",
		))
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bak\",\"model\":\"up-b\",\"status\":\"completed\"}}\n\n"))
	}))
	defer backup.Close()

	gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("provider.New failed: %v", err)
	}
	if closer, ok := gen.(io.Closer); ok {
		defer closer.Close()
	}

	snap := routing.Snapshot{
		Version:  1,
		Decision: routing.DecisionConfig{BaseURL: "http://decision", Model: "jev", SecretRef: "env:DECISION"},
		Providers: []routing.Provider{
			{ID: "p-resp-1", BaseURL: primary.URL + "/v1", SecretRef: "env:K1", Protocol: routing.ProtocolOpenAIResponses},
			{ID: "p-resp-2", BaseURL: backup.URL + "/v1", SecretRef: "env:K2", Protocol: routing.ProtocolOpenAIResponses},
		},
		Models: []routing.Model{
			{ID: "resp-a", ProviderID: "p-resp-1", UpstreamName: "up-a", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000}},
			{ID: "resp-b", ProviderID: "p-resp-2", UpstreamName: "up-b", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000}},
		},
	}
	store := responsesTestStore{snapshot: snap}
	planner := &routing.Planner{
		Decider: deciderFunc(func(_ context.Context, _ routing.DecisionConfig, in routing.DecisionInput) (routing.Decision, error) {
			return routing.Decision{ModelID: in.Candidates[0].ID}, nil
		}),
		Check:        provider.Check,
		PrepareCheck: provider.PrepareCheck,
	}
	exec := &routing.Executor{Generator: gen}
	auth := func(header string) (management.Principal, error) {
		return management.Principal{ID: "inf", Role: "inference"}, nil
	}
	h := NewHandler(nil, store, planner, exec, auth, Limits{Fallback: inference.FallbackConfig{Enabled: true, MaxRetries: 1, Timeout: 5 * time.Second}})

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"auto","input":"hi","stream":true}`))
	req.Header.Set("Authorization", "Bearer test-inference")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for flat invalid_request_error SSE event, got %d body=%s", rec.Code, rec.Body.String())
	}
	if primaryCalls.Load() != 1 {
		t.Fatalf("expected primary called 1 time, got %d", primaryCalls.Load())
	}
	if backupCalls.Load() != 0 {
		t.Fatalf("expected backup called 0 times (no fallback on flat invalid_request_error), got %d", backupCalls.Load())
	}
}

func TestResponsesUsageCalibrationExtraction(t *testing.T) {
	t.Run("valid input_tokens and cached_tokens", func(t *testing.T) {
		var u responsesUsage
		u.observe(json.RawMessage(`{"response":{"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":40}}}}`))
		if u.invalid || u.verifiedInput() != 120 || u.cached == nil || *u.cached != 40 {
			t.Fatalf("unexpected usage: invalid=%v input=%v cached=%v", u.invalid, u.verifiedInput(), u.cached)
		}
	})

	t.Run("explicit zero preserved and distinct from absent", func(t *testing.T) {
		var zero responsesUsage
		zero.observe(json.RawMessage(`{"usage":{"input_tokens":0,"input_tokens_details":{"cached_tokens":0}}}`))
		if zero.invalid || zero.input == nil || *zero.input != 0 || zero.cached == nil || *zero.cached != 0 {
			t.Fatalf("explicit zero lost: %+v", zero)
		}
		var absent responsesUsage
		absent.observe(json.RawMessage(`{"output":[]}`))
		if absent.invalid || absent.input != nil || absent.cached != nil {
			t.Fatalf("absent usage should stay nil: %+v", absent)
		}
	})

	t.Run("negative or cached exceeding input invalidates calibration", func(t *testing.T) {
		var bad responsesUsage
		bad.observe(json.RawMessage(`{"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":20}}}`))
		if !bad.invalid || bad.verifiedInput() != 0 {
			t.Fatalf("expected invalidated usage when cached > input, got %+v", bad)
		}
		var neg responsesUsage
		neg.observe(json.RawMessage(`{"usage":{"input_tokens":-1}}`))
		if !neg.invalid || neg.verifiedInput() != 0 {
			t.Fatalf("expected invalidated usage when negative, got %+v", neg)
		}
	})

	t.Run("ignores non-terminal event usage and rejects conflicting top vs nested usage", func(t *testing.T) {
		var u responsesUsage
		u.observeEvent("response.created", json.RawMessage(`{"response":{"usage":{"input_tokens":123}}}`))
		u.observeEvent("response.in_progress", json.RawMessage(`{"response":{"usage":{"input_tokens":123}}}`))
		u.observeEvent("response.completed", json.RawMessage(`{"response":{"status":"completed","output":[]}}`))
		if u.verifiedInput() != 0 {
			t.Fatalf("expected non-terminal usage ignored, got %d", u.verifiedInput())
		}

		var conflict responsesUsage
		conflict.observeEvent("response.completed", json.RawMessage(`{"usage":{"input_tokens":1},"response":{"usage":{"input_tokens":2}}}`))
		if !conflict.invalid || conflict.verifiedInput() != 0 {
			t.Fatalf("expected conflicting top/nested usage invalidated, got %+v", conflict)
		}
	})
}

func TestResponsesChatReasoningHTTP(t *testing.T) {
	var seenReplayReasoning atomic.Bool
	chatUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"think A \"}}]}\n\n" +
					"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"think B\"}}]}\n\n" +
					"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\n" +
					"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, `"role":"tool"`) {
			if strings.Contains(body, `"reasoning_content":"need lookup"`) {
				seenReplayReasoning.Store(true)
			}
			_, _ = w.Write([]byte(`{"id":"chat_r2","created":2,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"final","reasoning_content":"wrap up"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chat_r1","created":1,"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"calling","reasoning_content":"need lookup","tool_calls":[{"id":"call_r1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`))
	}))
	defer chatUpstream.Close()

	gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("provider.New failed: %v", err)
	}
	if closer, ok := gen.(io.Closer); ok {
		defer closer.Close()
	}

	snap := routing.Snapshot{
		Version:  1,
		Decision: routing.DecisionConfig{BaseURL: "http://decision", Model: "jev", SecretRef: "env:DECISION"},
		Providers: []routing.Provider{
			{ID: "p-chat", BaseURL: chatUpstream.URL + "/v1", SecretRef: "env:K", Protocol: routing.ProtocolOpenAI},
		},
		Models: []routing.Model{
			{ID: "chat-rs", ProviderID: "p-chat", UpstreamName: "up-chat", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
		},
	}
	h := NewHandler(nil, responsesTestStore{snapshot: snap}, &routing.Planner{Check: provider.Check, PrepareCheck: provider.PrepareCheck}, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
		return management.Principal{ID: "inf", Role: "inference"}, nil
	}, Limits{})

	// Turn 1 JSON: reasoning_content -> reasoning summary_text + message + function_call.
	t1Req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"chat-rs","input":"hi","tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{}}}]}`))
	t1Req.Header.Set("Authorization", "Bearer test-inference")
	t1Req.Header.Set("Content-Type", "application/json")
	t1Rec := httptest.NewRecorder()
	h.ServeHTTP(t1Rec, t1Req)
	if t1Rec.Code != http.StatusOK {
		t.Fatalf("turn 1 expected 200, got %d body=%s", t1Rec.Code, t1Rec.Body.String())
	}
	var t1Resp struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(t1Rec.Body.Bytes(), &t1Resp); err != nil {
		t.Fatalf("turn 1 invalid json: %v", err)
	}
	if len(t1Resp.Output) != 3 {
		t.Fatalf("turn 1 expected 3 output items, got %d body=%s", len(t1Resp.Output), t1Rec.Body.String())
	}

	// Turn 2 JSON: replay exact output + function_call_output.
	inputItems := []json.RawMessage{json.RawMessage(`{"role":"user","content":"hi"}`)}
	inputItems = append(inputItems, t1Resp.Output...)
	inputItems = append(inputItems, json.RawMessage(`{"type":"function_call_output","call_id":"call_r1","output":"ok"}`))
	inputBytes, _ := json.Marshal(inputItems)
	t2Body := `{"model":"chat-rs","input":` + string(inputBytes) + `,"tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{}}}]}`
	t2Req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(t2Body))
	t2Req.Header.Set("Authorization", "Bearer test-inference")
	t2Req.Header.Set("Content-Type", "application/json")
	t2Rec := httptest.NewRecorder()
	h.ServeHTTP(t2Rec, t2Req)
	if t2Rec.Code != http.StatusOK {
		t.Fatalf("turn 2 expected 200, got %d body=%s", t2Rec.Code, t2Rec.Body.String())
	}
	if !seenReplayReasoning.Load() {
		t.Fatal("expected turn 2 upstream request to include replayed reasoning_content")
	}

	// SSE: verify strict event sequence and terminal output.
	sseReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"chat-rs","input":"stream","stream":true}`))
	sseReq.Header.Set("Authorization", "Bearer test-inference")
	sseReq.Header.Set("Content-Type", "application/json")
	sseRec := httptest.NewRecorder()
	h.ServeHTTP(sseRec, sseReq)
	if sseRec.Code != http.StatusOK {
		t.Fatalf("sse expected 200, got %d body=%s", sseRec.Code, sseRec.Body.String())
	}
	sseBody := sseRec.Body.String()
	for _, want := range []string{
		"event: response.reasoning_summary_part.added",
		"event: response.reasoning_summary_text.delta",
		"event: response.reasoning_summary_text.done",
		"event: response.reasoning_summary_part.done",
		"event: response.output_text.delta",
		"event: response.completed",
		`"text":"think A think B"`,
		`"text":"done"`,
	} {
		if !strings.Contains(sseBody, want) {
			t.Fatalf("sse missing %q in:\n%s", want, sseBody)
		}
	}

	// Semantic event check: empty reasoning_summary_part.added is non-semantic.
	if responsesSemanticEvent(provider.ResponsesEvent{
		Type: "response.reasoning_summary_part.added",
		Data: json.RawMessage(`{"part":{"type":"summary_text","text":""}}`),
	}) {
		t.Fatal("expected empty reasoning_summary_part.added to be non-semantic")
	}

	// Input replay with encrypted_content is still rejected with 422.
	encReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"chat-rs","input":[{"type":"reasoning","encrypted_content":"secret"},{"role":"user","content":"hi"}]}`))
	encReq.Header.Set("Authorization", "Bearer test-inference")
	encReq.Header.Set("Content-Type", "application/json")
	encRec := httptest.NewRecorder()
	h.ServeHTTP(encRec, encReq)
	if encRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for encrypted_content replay, got %d body=%s", encRec.Code, encRec.Body.String())
	}
}
