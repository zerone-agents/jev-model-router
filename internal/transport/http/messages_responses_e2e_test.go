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

func newE2EMessagesResponsesServer(t *testing.T, respURL, anthURL string, pick func([]routing.Model) string) (http.Handler, func()) {
	t.Helper()
	gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	snap := routing.Snapshot{
		Version: 1,
		Providers: []routing.Provider{
			{ID: "p-resp", BaseURL: respURL, Protocol: routing.ProtocolOpenAIResponses, SecretRef: "k"},
			{ID: "p-anth", BaseURL: anthURL, Protocol: routing.ProtocolAnthropic, SecretRef: "k"},
		},
		Models: []routing.Model{
			{ID: "resp", ProviderID: "p-resp", UpstreamName: "gpt-4.1", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 200000, Tools: true, Images: true}},
			{ID: "anth", ProviderID: "p-anth", UpstreamName: "claude-sonnet-4-5", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 200000, Tools: true, Images: true}},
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
	return h, func() {
		if c, ok := gen.(io.Closer); ok {
			_ = c.Close()
		}
	}
}

func TestMessagesToResponsesE2EErrorCodesAndReuseIsolation(t *testing.T) {
	var respCalls, anthCalls, decCalls atomic.Int32
	var lastRespBody map[string]any
	respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &lastRespBody)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), "function_call_output") {
			_, _ = io.WriteString(w, `{"id":"resp_2","object":"response","status":"completed","model":"gpt-4.1","output":[{"id":"m2","type":"message","role":"assistant","content":[{"type":"output_text","text":"sunny"}]}],"usage":{"input_tokens":20,"output_tokens":3}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-4.1","output":[{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"checking"}]},{"id":"fc_1","type":"function_call","call_id":"call_w1","name":"weather","arguments":"{\"city\":\"Tokyo\"}"}],"usage":{"input_tokens":55,"input_tokens_details":{"cached_tokens":40},"output_tokens":8}}`)
	}))
	defer respSrv.Close()

	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_a","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"native-anth"}],"stop_reason":"stop_sequence","stop_sequence":"END","usage":{"input_tokens":5,"output_tokens":2}}`)
	}))
	defer anthSrv.Close()

	h, closeFn := newE2EMessagesResponsesServer(t, respSrv.URL, anthSrv.URL, func(c []routing.Model) string {
		decCalls.Add(1)
		return c[0].ID
	})
	defer closeFn()

	doPost := func(body string, beta string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("x-api-key", "k")
		req.Header.Set("anthropic-version", "2023-06-01")
		if beta != "" {
			req.Header.Set("anthropic-beta", beta)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("explicit incompatible request returns 400 invalid_request_error with 0 upstream calls", func(t *testing.T) {
		before := respCalls.Load()
		rec := doPost(`{"model":"resp","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`, "")
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_request_error") {
			t.Fatalf("expected 400 invalid_request_error, got %d body=%s", rec.Code, rec.Body.String())
		}
		recBeta := doPost(`{"model":"resp","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, "prompt-caching-2024-07-31")
		if recBeta.Code != 400 || !strings.Contains(recBeta.Body.String(), "invalid_request_error") {
			t.Fatalf("expected 400 for anthropic-beta, got %d body=%s", recBeta.Code, recBeta.Body.String())
		}
		if respCalls.Load() != before {
			t.Fatalf("expected 0 upstream calls")
		}
	})

	t.Run("explicit strict on HTTP tools rejected by schema (400); omitted strict sends false", func(t *testing.T) {
		before := respCalls.Load()
		recTrue := doPost(`{
			"model":"resp",
			"max_tokens":64,
			"messages":[{"role":"user","content":"hi"}],
			"tools":[{"name":"weather","strict":true,"input_schema":{"type":"object"}}]
		}`, "")
		if recTrue.Code != 400 || !strings.Contains(recTrue.Body.String(), "invalid_request_error") {
			t.Fatalf("expected 400 for explicit strict:true, got %d body=%s", recTrue.Code, recTrue.Body.String())
		}
		recFalse := doPost(`{
			"model":"resp",
			"max_tokens":64,
			"messages":[{"role":"user","content":"hi"}],
			"tools":[{"name":"weather","strict":false,"input_schema":{"type":"object"}}]
		}`, "")
		if recFalse.Code != 400 || !strings.Contains(recFalse.Body.String(), "invalid_request_error") {
			t.Fatalf("expected 400 for explicit strict:false, got %d body=%s", recFalse.Code, recFalse.Body.String())
		}
		if respCalls.Load() != before {
			t.Fatalf("expected 0 upstream calls on schema rejection")
		}

		recOmit := doPost(`{
			"model":"resp",
			"max_tokens":64,
			"messages":[{"role":"user","content":"weather"}],
			"tools":[{"name":"weather","input_schema":{"type":"object"}}]
		}`, "")
		if recOmit.Code != 200 {
			t.Fatalf("expected 200 for omitted strict, got %d body=%s", recOmit.Code, recOmit.Body.String())
		}
		tools, _ := lastRespBody["tools"].([]any)
		if len(tools) != 1 || tools[0].(map[string]any)["strict"] != false {
			t.Fatalf("expected outbound strict:false, got %#v", lastRespBody["tools"])
		}
	})

	t.Run("auto excludes incompatible responses candidate and routes to native anthropic", func(t *testing.T) {
		beforeResp := respCalls.Load()
		beforeAnth := anthCalls.Load()
		rec := doPost(`{"model":"auto","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`, "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "native-anth") {
			t.Fatalf("expected 200 native-anth, got %d body=%s", rec.Code, rec.Body.String())
		}
		if respCalls.Load() != beforeResp || anthCalls.Load() != beforeAnth+1 {
			t.Fatalf("expected only native anthropic called")
		}
	})

	t.Run("auto returns 422 no_candidates when all candidates excluded", func(t *testing.T) {
		gen, _ := provider.New(func(string) ([]byte, error) { return []byte("k"), nil })
		if c, ok := gen.(io.Closer); ok {
			defer c.Close()
		}
		snap := routing.Snapshot{
			Version:   1,
			Providers: []routing.Provider{{ID: "p-resp", BaseURL: respSrv.URL, Protocol: routing.ProtocolOpenAIResponses, SecretRef: "k"}},
			Models:    []routing.Model{{ID: "resp", ProviderID: "p-resp", UpstreamName: "gpt-4.1", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 200000, Tools: true}}},
			Decision:  routing.DecisionConfig{Model: "dec"},
		}
		planner := &routing.Planner{
			Decider: deciderFunc(func(context.Context, routing.DecisionConfig, routing.DecisionInput) (routing.Decision, error) {
				return routing.Decision{ModelID: "resp"}, nil
			}),
			Check:        provider.Check,
			PrepareCheck: provider.PrepareCheck,
			Reuse:        reuse.New(reuse.DefaultConfig()).Scope(reuse.Digest{}, 16<<20),
		}
		hOnly := NewHandler(nil, responsesTestStore{snapshot: snap}, planner, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}, Limits{})
		before := respCalls.Load()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"auto","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", "k")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		hOnly.ServeHTTP(rec, req)
		if rec.Code != 422 || !strings.Contains(rec.Body.String(), "no_candidates") {
			t.Fatalf("expected 422 no_candidates, got %d body=%s", rec.Code, rec.Body.String())
		}
		if respCalls.Load() != before {
			t.Fatalf("expected 0 upstream calls")
		}
	})

	t.Run("reuse isolated for cross-protocol responses target", func(t *testing.T) {
		beforeDec := decCalls.Load()
		rec1 := doPost(`{
			"model":"auto",
			"max_tokens":64,
			"messages":[{"role":"user","content":"weather in Tokyo?"}],
			"tools":[{"name":"weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]
		}`, "")
		if rec1.Code != 200 {
			t.Fatalf("turn1 expected 200, got %d body=%s", rec1.Code, rec1.Body.String())
		}
		if lastRespBody["store"] != false {
			t.Fatalf("expected outbound store:false, got %v", lastRespBody["store"])
		}
		var r1 struct {
			Content []json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(rec1.Body.Bytes(), &r1)
		turn2Body, _ := json.Marshal(map[string]any{
			"model":      "auto",
			"max_tokens": 64,
			"messages": []any{
				map[string]any{"role": "user", "content": "weather in Tokyo?"},
				map[string]any{"role": "assistant", "content": r1.Content},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_w1", "content": "22C"}}},
			},
			"tools": []any{map[string]any{"name": "weather", "input_schema": map[string]any{"type": "object"}}},
		})
		rec2 := doPost(string(turn2Body), "")
		if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "sunny") {
			t.Fatalf("turn2 expected 200 sunny, got %d body=%s", rec2.Code, rec2.Body.String())
		}
		if decCalls.Load()-beforeDec != 2 {
			t.Fatalf("expected decider invoked twice (no cross-protocol reuse), got %d", decCalls.Load()-beforeDec)
		}
	})
}
