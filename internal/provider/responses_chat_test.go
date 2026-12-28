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

	t.Run("Chat output with reasoning_content maps to Responses reasoning summary_text", func(t *testing.T) {
		body := `{"id":"chatcmpl_1","created":1,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi","reasoning_content":"internal thought"}}]}`
		raw, err := convertChatCompletionToResponses(json.RawMessage(body), "m")
		if err != nil {
			t.Fatalf("unexpected error mapping reasoning_content: %v", err)
		}
		var out struct {
			Status string `json:"status"`
			Output []struct {
				ID      string `json:"id"`
				Type    string `json:"type"`
				Status  string `json:"status"`
				Summary []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"summary"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if out.Status != "completed" || len(out.Output) != 2 {
			t.Fatalf("unexpected output: %s", string(raw))
		}
		if out.Output[0].Type != "reasoning" || !strings.HasPrefix(out.Output[0].ID, "rs_") || out.Output[0].Status != "completed" {
			t.Fatalf("unexpected reasoning item: %+v", out.Output[0])
		}
		if len(out.Output[0].Summary) != 1 || out.Output[0].Summary[0].Type != "summary_text" || out.Output[0].Summary[0].Text != "internal thought" {
			t.Fatalf("unexpected reasoning summary: %+v", out.Output[0].Summary)
		}
		if out.Output[1].Type != "message" || len(out.Output[1].Content) != 1 || out.Output[1].Content[0].Text != "hi" {
			t.Fatalf("unexpected message item: %+v", out.Output[1])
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
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":6,\"response\":{\"id\":\"resp_par\",\"created_at\":1,\"model\":\"upstream-resp\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_item_A\",\"type\":\"function_call\",\"call_id\":\"call_A\",\"name\":\"tool_a\",\"arguments\":\"{\\\"x\\\":1}\"},{\"id\":\"fc_item_B\",\"type\":\"function_call\",\"call_id\":\"call_B\",\"name\":\"tool_b\",\"arguments\":\"{\\\"y\\\":2}\"}]}}\n\n",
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

func TestPR176ReviewFixes(t *testing.T) {
	chatTg := chatTarget("http://127.0.0.1")
	respTg := responsesTarget("http://127.0.0.1")

	t.Run("1. historical message.id replay succeeds while item_reference remains rejected", func(t *testing.T) {
		chatResp := `{"id":"chat_1","created":1,"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"hello","tool_calls":[{"id":"call_1","type":"function","function":{"name":"tool_1","arguments":"{}"}}]}}]}`
		converted, err := convertChatCompletionToResponses(json.RawMessage(chatResp), "public-chat")
		if err != nil {
			t.Fatalf("convertChatCompletionToResponses failed: %v", err)
		}
		var parsed struct {
			Output []json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(converted, &parsed); err != nil || len(parsed.Output) < 2 {
			t.Fatalf("unexpected converted output: %s", string(converted))
		}
		input := []json.RawMessage{json.RawMessage(`{"role":"user","content":"start"}`)}
		input = append(input, parsed.Output...)
		input = append(input, json.RawMessage(`{"type":"function_call_output","call_id":"call_1","output":"ok"}`))
		reqBody, _ := json.Marshal(map[string]any{"model": "public-chat", "input": input})

		prep, err := PrepareResponses(reqBody)
		if err != nil {
			t.Fatalf("PrepareResponses failed: %v", err)
		}
		chatBody, err := buildChatBodyFromResponses(chatTg, prep)
		if err != nil {
			t.Fatalf("replay with historical message.id failed: %v", err)
		}
		s := string(chatBody)
		for _, want := range []string{`"hello"`, `"call_1"`, `"role":"tool"`, `"ok"`} {
			if !strings.Contains(s, want) {
				t.Fatalf("replayed body missing %s: %s", want, s)
			}
		}
		if _, err := PrepareResponses(json.RawMessage(`{"model":"m","input":[{"type":"item_reference","id":"item_1"}]}`)); err == nil {
			t.Fatal("item_reference must remain rejected")
		}
	})

	t.Run("2. Responses->Chat SSE reconciles missing suffix, zero delta, conflict, and unknown completed item", func(t *testing.T) {
		runSSE := func(sse string) (string, string, error) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(sse))
			}))
			defer srv.Close()
			g, _ := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
			defer g.(*bifrostGenerator).Close()
			var req routing.Request
			_ = json.Unmarshal([]byte(`{"model":"public-resp","messages":[{"role":"user","content":"hi"}],"stream":true}`), &req)
			st, err := g.(*bifrostGenerator).Stream(context.Background(), responsesTarget(srv.URL+"/v1"), req)
			if err != nil {
				return "", "", err
			}
			defer st.Close()
			var args, finish string
			for {
				ev, err := st.Next(context.Background())
				if err == io.EOF {
					return args, finish, nil
				}
				if err != nil {
					return args, finish, err
				}
				for _, ch := range ev.Choices {
					if ch.FinishReason != nil {
						finish = *ch.FinishReason
					}
					if ch.Delta != nil {
						for _, tc := range ch.Delta.ToolCalls {
							args += tc.Function.Arguments
						}
					}
				}
			}
		}

		// Missing suffix reconciled from done/completed
		args, finish, err := runSSE(
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"\"}}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":1,\"item_id\":\"fc_1\",\"delta\":\"{\\\"a\\\":1\"}\n\n" +
				"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"sequence_number\":2,\"item_id\":\"fc_1\",\"arguments\":\"{\\\"a\\\":1}\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":{\"id\":\"r1\",\"created_at\":1,\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"{\\\"a\\\":1}\"}]}}\n\n",
		)
		if err != nil || args != `{"a":1}` || finish != "tool_calls" {
			t.Fatalf("expected reconciled {\"a\":1} / tool_calls, got args=%q finish=%q err=%v", args, finish, err)
		}

		// Zero deltas, args only in done/completed
		args, finish, err = runSSE(
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"\"}}\n\n" +
				"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"sequence_number\":1,\"item_id\":\"fc_1\",\"arguments\":\"{}\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"r2\",\"created_at\":1,\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"{}\"}]}}\n\n",
		)
		if err != nil || args != `{}` || finish != "tool_calls" {
			t.Fatalf("expected zero-delta {} / tool_calls, got args=%q finish=%q err=%v", args, finish, err)
		}

		// Conflict between delta and done fails
		_, _, err = runSSE(
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"\"}}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":1,\"item_id\":\"fc_1\",\"delta\":\"{\\\"a\\\":\"}\n\n" +
				"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"sequence_number\":2,\"item_id\":\"fc_1\",\"arguments\":\"{\\\"b\\\":1}\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":{\"id\":\"r3\",\"created_at\":1,\"status\":\"completed\",\"output\":[]}}\n\n",
		)
		if err == nil {
			t.Fatal("expected error on conflicting delta vs done arguments")
		}

		// Unknown item appearing only in completed fails
		_, _, err = runSSE(
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"r4\",\"created_at\":1,\"status\":\"completed\",\"output\":[{\"id\":\"fc_unknown\",\"type\":\"function_call\",\"call_id\":\"call_u\",\"name\":\"t\",\"arguments\":\"{}\"}]}}\n\n",
		)
		if err == nil {
			t.Fatal("expected error on unknown function_call item appearing only in completed")
		}
	})

	t.Run("3. unmappable thought signatures and reasoning_text rejected in JSON and SSE", func(t *testing.T) {
		chatSig := `{"id":"c1","created":1,"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"},"extra_content":{"google":{"thought_signature":"sig"}}}]}}]}`
		if _, err := convertChatCompletionToResponses(json.RawMessage(chatSig), "m"); err == nil {
			t.Fatal("expected error for Chat tool_calls.extra_content thought signature")
		}
		respReasoningText := `{"id":"r1","object":"response","status":"completed","output":[{"id":"rs_1","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"private"}]},{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}`
		if _, err := convertResponsesToChatCompletion(json.RawMessage(respReasoningText), "m"); err == nil {
			t.Fatal("expected error for Responses reasoning_text body")
		}
	})

	t.Run("4. parallel missing-index tools keep distinct indexes and output sorted by output_index", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"chat_m\",\"created\":1,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"t1\",\"arguments\":\"{\\\"x\\\":1}\"}},{\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"t2\",\"arguments\":\"{\\\"y\\\":2}\"}}]}}]}\n\n" +
					"data: {\"id\":\"chat_m\",\"created\":1,\"choices\":[{\"delta\":{\"content\":\"after tool\"}}]}\n\n" +
					"data: {\"id\":\"chat_m\",\"created\":1,\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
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

		var completed struct {
			Response struct {
				Output []struct {
					Type      string `json:"type"`
					CallID    string `json:"call_id"`
					Arguments string `json:"arguments"`
				} `json:"output"`
			} `json:"response"`
		}
		for {
			ev, err := st.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ev.Type == "response.completed" {
				_ = json.Unmarshal(ev.Data, &completed)
			}
		}
		if len(completed.Response.Output) != 3 {
			t.Fatalf("expected 3 output items, got %+v", completed.Response.Output)
		}
		if completed.Response.Output[0].Type != "function_call" || completed.Response.Output[0].CallID != "call_1" || completed.Response.Output[0].Arguments != `{"x":1}` {
			t.Fatalf("output[0] wrong: %+v", completed.Response.Output[0])
		}
		if completed.Response.Output[1].Type != "function_call" || completed.Response.Output[1].CallID != "call_2" || completed.Response.Output[1].Arguments != `{"y":2}` {
			t.Fatalf("output[1] wrong: %+v", completed.Response.Output[1])
		}
		if completed.Response.Output[2].Type != "message" {
			t.Fatalf("expected message sorted AFTER tools by output_index, got %+v", completed.Response.Output)
		}
	})

	t.Run("5. tool result content blocks convert bidirectionally and message.name rejected", func(t *testing.T) {
		prep, _ := PrepareResponses(json.RawMessage(`{"model":"public-chat","input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"res"}]}]}`))
		chatBody, err := buildChatBodyFromResponses(chatTg, prep)
		if err != nil {
			t.Fatalf("Responses->Chat tool result failed: %v", err)
		}
		if !strings.Contains(string(chatBody), `"type":"text"`) {
			t.Fatalf("expected input_text converted to text, got %s", string(chatBody))
		}

		var chatReq routing.Request
		_ = json.Unmarshal([]byte(`{"model":"public-resp","messages":[{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"res"}]}]}`), &chatReq)
		respBody, err := buildResponsesBodyFromChat(respTg, chatReq)
		if err != nil {
			t.Fatalf("Chat->Responses tool result failed: %v", err)
		}
		if !strings.Contains(string(respBody), `"type":"input_text"`) {
			t.Fatalf("expected text converted to input_text, got %s", string(respBody))
		}

		var badName routing.Request
		_ = json.Unmarshal([]byte(`{"model":"public-resp","messages":[{"role":"user","name":"alice","content":"hi"}]}`), &badName)
		if _, err := buildResponsesBodyFromChat(respTg, badName); err == nil {
			t.Fatal("expected unconsumed message.name to be rejected")
		}
	})

	t.Run("6. opened tool missing or duplicated in completed.output fails", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sse  string
		}{
			{
				name: "missing opened tool in completed.output",
				sse: "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"\"}}\n\n" +
					"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":1,\"item_id\":\"fc_1\",\"delta\":\"{\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"r_miss\",\"created_at\":1,\"status\":\"completed\",\"output\":[]}}\n\n",
			},
			{
				name: "duplicate item_id in completed.output",
				sse: "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"t\",\"arguments\":\"\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"r_dup\",\"created_at\":1,\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"arguments\":\"{}\"},{\"id\":\"fc_1\",\"type\":\"function_call\",\"arguments\":\"{}\"}]}}\n\n",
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
				var req routing.Request
				_ = json.Unmarshal([]byte(`{"model":"public-resp","messages":[{"role":"user","content":"hi"}],"stream":true}`), &req)
				st, err := g.(*bifrostGenerator).Stream(context.Background(), responsesTarget(srv.URL+"/v1"), req)
				if err != nil {
					t.Fatalf("Stream failed: %v", err)
				}
				defer st.Close()
				sawErr, sawFinish := false, false
				for {
					ev, err := st.Next(context.Background())
					if err == io.EOF {
						break
					}
					if err != nil {
						sawErr = true
						break
					}
					for _, ch := range ev.Choices {
						if ch.FinishReason != nil {
							sawFinish = true
						}
					}
				}
				if !sawErr || sawFinish {
					t.Fatalf("expected error and no finish_reason for %s, got sawErr=%v sawFinish=%v", tc.name, sawErr, sawFinish)
				}
			})
		}
	})

	t.Run("7. unknown reasoning content block type rejected in JSON and SSE", func(t *testing.T) {
		raw := `{"id":"r_unk","object":"response","status":"completed","output":[{"id":"rs_1","type":"reasoning","content":[{"type":"future_reasoning","data":"x"}]}]}`
		if _, err := convertResponsesToChatCompletion(json.RawMessage(raw), "m"); err == nil {
			t.Fatal("expected JSON error for unknown reasoning content block type")
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\",\"content\":[{\"type\":\"future_reasoning\",\"data\":\"x\"}]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"r_unk\",\"created_at\":1,\"status\":\"completed\",\"output\":[{\"id\":\"rs_1\",\"type\":\"reasoning\",\"content\":[{\"type\":\"future_reasoning\",\"data\":\"x\"}]}]}}\n\n",
			))
		}))
		defer srv.Close()
		g, _ := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		defer g.(*bifrostGenerator).Close()
		var req routing.Request
		_ = json.Unmarshal([]byte(`{"model":"public-resp","messages":[{"role":"user","content":"hi"}],"stream":true}`), &req)
		st, err := g.(*bifrostGenerator).Stream(context.Background(), responsesTarget(srv.URL+"/v1"), req)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		defer st.Close()
		sawErr := false
		for {
			_, err := st.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				sawErr = true
				break
			}
		}
		if !sawErr {
			t.Fatal("expected SSE error for unknown reasoning content block type")
		}
	})
}

func TestChatToResponsesReasoningOptionA(t *testing.T) {
	t.Run("JSON reasoning_content with tool_call and reasoning-only length", func(t *testing.T) {
		withTool := `{"id":"c_rt","created":10,"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"checking","reasoning_content":"need tool","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"a\"}"}}]}}]}`
		raw, err := convertChatCompletionToResponses(json.RawMessage(withTool), "ext-m")
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		var resp struct {
			Output []map[string]any `json:"output"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if len(resp.Output) != 3 {
			t.Fatalf("expected 3 output items (reasoning, message, function_call), got %d: %s", len(resp.Output), string(raw))
		}
		if resp.Output[0]["type"] != "reasoning" || resp.Output[1]["type"] != "message" || resp.Output[2]["type"] != "function_call" {
			t.Fatalf("unexpected order: %s", string(raw))
		}

		onlyReasoning := `{"id":"c_ro","created":11,"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"","reasoning_content":"truncated thought"}}]}`
		rawRO, err := convertChatCompletionToResponses(json.RawMessage(onlyReasoning), "ext-m")
		if err != nil {
			t.Fatalf("convert reasoning-only failed: %v", err)
		}
		var respRO struct {
			Status string           `json:"status"`
			Output []map[string]any `json:"output"`
		}
		if err := json.Unmarshal(rawRO, &respRO); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if respRO.Status != "incomplete" || len(respRO.Output) != 1 || respRO.Output[0]["type"] != "reasoning" {
			t.Fatalf("unexpected reasoning-only output: %s", string(rawRO))
		}
	})

	t.Run("SSE reasoning_content delta strict event sequence and aligned output_index", func(t *testing.T) {
		chunks := []string{
			`{"id":"cs_1","created":1,"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step 1 "}}]}`,
			`{"id":"cs_1","created":1,"choices":[{"index":0,"delta":{"reasoning_content":"step 2"}}]}`,
			`{"id":"cs_1","created":1,"choices":[{"index":0,"delta":{"content":"answer"}}]}`,
			`{"id":"cs_1","created":1,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`[DONE]`,
		}
		s := &chatToResponsesStream{
			target: routing.Target{Model: routing.Model{ID: "ext-m"}},
			tools:  map[int]*chatToolState{},
		}
		for _, ch := range chunks {
			if err := s.processChunk([]byte(ch)); err != nil {
				t.Fatalf("processChunk(%s) failed: %v", ch, err)
			}
		}
		if err := s.finalize(); err != nil {
			t.Fatalf("finalize failed: %v", err)
		}

		wantOrder := []string{
			"response.created",
			"response.in_progress",
			"response.output_item.added",
			"response.reasoning_summary_part.added",
			"response.reasoning_summary_text.delta",
			"response.reasoning_summary_text.delta",
			"response.reasoning_summary_text.done",
			"response.reasoning_summary_part.done",
			"response.output_item.done",
			"response.output_item.added",
			"response.content_part.added",
			"response.output_text.delta",
			"response.output_text.done",
			"response.content_part.done",
			"response.output_item.done",
			"response.completed",
		}
		if len(s.queue) != len(wantOrder) {
			got := make([]string, len(s.queue))
			for i, ev := range s.queue {
				got[i] = ev.Type
			}
			t.Fatalf("event count mismatch:\ngot:  %v\nwant: %v", got, wantOrder)
		}
		for i, want := range wantOrder {
			if s.queue[i].Type != want {
				t.Fatalf("event[%d] type = %s, want %s", i, s.queue[i].Type, want)
			}
			var payload map[string]any
			if err := json.Unmarshal(s.queue[i].Data, &payload); err != nil {
				t.Fatalf("event[%d] invalid json: %v", i, err)
			}
			if int(payload["sequence_number"].(float64)) != i {
				t.Fatalf("event[%d] sequence_number = %v, want %d", i, payload["sequence_number"], i)
			}
		}
		// Verify reasoning output_index == 0 and message output_index == 1.
		var rAdded, rDone, mAdded, mDone map[string]any
		_ = json.Unmarshal(s.queue[2].Data, &rAdded)
		_ = json.Unmarshal(s.queue[8].Data, &rDone)
		_ = json.Unmarshal(s.queue[9].Data, &mAdded)
		_ = json.Unmarshal(s.queue[14].Data, &mDone)
		if int(rAdded["output_index"].(float64)) != 0 || int(rDone["output_index"].(float64)) != 0 {
			t.Fatalf("reasoning output_index mismatch: added=%v done=%v", rAdded["output_index"], rDone["output_index"])
		}
		if int(mAdded["output_index"].(float64)) != 1 || int(mDone["output_index"].(float64)) != 1 {
			t.Fatalf("message output_index mismatch: added=%v done=%v", mAdded["output_index"], mDone["output_index"])
		}
		// Verify terminal response.completed output matches streamed items.
		var completed struct {
			Response struct {
				Status string `json:"status"`
				Output []struct {
					ID      string `json:"id"`
					Type    string `json:"type"`
					Status  string `json:"status"`
					Summary []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"summary"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal(s.queue[len(s.queue)-1].Data, &completed); err != nil {
			t.Fatalf("unmarshal completed failed: %v", err)
		}
		if len(completed.Response.Output) != 2 {
			t.Fatalf("expected 2 items in completed output, got %d", len(completed.Response.Output))
		}
		if completed.Response.Output[0].Type != "reasoning" || completed.Response.Output[0].Summary[0].Text != "step 1 step 2" {
			t.Fatalf("unexpected reasoning terminal output: %+v", completed.Response.Output[0])
		}
		if completed.Response.Output[1].Type != "message" || completed.Response.Output[1].Content[0].Text != "answer" {
			t.Fatalf("unexpected message terminal output: %+v", completed.Response.Output[1])
		}
	})

	t.Run("input replay accepts summary_text reasoning item and still rejects encrypted_content and content", func(t *testing.T) {
		replay := `[
			{"role":"user","content":"call tool"},
			{"id":"rs_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"plan"}]},
			{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}","status":"completed"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		]`
		msgs, _, _, err := convertResponsesInputToChat(json.RawMessage(replay))
		if err != nil {
			t.Fatalf("expected valid replay, got error: %v", err)
		}
		if len(msgs) != 3 {
			t.Fatalf("expected 3 chat messages, got %d: %#v", len(msgs), msgs)
		}
		asst := msgs[1].(map[string]any)
		if asst["role"] != "assistant" || asst["reasoning_content"] != "plan" {
			t.Fatalf("expected reasoning_content attached to assistant tool call message, got %#v", asst)
		}

		// Replay reasoning + assistant message attaches reasoning_content to assistant message.
		replayMsg := `[
			{"role":"user","content":"hi"},
			{"id":"rs_2","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"thinking"}]},
			{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello"}]},
			{"role":"user","content":"next"}
		]`
		msgs2, _, _, err := convertResponsesInputToChat(json.RawMessage(replayMsg))
		if err != nil {
			t.Fatalf("expected valid message replay, got error: %v", err)
		}
		asst2 := msgs2[1].(map[string]any)
		if asst2["reasoning_content"] != "thinking" {
			t.Fatalf("expected reasoning_content=thinking, got %#v", asst2)
		}

		// Empty summary accepted cleanly.
		emptySummary := `[{"id":"rs_3","type":"reasoning","summary":[]},{"role":"user","content":"hi"}]`
		if _, _, _, err := convertResponsesInputToChat(json.RawMessage(emptySummary)); err != nil {
			t.Fatalf("expected empty summary reasoning accepted, got %v", err)
		}

		// Still reject encrypted_content, raw content, and unknown summary part types.
		for _, tc := range []struct {
			name  string
			input string
		}{
			{"encrypted_content", `[{"type":"reasoning","encrypted_content":"abc"},{"role":"user","content":"hi"}]`},
			{"raw content", `[{"type":"reasoning","content":[{"type":"reasoning_text","text":"raw"}]},{"role":"user","content":"hi"}]`},
			{"unknown summary type", `[{"type":"reasoning","summary":[{"type":"other","text":"x"}]},{"role":"user","content":"hi"}]`},
			{"unattached before user message", `[{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"LATE"}]},{"role":"user","content":"next"}]`},
			{"unattached before system message", `[{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"LATE"}]},{"role":"system","content":"sys"}]`},
			{"unattached before developer message", `[{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"LATE"}]},{"role":"developer","content":"dev"}]`},
			{"unattached before function_call_output", `[{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"LATE"}]},{"type":"function_call_output","call_id":"call_1","output":"ok"}]`},
			{"unattached at end of input array", `[{"role":"user","content":"hi"},{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"LATE"}]}]`},
			{"replay with late reasoning before user", `[{"role":"user","content":"hi"},{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"think"}]},{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"text"}]},{"id":"rs_2","type":"reasoning","summary":[{"type":"summary_text","text":"LATE"}]},{"role":"user","content":"next"}]`},
		} {
			_, _, _, err := convertResponsesInputToChat(json.RawMessage(tc.input))
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			var re *routing.Error
			if !errors.As(err, &re) || re.Code != "unsupported_request" {
				t.Fatalf("expected unsupported_request for %s, got %v", tc.name, err)
			}
		}
	})

	t.Run("SSE rejects late reasoning_content after assistant content or tool_calls", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			chunks []string
		}{
			{
				name: "think then text then LATE",
				chunks: []string{
					`{"id":"cs_l1","created":1,"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think"}}]}`,
					`{"id":"cs_l1","created":1,"choices":[{"index":0,"delta":{"content":"text"}}]}`,
					`{"id":"cs_l1","created":1,"choices":[{"index":0,"delta":{"reasoning_content":"LATE"}}]}`,
				},
			},
			{
				name: "tool_call then LATE",
				chunks: []string{
					`{"id":"cs_l2","created":1,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`,
					`{"id":"cs_l2","created":1,"choices":[{"index":0,"delta":{"reasoning_content":"LATE"}}]}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := &chatToResponsesStream{
					target: routing.Target{Model: routing.Model{ID: "ext-m"}},
					tools:  map[int]*chatToolState{},
				}
				var gotErr error
				for _, ch := range tc.chunks {
					if err := s.processChunk([]byte(ch)); err != nil {
						gotErr = err
						break
					}
				}
				if gotErr == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				var re *routing.Error
				if !errors.As(gotErr, &re) || re.Code != "upstream_error" {
					t.Fatalf("expected upstream_error for %s, got %v", tc.name, gotErr)
				}
			})
		}
	})
}
