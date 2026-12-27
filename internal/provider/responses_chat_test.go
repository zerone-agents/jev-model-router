package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func chatTarget(url string) routing.Target {
	return routing.Target{
		Provider: routing.Provider{ID: "p-chat", BaseURL: url, SecretRef: "env:TEST_KEY", Protocol: routing.ProtocolOpenAI},
		Model:    routing.Model{ID: "public-chat", ProviderID: "p-chat", UpstreamName: "upstream-chat", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true, Images: true, StructuredOutput: true}},
	}
}

func TestStrictFieldWhitelistAndStrictToolSemantics(t *testing.T) {
	respTg := responsesTarget("http://127.0.0.1")
	chatTg := chatTarget("http://127.0.0.1")

	t.Run("Responses to Chat rejects unknown fields, non-function tools, omitted strict, summary, and ambiguous developer", func(t *testing.T) {
		rejects := []struct {
			name string
			body string
		}{
			{"unknown top-level field", `{"model":"m","input":"hi","unknown_flag":true}`},
			{"unknown nested reasoning field", `{"model":"m","input":"hi","reasoning":{"effort":"low","summary":"auto"}}`},
			{"web_search tool", `{"model":"m","input":"hi","tools":[{"type":"web_search"}]}`},
			{"function tool omitted strict", `{"model":"m","input":"hi","tools":[{"type":"function","name":"get_w","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}`},
			{"developer plus instructions", `{"model":"m","instructions":"sys","input":[{"role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`},
			{"developer plus system", `{"model":"m","input":[{"role":"system","content":"sys"},{"role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`},
			{"reasoning encrypted_content input", `{"model":"m","input":[{"type":"reasoning","encrypted_content":"abc"},{"role":"user","content":"hi"}]}`},
		}
		for _, tc := range rejects {
			t.Run(tc.name, func(t *testing.T) {
				prep, err := PrepareResponses(json.RawMessage(tc.body))
				if err != nil {
					t.Fatalf("PrepareResponses failed unexpectedly: %v", err)
				}
				err = prep.Check(chatTg)
				var rErr *routing.Error
				if !errors.As(err, &rErr) || rErr.Code != "unsupported_request" {
					t.Fatalf("expected unsupported_request for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("Responses to Chat preserves explicit strict true/false, parallel_tool_calls=false, and exact numbers", func(t *testing.T) {
		raw := `{
			"model":"public-chat",
			"input":[{"role":"developer","content":"be brief"},{"role":"user","content":"hi"}],
			"parallel_tool_calls":false,
			"tools":[
				{"type":"function","name":"opt_false","strict":false,"parameters":{"type":"object","properties":{"a":{"type":"integer","minimum":9007199254740993}}}},
				{"type":"function","name":"req_true","strict":true,"parameters":{"type":"object","properties":{"b":{"type":"string"}},"required":["b"],"additionalProperties":false}}
			],
			"tool_choice":{"type":"function","name":"opt_false"},
			"text":{"format":{"type":"json_schema","name":"out","strict":true,"schema":{"type":"object","properties":{"n":{"minimum":9007199254740993}}}}}
		}`
		prep, err := PrepareResponses(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("PrepareResponses failed: %v", err)
		}
		out, err := buildChatBodyFromResponses(chatTg, prep)
		if err != nil {
			t.Fatalf("buildChatBodyFromResponses failed: %v", err)
		}
		s := string(out)
		for _, want := range []string{
			`"parallel_tool_calls":false`,
			`"role":"system"`,
			`"strict":false`,
			`"strict":true`,
			`9007199254740993`,
			`"model":"upstream-chat"`,
			`"response_format"`,
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("expected %s in converted Chat body, got %s", want, s)
			}
		}
	})

	t.Run("Chat to Responses rejects n>1, stop, logprobs, chat_template_kwargs, unknown fields, extra_content", func(t *testing.T) {
		rejects := []struct {
			name string
			body string
		}{
			{"n > 1", `{"model":"m","messages":[{"role":"user","content":"hi"}],"n":2}`},
			{"stop sequence", `{"model":"m","messages":[{"role":"user","content":"hi"}],"stop":["END"]}`},
			{"logprobs", `{"model":"m","messages":[{"role":"user","content":"hi"}],"logprobs":true}`},
			{"top_logprobs", `{"model":"m","messages":[{"role":"user","content":"hi"}],"top_logprobs":2}`},
			{"chat_template_kwargs", `{"model":"m","messages":[{"role":"user","content":"hi"}],"chat_template_kwargs":{"enable_thinking":true}}`},
			{"unknown top-level field", `{"model":"m","messages":[{"role":"user","content":"hi"}],"foo_bar":1}`},
			{"extra_content thought signature", `{"model":"m","messages":[{"role":"assistant","content":"ok","extra_content":{"google":{"thought_signature":"sig"}}}]}`},
		}
		for _, tc := range rejects {
			t.Run(tc.name, func(t *testing.T) {
				var req routing.Request
				if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
					t.Fatalf("unmarshal failed: %v", err)
				}
				err := Check(respTg, req)
				var rErr *routing.Error
				if !errors.As(err, &rErr) || rErr.Code != "unsupported_request" {
					t.Fatalf("expected unsupported_request for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("Chat to Responses writes strict:false when omitted and forces store:false + preserves developer", func(t *testing.T) {
		raw := `{
			"model":"public-resp",
			"messages":[{"role":"developer","content":"dev rule"},{"role":"user","content":"hi"}],
			"parallel_tool_calls":false,
			"tools":[
				{"type":"function","function":{"name":"omitted_strict","parameters":{"type":"object","properties":{"opt":{"type":"string"}}}}},
				{"type":"function","function":{"name":"explicit_true","strict":true,"parameters":{"type":"object","properties":{},"additionalProperties":false}}}
			]
		}`
		var req routing.Request
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		out, err := buildResponsesBodyFromChat(respTg, req)
		if err != nil {
			t.Fatalf("buildResponsesBodyFromChat failed: %v", err)
		}
		s := string(out)
		for _, want := range []string{
			`"store":false`,
			`"role":"developer"`,
			`"parallel_tool_calls":false`,
			`"name":"omitted_strict","parameters":{"type":"object","properties":{"opt":{"type":"string"}}},"strict":false`,
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("expected %s in converted Responses body, got %s", want, s)
			}
		}
		if !strings.Contains(s, `"strict":true`) {
			t.Fatalf("expected explicit strict:true preserved, got %s", s)
		}
	})
}

func TestOutputValidationAndReasoningNoSwap(t *testing.T) {
	t.Run("Responses output with unknown item or encrypted_content fails 502", func(t *testing.T) {
		for _, body := range []string{
			`{"id":"resp_1","object":"response","status":"completed","output":[{"type":"web_search_call","id":"ws_1"}]}`,
			`{"id":"resp_2","object":"response","status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"secret"}]}`,
			`{"id":"resp_3","object":"response","status":"completed","output":[{"type":"reasoning","id":"rs_2","summary":[{"type":"summary_text","text":"hi"}]}]}`,
		} {
			if _, err := convertResponsesToChatCompletion(json.RawMessage(body), "m"); err == nil {
				t.Fatalf("expected output validation error for %s", body)
			}
		}
	})

	t.Run("Chat output with reasoning_content fails instead of swapping to summary", func(t *testing.T) {
		body := `{"id":"chatcmpl_1","created":1,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi","reasoning_content":"internal thought"}}]}`
		if _, err := convertChatCompletionToResponses(json.RawMessage(body), "m"); err == nil {
			t.Fatal("expected error when Chat returns reasoning_content")
		}
	})

	t.Run("refusal preserved in both directions", func(t *testing.T) {
		chatBody := `{"id":"chatcmpl_r","created":1,"choices":[{"finish_reason":"stop","message":{"role":"assistant","refusal":"cannot comply"}}]}`
		respRaw, err := convertChatCompletionToResponses(json.RawMessage(chatBody), "m")
		if err != nil {
			t.Fatalf("Chat->Responses refusal failed: %v", err)
		}
		if !strings.Contains(string(respRaw), `"type":"refusal"`) || !strings.Contains(string(respRaw), `cannot comply`) {
			t.Fatalf("refusal lost in Chat->Responses: %s", string(respRaw))
		}
		back, err := convertResponsesToChatCompletion(respRaw, "m")
		if err != nil {
			t.Fatalf("Responses->Chat refusal failed: %v", err)
		}
		if back.Choices[0].Message.Refusal == nil || *back.Choices[0].Message.Refusal != "cannot comply" {
			t.Fatalf("refusal lost in Responses->Chat: %+v", back.Choices[0].Message)
		}
	})
}

func TestResponsesToChatSSEParallelToolIndexesAndCallID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_par\",\"created_at\":1,\"model\":\"upstream-resp\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
				"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"id\":\"fc_item_A\",\"type\":\"function_call\",\"call_id\":\"call_A\",\"name\":\"tool_a\",\"arguments\":\"\"}}\n\n" +
				"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":2,\"output_index\":1,\"item\":{\"id\":\"fc_item_B\",\"type\":\"function_call\",\"call_id\":\"call_B\",\"name\":\"tool_b\",\"arguments\":\"\"}}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":3,\"item_id\":\"fc_item_A\",\"output_index\":0,\"delta\":\"{\\\"x\\\":1\"}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":4,\"item_id\":\"fc_item_B\",\"output_index\":1,\"delta\":\"{\\\"y\\\":2}\"}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":5,\"item_id\":\"fc_item_A\",\"output_index\":0,\"delta\":\"}\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":6,\"response\":{\"id\":\"resp_par\",\"created_at\":1,\"model\":\"upstream-resp\",\"status\":\"completed\",\"output\":[]}}\n\n",
		))
	}))
	defer srv.Close()

	g, err := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer g.(*bifrostGenerator).Close()

	var req routing.Request
	_ = json.Unmarshal([]byte(`{"model":"public-resp","messages":[{"role":"user","content":"call both"}],"stream":true}`), &req)
	st, err := g.(*bifrostGenerator).Stream(context.Background(), responsesTarget(srv.URL+"/v1"), req)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer st.Close()

	ids := map[int]string{}
	args := map[int]string{}
	var finish string
	for {
		ev, err := st.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		for _, ch := range ev.Choices {
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
			if ch.Delta != nil {
				for _, tc := range ch.Delta.ToolCalls {
					if tc.Index == nil {
						t.Fatal("missing tool_call index")
					}
					if tc.ID != "" {
						ids[*tc.Index] = tc.ID
					}
					args[*tc.Index] += tc.Function.Arguments
				}
			}
		}
	}
	if ids[0] != "call_A" || ids[1] != "call_B" {
		t.Fatalf("expected Chat tool IDs to equal call_id (call_A/call_B) at indexes 0/1, got %+v", ids)
	}
	if args[0] != `{"x":1}` || args[1] != `{"y":2}` {
		t.Fatalf("interleaved args corrupted: %+v", args)
	}
	if finish != "tool_calls" {
		t.Fatalf("expected finish_reason tool_calls, got %q", finish)
	}

	// Verify next-turn replay with both tool results converts cleanly.
	replay := `{"model":"public-resp","messages":[
		{"role":"user","content":"call both"},
		{"role":"assistant","tool_calls":[
			{"id":"call_A","type":"function","function":{"name":"tool_a","arguments":"{\"x\":1}"}},
			{"id":"call_B","type":"function","function":{"name":"tool_b","arguments":"{\"y\":2}"}}
		]},
		{"role":"tool","tool_call_id":"call_A","content":"okA"},
		{"role":"tool","tool_call_id":"call_B","content":"okB"}
	]}`
	var replayReq routing.Request
	_ = json.Unmarshal([]byte(replay), &replayReq)
	if _, err := buildResponsesBodyFromChat(responsesTarget(srv.URL+"/v1"), replayReq); err != nil {
		t.Fatalf("multi-turn parallel tool replay failed: %v", err)
	}
}

func TestChatToResponsesSSEEmptyToolClosureAndTrailingUsage(t *testing.T) {
	t.Run("empty arg tool closes exactly once and no usage still succeeds", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"chat_e\",\"created\":1,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_empty\",\"type\":\"function\",\"function\":{\"name\":\"noop\",\"arguments\":\"\"}}]}}]}\n\n" +
					"data: {\"id\":\"chat_e\",\"created\":1,\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		}))
		defer srv.Close()

		g, err := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		defer g.(*bifrostGenerator).Close()

		prep, _ := PrepareResponses(json.RawMessage(`{"model":"public-chat","input":"noop","stream":true}`))
		st, err := g.(*bifrostGenerator).StreamResponses(context.Background(), chatTarget(srv.URL+"/v1"), prep)
		if err != nil {
			t.Fatalf("StreamResponses failed: %v", err)
		}
		defer st.Close()

		argsDone, itemDone, completed := 0, 0, 0
		var completedData string
		for {
			ev, err := st.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			switch ev.Type {
			case "response.function_call_arguments.done":
				argsDone++
			case "response.output_item.done":
				itemDone++
			case "response.completed":
				completed++
				completedData = string(ev.Data)
			}
		}
		if argsDone != 1 || itemDone != 1 || completed != 1 {
			t.Fatalf("expected argsDone=1 itemDone=1 completed=1, got %d/%d/%d", argsDone, itemDone, completed)
		}
		if strings.Contains(completedData, `"usage"`) {
			t.Fatalf("must omit usage when upstream sent none, got %s", completedData)
		}
	})

	t.Run("explicit zero trailing usage preserved", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"chat_z\",\"created\":1,\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
					"data: {\"id\":\"chat_z\",\"created\":1,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: {\"id\":\"chat_z\",\"created\":1,\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0}}\n\n" +
					"data: [DONE]\n\n",
			))
		}))
		defer srv.Close()

		g, _ := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		defer g.(*bifrostGenerator).Close()

		prep, _ := PrepareResponses(json.RawMessage(`{"model":"public-chat","input":"hi","stream":true}`))
		st, err := g.(*bifrostGenerator).StreamResponses(context.Background(), chatTarget(srv.URL+"/v1"), prep)
		if err != nil {
			t.Fatalf("StreamResponses failed: %v", err)
		}
		defer st.Close()

		var completedData string
		for {
			ev, err := st.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ev.Type == "response.completed" {
				completedData = string(ev.Data)
			}
		}
		if !strings.Contains(completedData, `"input_tokens":0`) || !strings.Contains(completedData, `"output_tokens":0`) {
			t.Fatalf("expected explicit 0 usage preserved, got %s", completedData)
		}
	})

	t.Run("missing finish_reason or missing DONE fails without response.completed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sse  string
		}{
			{
				name: "missing finish_reason",
				sse:  "data: {\"id\":\"chat_nf\",\"created\":1,\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
			},
			{
				name: "disconnect without DONE",
				sse:  "data: {\"id\":\"chat_nd\",\"created\":1,\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"id\":\"chat_nd\",\"created\":1,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(tc.sse))
				}))
				defer srv.Close()

				g, _ := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
				defer g.(*bifrostGenerator).Close()

				prep, _ := PrepareResponses(json.RawMessage(`{"model":"public-chat","input":"hi","stream":true}`))
				st, err := g.(*bifrostGenerator).StreamResponses(context.Background(), chatTarget(srv.URL+"/v1"), prep)
				if err != nil {
					t.Fatalf("StreamResponses failed: %v", err)
				}
				defer st.Close()

				sawErr, sawCompleted := false, false
				for {
					ev, err := st.Next(context.Background())
					if err == io.EOF {
						break
					}
					if err != nil {
						sawErr = true
						break
					}
					if ev.Type == "response.completed" {
						sawCompleted = true
					}
				}
				if !sawErr || sawCompleted {
					t.Fatalf("expected error and no response.completed for %s, got sawErr=%v sawCompleted=%v", tc.name, sawErr, sawCompleted)
				}
			})
		}
	})
}
