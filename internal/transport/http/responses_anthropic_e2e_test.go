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
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func newE2EResponsesAnthropicServer(t *testing.T, anthURL, respURL string, pick func([]routing.Model) string) (http.Handler, *routing.Planner, func()) {
	t.Helper()
	gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	snap := routing.Snapshot{
		Version: 1,
		Providers: []routing.Provider{
			{ID: "p-anth", BaseURL: anthURL, Protocol: routing.ProtocolAnthropic, SecretRef: "k"},
			{ID: "p-resp", BaseURL: respURL, Protocol: routing.ProtocolOpenAIResponses, SecretRef: "k"},
		},
		Models: []routing.Model{
			{ID: "anth", ProviderID: "p-anth", UpstreamName: "claude-sonnet-4-5", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 200000, Tools: true, Images: true}},
			{ID: "native", ProviderID: "p-resp", UpstreamName: "gpt-4.1", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 200000, Tools: true, Images: true, StructuredOutput: true}},
		},
		Decision: routing.DecisionConfig{Model: "dec"},
	}
	store := responsesTestStore{snapshot: snap}
	planner := &routing.Planner{
		Decider: deciderFunc(func(_ context.Context, _ routing.DecisionConfig, in routing.DecisionInput) (routing.Decision, error) {
			return routing.Decision{ModelID: pick(in.Candidates)}, nil
		}),
		Check:        provider.Check,
		PrepareCheck: provider.PrepareCheck,
		Reuse:        reuse.New(reuse.DefaultConfig()).Scope(reuse.Digest{}, 16<<20),
	}
	exec := &routing.Executor{Generator: gen}
	auth := func(string) (management.Principal, error) {
		return management.Principal{ID: "inf", Role: "inference"}, nil
	}
	h := NewHandler(nil, store, planner, exec, auth, Limits{Fallback: inference.FallbackConfig{Enabled: true, MaxRetries: 1, Timeout: 5 * time.Second}})
	return h, planner, func() {
		if c, ok := gen.(io.Closer); ok {
			_ = c.Close()
		}
	}
}

func TestResponsesToAnthropicE2EMultiTurnAndAutoFilter(t *testing.T) {
	var anthCalls atomic.Int32
	var lastAnthBody map[string]any
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum := anthCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &lastAnthBody)
		w.Header().Set("Content-Type", "application/json")
		if callNum == 1 {
			_, _ = io.WriteString(w, `{
				"id":"msg_t1",
				"type":"message",
				"role":"assistant",
				"content":[
					{"type":"text","text":"Checking weather."},
					{"type":"tool_use","id":"tu_1","name":"get_weather","input":{"city":"Tokyo"}}
				],
				"stop_reason":"tool_use",
				"usage":{"input_tokens":10,"cache_read_input_tokens":40,"cache_creation_input_tokens":5,"output_tokens":12}
			}`)
			return
		}
		_, _ = io.WriteString(w, `{
			"id":"msg_t2",
			"type":"message",
			"role":"assistant",
			"content":[{"type":"text","text":"It is sunny."}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":20,"output_tokens":5}
		}`)
	}))
	defer anthSrv.Close()

	var respCalls atomic.Int32
	respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_nat","object":"response","status":"completed","model":"gpt-4.1","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"native ok","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":2}}`)
	}))
	defer respSrv.Close()

	h, _, closeFn := newE2EResponsesAnthropicServer(t, anthSrv.URL, respSrv.URL, func(c []routing.Model) string {
		return c[0].ID
	})
	defer closeFn()

	t.Run("turn 1 text+tool then turn 2 replay output + tool result", func(t *testing.T) {
		req1 := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
			"model":"anth",
			"input":"weather in Tokyo?",
			"tools":[{"type":"function","name":"get_weather","strict":false,"parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]
		}`))
		req1.Header.Set("Authorization", "Bearer k")
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		h.ServeHTTP(rec1, req1)
		if rec1.Code != 200 {
			t.Fatalf("turn1 expected 200, got %d body=%s", rec1.Code, rec1.Body.String())
		}
		if lastAnthBody["max_tokens"] != float64(4096) {
			t.Fatalf("expected outbound max_tokens=4096, got %v", lastAnthBody["max_tokens"])
		}
		var r1 struct {
			Model  string            `json:"model"`
			Output []json.RawMessage `json:"output"`
			Usage  struct {
				InputTokens int64 `json:"input_tokens"`
				Details     struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(rec1.Body.Bytes(), &r1); err != nil {
			t.Fatalf("unmarshal turn1: %v", err)
		}
		if r1.Model != "anth" {
			t.Fatalf("expected external model anth, got %s", r1.Model)
		}
		if r1.Usage.InputTokens != 55 || r1.Usage.Details.CachedTokens != 40 {
			t.Fatalf("unexpected usage: %+v", r1.Usage)
		}
		if len(r1.Output) != 2 {
			t.Fatalf("expected text+tool output (2 items), got %d: %s", len(r1.Output), rec1.Body.String())
		}

		// Replay turn 1 output verbatim plus function_call_output.
		var input []json.RawMessage
		input = append(input, json.RawMessage(`{"role":"user","content":"weather in Tokyo?"}`))
		input = append(input, r1.Output...)
		input = append(input, json.RawMessage(`{"type":"function_call_output","call_id":"tu_1","output":"sunny 22C"}`))
		turn2Payload, _ := json.Marshal(map[string]any{
			"model": "anth",
			"input": input,
			"tools": []any{map[string]any{"type": "function", "name": "get_weather", "strict": false, "parameters": map[string]any{"type": "object"}}},
		})
		req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(turn2Payload))
		req2.Header.Set("Authorization", "Bearer k")
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != 200 {
			t.Fatalf("turn2 expected 200, got %d body=%s", rec2.Code, rec2.Body.String())
		}
		if !strings.Contains(rec2.Body.String(), "It is sunny.") {
			t.Fatalf("unexpected turn2 body: %s", rec2.Body.String())
		}
	})

	t.Run("auto filters out incompatible anthropic candidate and uses native", func(t *testing.T) {
		beforeAnth := anthCalls.Load()
		beforeResp := respCalls.Load()
		// json_object structured output is unsupported on anthropic, so auto must exclude anth and route to native.
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
			"model":"auto",
			"input":"hi",
			"text":{"format":{"type":"json_object"}}
		}`))
		req.Header.Set("Authorization", "Bearer k")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		if anthCalls.Load() != beforeAnth {
			t.Fatalf("anthropic candidate must not be called when excluded")
		}
		if respCalls.Load() != beforeResp+1 {
			t.Fatalf("expected native candidate to be called once")
		}
	})

	t.Run("auto returns 422 no_candidates when all candidates excluded", func(t *testing.T) {
		gen, err := provider.New(func(string) ([]byte, error) { return []byte("k"), nil })
		if err != nil {
			t.Fatal(err)
		}
		if c, ok := gen.(io.Closer); ok {
			defer c.Close()
		}
		snap := routing.Snapshot{
			Version:   1,
			Providers: []routing.Provider{{ID: "p-anth", BaseURL: anthSrv.URL, Protocol: routing.ProtocolAnthropic, SecretRef: "k"}},
			Models:    []routing.Model{{ID: "anth", ProviderID: "p-anth", UpstreamName: "claude", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 200000, Tools: true}}},
			Decision:  routing.DecisionConfig{Model: "dec"},
		}
		planner := &routing.Planner{
			Decider: deciderFunc(func(context.Context, routing.DecisionConfig, routing.DecisionInput) (routing.Decision, error) {
				return routing.Decision{ModelID: "anth"}, nil
			}),
			Check:        provider.Check,
			PrepareCheck: provider.PrepareCheck,
			Reuse:        reuse.New(reuse.DefaultConfig()).Scope(reuse.Digest{}, 16<<20),
		}
		hOnly := NewHandler(nil, responsesTestStore{snapshot: snap}, planner, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}, Limits{})
		before := anthCalls.Load()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"auto","input":"hi","text":{"format":{"type":"json_object"}}}`))
		req.Header.Set("Authorization", "Bearer k")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		hOnly.ServeHTTP(rec, req)
		if rec.Code != 422 || !strings.Contains(rec.Body.String(), "no_candidates") {
			t.Fatalf("expected 422 no_candidates, got %d body=%s", rec.Code, rec.Body.String())
		}
		if anthCalls.Load() != before {
			t.Fatalf("expected 0 upstream calls")
		}
	})

	t.Run("image detail rejected for direct anth (422) and bypassed under auto", func(t *testing.T) {
		beforeAnth := anthCalls.Load()
		beforeResp := respCalls.Load()
		directReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
			"model":"anth",
			"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png","detail":"high"}]}]
		}`))
		directReq.Header.Set("Authorization", "Bearer k")
		directReq.Header.Set("Content-Type", "application/json")
		directRec := httptest.NewRecorder()
		h.ServeHTTP(directRec, directReq)
		if directRec.Code != 422 {
			t.Fatalf("expected 422 for direct anth with image detail, got %d body=%s", directRec.Code, directRec.Body.String())
		}
		if anthCalls.Load() != beforeAnth {
			t.Fatalf("expected 0 anthropic upstream calls on 422")
		}

		autoReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
			"model":"auto",
			"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png","detail":"low"}]}]
		}`))
		autoReq.Header.Set("Authorization", "Bearer k")
		autoReq.Header.Set("Content-Type", "application/json")
		autoRec := httptest.NewRecorder()
		h.ServeHTTP(autoRec, autoReq)
		if autoRec.Code != 200 {
			t.Fatalf("expected 200 when auto bypasses anth for image detail, got %d body=%s", autoRec.Code, autoRec.Body.String())
		}
		if anthCalls.Load() != beforeAnth {
			t.Fatalf("anthropic must not be called when image detail is set")
		}
		if respCalls.Load() != beforeResp+1 {
			t.Fatalf("expected native candidate to be called once")
		}
	})
}

func TestResponsesToAnthropicReuseIsolationInMixedPool(t *testing.T) {
	var decCalls atomic.Int32
	var anthCalls atomic.Int32
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_r1",
			"type":"message",
			"role":"assistant",
			"content":[{"type":"tool_use","id":"tu_a","name":"ping","input":{}}],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":5,"output_tokens":3}
		}`)
	}))
	defer anthSrv.Close()

	respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_r1","object":"response","status":"completed","model":"gpt-4.1","output":[{"id":"fc_n","type":"function_call","call_id":"tu_n","name":"ping","arguments":"{}","status":"completed"}],"usage":{"input_tokens":5,"output_tokens":3}}`)
	}))
	defer respSrv.Close()

	h, _, closeFn := newE2EResponsesAnthropicServer(t, anthSrv.URL, respSrv.URL, func(c []routing.Model) string {
		decCalls.Add(1)
		return "anth"
	})
	defer closeFn()

	req1 := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
		"model":"auto",
		"input":"ping",
		"tools":[{"type":"function","name":"ping","strict":false,"parameters":{"type":"object"}}]
	}`))
	req1.Header.Set("Authorization", "Bearer k")
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("turn1 expected 200, got %d body=%s", rec1.Code, rec1.Body.String())
	}

	// Continuation after cross-protocol anthropic turn must NOT hit reuse cache; decider must be invoked again.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
		"model":"auto",
		"input":[
			{"role":"user","content":"ping"},
			{"id":"fc_tu_a","type":"function_call","call_id":"tu_a","name":"ping","arguments":"{}","status":"completed"},
			{"type":"function_call_output","call_id":"tu_a","output":"pong"}
		],
		"tools":[{"type":"function","name":"ping","strict":false,"parameters":{"type":"object"}}]
	}`))
	req2.Header.Set("Authorization", "Bearer k")
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("turn2 expected 200, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	if decCalls.Load() != 2 {
		t.Fatalf("expected decider to run twice (no cross-protocol reuse publish/hit), got %d", decCalls.Load())
	}
}
