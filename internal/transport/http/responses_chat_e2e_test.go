package httptransport

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestCrossProtocolResponsesChatEndToEnd(t *testing.T) {
	t.Run("POST /v1/responses -> openai Chat upstream (JSON + SSE)", func(t *testing.T) {
		var captured map[string]any
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("expected /v1/chat/completions, got %s", r.URL.Path)
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &captured)
			if captured["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"chat_s1\",\"created\":1,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"}}]}\n\n" +
						"data: {\"id\":\"chat_s1\",\"created\":1,\"choices\":[{\"delta\":{\"content\":\"world\"}}]}\n\n" +
						"data: {\"id\":\"chat_s1\",\"created\":1,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chat_j1","created":1,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi back"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
		}))
		defer upstream.Close()

		gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		if err != nil {
			t.Fatalf("provider.New failed: %v", err)
		}
		if c, ok := gen.(io.Closer); ok {
			defer c.Close()
		}

		snap := routing.Snapshot{
			Version:   1,
			Decision:  routing.DecisionConfig{BaseURL: "http://dec", Model: "jev", SecretRef: "env:DEC"},
			Providers: []routing.Provider{{ID: "p-chat", BaseURL: upstream.URL + "/v1", SecretRef: "env:K", Protocol: routing.ProtocolOpenAI}},
			Models:    []routing.Model{{ID: "chat-m", ProviderID: "p-chat", UpstreamName: "gpt-up", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}}},
		}
		h := NewHandler(nil, responsesTestStore{snapshot: snap}, &routing.Planner{Check: provider.Check, PrepareCheck: provider.PrepareCheck}, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}, Limits{})

		// Non-streaming
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"chat-m","input":"hi"}`))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("JSON expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"model":"chat-m"`) || !strings.Contains(rec.Body.String(), `"hi back"`) {
			t.Fatalf("unexpected JSON response: %s", rec.Body.String())
		}

		// Streaming
		sreq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"chat-m","input":"hi","stream":true}`))
		sreq.Header.Set("Authorization", "Bearer test")
		sreq.Header.Set("Content-Type", "application/json")
		srec := httptest.NewRecorder()
		h.ServeHTTP(srec, sreq)
		if srec.Code != 200 {
			t.Fatalf("SSE expected 200, got %d body=%s", srec.Code, srec.Body.String())
		}
		sbody := srec.Body.String()
		if !strings.Contains(sbody, "response.completed") || !strings.Contains(sbody, "hello world") {
			t.Fatalf("expected reassembled output and response.completed, got:\n%s", sbody)
		}
	})

	t.Run("POST /v1/chat/completions -> openai_responses upstream (JSON + forced store:false + strict:false)", func(t *testing.T) {
		var captured map[string]any
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/responses" {
				t.Errorf("expected /v1/responses, got %s", r.URL.Path)
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &captured)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_c1","object":"response","created_at":1,"model":"resp-up","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"converted ok"}]}],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}`))
		}))
		defer upstream.Close()

		gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		if err != nil {
			t.Fatalf("provider.New failed: %v", err)
		}
		if c, ok := gen.(io.Closer); ok {
			defer c.Close()
		}

		snap := routing.Snapshot{
			Version:   1,
			Decision:  routing.DecisionConfig{BaseURL: "http://dec", Model: "jev", SecretRef: "env:DEC"},
			Providers: []routing.Provider{{ID: "p-resp", BaseURL: upstream.URL + "/v1", SecretRef: "env:K", Protocol: routing.ProtocolOpenAIResponses}},
			Models:    []routing.Model{{ID: "resp-m", ProviderID: "p-resp", UpstreamName: "resp-up", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}}},
		}
		h := NewHandler(nil, responsesTestStore{snapshot: snap}, &routing.Planner{Check: provider.Check, PrepareCheck: provider.PrepareCheck}, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
			return management.Principal{ID: "inf", Role: "inference"}, nil
		}, Limits{})

		body := `{"model":"resp-m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		if store, ok := captured["store"].(bool); !ok || store {
			t.Fatalf("expected outbound store===false, got %#v", captured["store"])
		}
		tools, _ := captured["tools"].([]any)
		if len(tools) != 1 {
			t.Fatalf("expected 1 tool, got %#v", captured["tools"])
		}
		tool0, _ := tools[0].(map[string]any)
		if strict, ok := tool0["strict"].(bool); !ok || strict {
			t.Fatalf("expected omitted Chat tool strict to become strict:false, got %#v", tool0["strict"])
		}
		if !strings.Contains(rec.Body.String(), `"model":"resp-m"`) || !strings.Contains(rec.Body.String(), `"converted ok"`) {
			t.Fatalf("unexpected Chat response: %s", rec.Body.String())
		}
	})
}
