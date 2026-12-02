package httptransport

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/zerone-agents/jev-model-router/internal/inference"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const googleHTTPExtra = `{"google":{"thought_signature":"opaque+/=DO_NOT_ROUTE"}}`
const googleHTTPTool = `{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":` + googleHTTPExtra + `}`

func googleSignatureHandler(t *testing.T, endpoint string, fallback bool) http.Handler {
	t.Helper()
	g, err := provider.New(func(string) ([]byte, error) { return []byte("test"), nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.(io.Closer).Close() })
	cfg := snapshot()
	cfg.Providers[0].BaseURL = endpoint
	cfg.Models[0].UpstreamName = "generic-signing-model"
	cfg.Models[0].Capabilities.Tools = true
	cfg.Decision.Model = "test-decider"
	limits := Limits{}
	if fallback {
		backup := cfg.Models[0]
		backup.ID, backup.UpstreamName = "backup", "backup-upstream"
		cfg.Models = append(cfg.Models, backup)
		limits.Fallback = inference.DefaultFallbackConfig()
	}
	store := testStore{cfg}
	planner := &routing.Planner{PrepareCheck: provider.PrepareCheck, Decider: fallbackDecider{}}
	svc := management.New(store, nil)
	(&management.Checks{Store: store, Planner: planner, Generator: g}).Register(svc)
	return NewHandler(svc, store, planner, &routing.Executor{Generator: g}, func(token string) (management.Principal, error) {
		role := "inference"
		if token == "Bearer settings" {
			role = "settings"
		}
		return management.Principal{Role: role}, nil
	}, limits)
}

func googleHTTPCall(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if strings.HasPrefix(path, "/admin/") {
		r.Header.Set("Authorization", "Bearer settings")
	}
	h.ServeHTTP(w, r)
	return w
}

func TestGoogleSignaturesPublicChatAndInspection(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			var calls atomic.Int32
			captured := make(chan map[string]json.RawMessage, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				captured <- body
				first := calls.Add(1) == 1
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					if first {
						fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[%s]}}]}\n\n", strings.Replace(googleHTTPTool, `{"id":`, `{"index":0,"id":`, 1))
						// No role, text, calls or finish: the signature itself is payload.
						fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"extra_content\":%s}}]}\n\n", googleHTTPExtra)
						fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
					} else {
						fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
					}
					fmt.Fprint(w, "data: [DONE]\n\n")
				} else if first {
					fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"","extra_content":%s,"tool_calls":[%s]},"finish_reason":"tool_calls"}]}`, googleHTTPExtra, googleHTTPTool)
				} else {
					fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
				}
			}))
			defer upstream.Close()
			h := googleSignatureHandler(t, upstream.URL, false)
			body := fmt.Sprintf(`{"model":"external","stream":%t,"reasoning_effort":"high","messages":[{"role":"user","content":"lookup"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]}`, streaming)
			first := googleHTTPCall(h, "POST", "/v1/chat/completions", body)
			if first.Code != 200 || first.Header().Get("X-Request-ID") == "" {
				t.Fatalf("first response: %d %s", first.Code, first.Body.String())
			}
			assistant := map[string]json.RawMessage{"role": json.RawMessage(`"assistant"`), "content": json.RawMessage(`""`)}
			frames := []string{first.Body.String()}
			if streaming {
				frames = strings.Split(first.Body.String(), "\n")
				if !strings.Contains(first.Body.String(), "data: [DONE]") {
					t.Fatal("first stream did not finish")
				}
			}
			for _, frame := range frames {
				if streaming {
					if !strings.HasPrefix(frame, "data: {") {
						continue
					}
					frame = strings.TrimPrefix(frame, "data: ")
				}
				var response struct {
					Model   string
					Choices []struct {
						Message map[string]json.RawMessage
						Delta   map[string]json.RawMessage
					}
				}
				if err := json.Unmarshal([]byte(frame), &response); err != nil {
					t.Fatal(err)
				}
				if response.Model != "external" {
					t.Fatal("public model ID changed")
				}
				for _, choice := range response.Choices {
					fields := choice.Message
					if streaming {
						fields = choice.Delta
					}
					for _, key := range []string{"extra_content", "tool_calls"} {
						if fields[key] != nil {
							assistant[key] = fields[key]
						}
					}
				}
			}
			if string(assistant["extra_content"]) != googleHTTPExtra || !strings.Contains(string(assistant["tool_calls"]), googleHTTPExtra) {
				t.Fatalf("public response dropped signature: %s", first.Body.String())
			}
			var tools []map[string]json.RawMessage
			_ = json.Unmarshal(assistant["tool_calls"], &tools)
			delete(tools[0], "index") // Stream index is not part of historical calls.
			assistant["tool_calls"], _ = json.Marshal(tools)
			var request map[string]any
			_ = json.Unmarshal([]byte(body), &request)
			request["messages"] = append(request["messages"].([]any), assistant, map[string]string{"role": "tool", "tool_call_id": "call_1", "content": "result"})
			secondBody, _ := json.Marshal(request)

			// An Agent discovers the runtime input schema and validates the exact
			// continuation before using the shared management inspection capability.
			discovery := googleHTTPCall(h, "GET", "/admin/v1/schema/route.inspect", "")
			var catalog struct {
				Data struct {
					InputSchema any `json:"input_schema"`
				}
			}
			if discovery.Code != 200 || json.Unmarshal(discovery.Body.Bytes(), &catalog) != nil {
				t.Fatalf("discovery failed: %s", discovery.Body.String())
			}
			compiler := jsonschema.NewCompiler()
			if err := compiler.AddResource("https://router.invalid/live-schema", catalog.Data.InputSchema); err != nil {
				t.Fatal(err)
			}
			schema, err := compiler.Compile("https://router.invalid/live-schema")
			if err != nil {
				t.Fatal(err)
			}
			var input any
			_ = json.Unmarshal(secondBody, &input)
			if err = schema.Validate(input); err != nil {
				t.Fatal("discovered schema rejected signed history:", err)
			}
			inspect := googleHTTPCall(h, "POST", "/admin/v1/call/route.inspect", `{"input":`+string(secondBody)+`}`)
			if inspect.Code != 200 || !strings.Contains(inspect.Body.String(), `"model_id":"external"`) || calls.Load() != 1 || strings.Contains(inspect.Body.String(), "DO_NOT_ROUTE") {
				t.Fatalf("inspection failed or generated/leaked content: %d %s", inspect.Code, inspect.Body.String())
			}
			second := googleHTTPCall(h, "POST", "/v1/chat/completions", string(secondBody))
			if second.Code != 200 || !strings.Contains(second.Body.String(), `"content":"done"`) || (streaming && !strings.Contains(second.Body.String(), "data: [DONE]")) || calls.Load() != 2 {
				t.Fatalf("continuation failed: %d %s", second.Code, second.Body.String())
			}
			<-captured
			wire := <-captured
			var history []map[string]json.RawMessage
			_ = json.Unmarshal(wire["messages"], &history)
			if len(history) != 3 || string(wire["reasoning_effort"]) != `"high"` {
				t.Fatal("history or effort changed")
			}
			var got, want any
			_ = json.Unmarshal(history[1]["extra_content"], &got)
			_ = json.Unmarshal(assistant["extra_content"], &want)
			if !reflect.DeepEqual(got, want) || !strings.Contains(string(history[1]["tool_calls"]), googleHTTPExtra) {
				t.Fatal("signature changed on upstream history wire")
			}
		})
	}
}

func TestGoogleSignatureOnlyStreamCommitsBeforeFailure(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"extra_content\":%s}}]}\n\n", googleHTTPExtra)
			w.(http.Flusher).Flush()
			return // Truncated stream after opaque continuation state was emitted.
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"backup\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	h := googleSignatureHandler(t, upstream.URL, true)
	w := googleHTTPCall(h, "POST", "/v1/chat/completions", `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if calls.Load() != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), googleHTTPExtra) || !strings.Contains(w.Body.String(), `"error"`) || strings.Contains(w.Body.String(), "data: [DONE]") || strings.Contains(w.Body.String(), "backup") {
		t.Fatalf("signature-only output lost or retried: calls=%d status=%d body=%s", calls.Load(), w.Code, w.Body.String())
	}
}
