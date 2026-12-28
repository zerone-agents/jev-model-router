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

func TestMessagesToResponsesHTTPSSEOrderingAndSnapshotDedup(t *testing.T) {
	parseBlocks := func(t *testing.T, body string) map[int]string {
		t.Helper()
		blocks := map[int]string{}
		for _, line := range strings.Split(body, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			raw := strings.TrimPrefix(line, "data: ")
			var ev struct {
				Type  string `json:"type"`
				Index int    `json:"index"`
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			}
			if json.Unmarshal([]byte(raw), &ev) == nil && ev.Type == "content_block_delta" && ev.Delta.Type == "text_delta" {
				blocks[ev.Index] += ev.Delta.Text
			}
		}
		return blocks
	}

	for _, term := range []struct {
		name   string
		event  string
		status string
		extra  string
	}{
		{"completed", "response.completed", "completed", ""},
		{"incomplete", "response.incomplete", "incomplete", `,"incomplete_details":{"reason":"max_output_tokens"}`},
	} {
		t.Run(term.name, func(t *testing.T) {
			runCase := func(t *testing.T, sse string) string {
				t.Helper()
				respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, sse)
				}))
				defer respSrv.Close()
				anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(500)
				}))
				defer anthSrv.Close()

				h, closeFn := newE2EMessagesResponsesServer(t, respSrv.URL, anthSrv.URL, func(c []routing.Model) string {
					return "resp"
				})
				defer closeFn()

				req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"resp","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
				req.Header.Set("x-api-key", "k")
				req.Header.Set("anthropic-version", "2023-06-01")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != 200 {
					t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}

			t.Run("duplicate initial snapshot A does not emit A twice", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd1\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"A\"}}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"text\":\"A\"}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd1\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || len(blocks) != 1 {
					t.Fatalf("expected single block {0: \"A\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("prefix snapshot A then AB emits total AB", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd2\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"AB\"}}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"text\":\"AB\"}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd2\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"AB\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "AB" || len(blocks) != 1 {
					t.Fatalf("expected single block {0: \"AB\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("added [empty, C] then delta(0, A) emits 0=A and 1=C in order", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd3\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"\"},{\"type\":\"output_text\",\"text\":\"C\"}]}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"text\":\"A\"}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":1,\"text\":\"C\"}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd3\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"C\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || blocks[1] != "C" || len(blocks) != 2 {
					t.Fatalf("expected ordered blocks {0: \"A\", 1: \"C\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("open tool(0) then msg(1) with out-of-order B then A emits tool, A, B", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd4\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[]}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":1,\"item_id\":\"m1\",\"content_index\":1,\"delta\":\"B\"}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":1,\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd4\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\",\"arguments\":\"{}\"},{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[1] != "A" || blocks[2] != "B" || len(blocks) != 2 {
					t.Fatalf("expected tool at 0 and text {1: \"A\", 2: \"B\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("msg(0, [empty, C]) then tool(1) then delta(m/0, A) emits A, C, tool", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd5\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"\"},{\"type\":\"output_text\",\"text\":\"C\"}]}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"C\"}]}}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd5\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"C\"}]},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\",\"arguments\":\"{}\"}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || blocks[1] != "C" || len(blocks) != 2 {
					t.Fatalf("expected text {0: \"A\", 1: \"C\"} and tool at 2, got %#v\nbody:\n%s", blocks, body)
				}
				if !strings.Contains(body, `{"content_block":{"id":"c1","input":{},"name":"f1","type":"tool_use"},"index":2,"type":"content_block_start"}`) {
					t.Fatalf("expected tool_use at index 2, got:\n%s", body)
				}
			})

			t.Run("content_part.added 1=C before 0=A emits 0=A and 1=C", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd6\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[]}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":1,\"part\":{\"type\":\"output_text\",\"text\":\"C\"}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"output_index\":0,\"item_id\":\"m1\",\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"A\"}}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd6\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"C\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || blocks[1] != "C" || len(blocks) != 2 {
					t.Fatalf("expected ordered blocks {0: \"A\", 1: \"C\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("added m1(1,[B]) before m0(0,[A]) emits 0=A and 1=B", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd7\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd7\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]},{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || blocks[1] != "B" || len(blocks) != 2 {
					t.Fatalf("expected ordered blocks {0: \"A\", 1: \"B\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("added m1([B]) omitting output_index before m0(0,[A]) emits 0=A and 1=B", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd8\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd8\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]},{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || blocks[1] != "B" || len(blocks) != 2 {
					t.Fatalf("expected ordered blocks {0: \"A\", 1: \"B\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})

			t.Run("added m1([B]) omitting index then content_part.added(m1/0,B,index=1) then m0(0,[A]) emits 0=A and 1=B", func(t *testing.T) {
				sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rd9\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"output_index\":1,\"item_id\":\"m1\",\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"B\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rd9\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]},{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n"
				body := runCase(t, sse)
				if !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("expected clean message_stop, got:\n%s", body)
				}
				blocks := parseBlocks(t, body)
				if blocks[0] != "A" || blocks[1] != "B" || len(blocks) != 2 {
					t.Fatalf("expected ordered blocks {0: \"A\", 1: \"B\"}, got %#v\nbody:\n%s", blocks, body)
				}
			})
		})
	}
}

func TestMessagesToResponsesAll60Permutations(t *testing.T) {
	evMap := map[string]string{
		"dA": "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m0\",\"content_index\":0,\"delta\":\"A\"}\n\n",
		"nA": "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"item_id\":\"m0\",\"content_index\":0,\"text\":\"A\"}\n\n",
		"dB": "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m0\",\"content_index\":1,\"delta\":\"B\"}\n\n",
		"nB": "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"item_id\":\"m0\",\"content_index\":1,\"text\":\"B\"}\n\n",
		"aF": "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\"}}\n\n",
	}
	allEvents := []string{"dA", "nA", "dB", "nB", "aF"}
	var perms [][]string
	var generate func(used map[string]bool, cur []string)
	generate = func(used map[string]bool, cur []string) {
		if len(cur) == len(allEvents) {
			cp := append([]string(nil), cur...)
			perms = append(perms, cp)
			return
		}
		for _, e := range allEvents {
			if used[e] {
				continue
			}
			if e == "nA" && !used["dA"] {
				continue
			}
			if e == "nB" && !used["dB"] {
				continue
			}
			used[e] = true
			generate(used, append(cur, e))
			delete(used, e)
		}
	}
	generate(map[string]bool{}, nil)
	if len(perms) != 30 {
		t.Fatalf("expected 30 valid permutations, got %d", len(perms))
	}

	terminals := []struct {
		name   string
		event  string
		status string
		extra  string
	}{
		{"completed", "response.completed", "completed", ""},
		{"incomplete", "response.incomplete", "incomplete", `,"incomplete_details":{"reason":"max_output_tokens"}`},
	}

	for _, term := range terminals {
		for idx, p := range perms {
			label := term.name + "_" + strings.Join(p, "-")
			t.Run(label, func(t *testing.T) {
				var sb strings.Builder
				sb.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rp\"}}\n\n")
				sb.WriteString("event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m0\",\"type\":\"message\",\"content\":[]}}\n\n")
				for _, k := range p {
					sb.WriteString(evMap[k])
				}
				sb.WriteString("event: " + term.event + "\ndata: {\"type\":\"" + term.event + "\",\"response\":{\"id\":\"rp\",\"status\":\"" + term.status + "\"" + term.extra + ",\"output\":[{\"id\":\"m0\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"B\"}]},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\",\"arguments\":\"{}\"}]}}\n\n")
				sse := sb.String()

				respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, sse)
				}))
				defer respSrv.Close()
				anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(500)
				}))
				defer anthSrv.Close()

				h, closeFn := newE2EMessagesResponsesServer(t, respSrv.URL, anthSrv.URL, func([]routing.Model) string {
					return "resp"
				})
				defer closeFn()

				req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"resp","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
				req.Header.Set("x-api-key", "k")
				req.Header.Set("anthropic-version", "2023-06-01")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				body := rec.Body.String()
				if rec.Code != 200 || !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
					t.Fatalf("perm %d (%s) failed: code=%d body=%s", idx, label, rec.Code, body)
				}
				texts := map[int]string{}
				toolIdx := -1
				for _, line := range strings.Split(body, "\n") {
					if !strings.HasPrefix(line, "data: ") {
						continue
					}
					var ev struct {
						Type  string `json:"type"`
						Index int    `json:"index"`
						Block struct {
							Type string `json:"type"`
							ID   string `json:"id"`
							Name string `json:"name"`
						} `json:"content_block"`
						Delta struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"delta"`
					}
					if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
						continue
					}
					if ev.Type == "content_block_start" && ev.Block.Type == "tool_use" {
						if toolIdx != -1 || ev.Block.ID != "c1" || ev.Block.Name != "f1" {
							t.Fatalf("perm %d (%s) unexpected tool block: %+v", idx, label, ev)
						}
						toolIdx = ev.Index
					}
					if ev.Type == "content_block_delta" && ev.Delta.Type == "text_delta" {
						texts[ev.Index] += ev.Delta.Text
					}
				}
				if texts[0] != "A" || texts[1] != "B" || len(texts) != 2 || toolIdx != 2 {
					t.Fatalf("perm %d (%s) wrong order: texts=%#v toolIdx=%d", idx, label, texts, toolIdx)
				}
			})
		}
	}
}
