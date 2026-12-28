package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func respTargetForMessages(baseURL string) routing.Target {
	return routing.Target{
		Provider: routing.Provider{
			ID:        "p-resp",
			BaseURL:   baseURL,
			Protocol:  routing.ProtocolOpenAIResponses,
			SecretRef: "test-key",
		},
		Model: routing.Model{
			ID:           "m-resp",
			ProviderID:   "p-resp",
			UpstreamName: "gpt-4.1",
			Enabled:      true,
			Capabilities: routing.Capabilities{
				ContextLimit: 200000,
				Images:       true,
				Tools:        true,
			},
		},
	}
}

func TestMessagesToResponsesRequestValidationAndDefaults(t *testing.T) {
	target := respTargetForMessages("http://127.0.0.1")

	t.Run("forces store false and emits explicit strict false when omitted", func(t *testing.T) {
		raw := `{
			"model":"m-resp",
			"max_tokens":128,
			"system":"be concise",
			"messages":[{"role":"user","content":"hi"}],
			"tools":[{"name":"calc","description":"d","input_schema":{"type":"object","properties":{"n":{"const":9007199254740993}}}}],
			"tool_choice":{"type":"any","disable_parallel_tool_use":true},
			"metadata":{"user_id":"u1"}
		}`
		p, err := PrepareMessages(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("PrepareMessages: %v", err)
		}
		out, err := buildResponsesBodyFromMessages(target, p)
		if err != nil {
			t.Fatalf("buildResponsesBodyFromMessages: %v", err)
		}
		s := string(out)
		if !strings.Contains(s, `"store":false`) {
			t.Fatalf("expected outbound store:false, got %s", s)
		}
		if !strings.Contains(s, `"strict":false`) {
			t.Fatalf("expected explicit strict:false, got %s", s)
		}
		if !strings.Contains(s, "9007199254740993") {
			t.Fatalf("lost large integer precision in parameters: %s", s)
		}
		if !strings.Contains(s, `"tool_choice":"required"`) || !strings.Contains(s, `"parallel_tool_calls":false`) {
			t.Fatalf("unexpected tool_choice/parallel_tool_calls: %s", s)
		}
		if !strings.Contains(s, `"user":"u1"`) || !strings.Contains(s, `"instructions":"be concise"`) {
			t.Fatalf("unexpected user/instructions: %s", s)
		}
	})

	t.Run("explicit strict true is never downgraded to false (defense-in-depth behind HTTP schema)", func(t *testing.T) {
		raw := `{
			"model":"m-resp",
			"max_tokens":64,
			"messages":[{"role":"user","content":"hi"}],
			"tools":[{"name":"calc","input_schema":{"type":"object"},"strict":true}]
		}`
		p := &PreparedMessages{body: json.RawMessage(raw)}
		out, err := buildResponsesBodyFromMessages(target, p)
		if err != nil {
			t.Fatalf("buildResponsesBodyFromMessages: %v", err)
		}
		if !strings.Contains(string(out), `"strict":true`) {
			t.Fatalf("expected strict:true preserved, got %s", out)
		}
	})

	t.Run("rejects incompatible fields and history shapes", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"stop_sequences rejected", `{"model":"m-resp","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`},
			{"top_k rejected", `{"model":"m-resp","max_tokens":64,"top_k":10,"messages":[{"role":"user","content":"hi"}]}`},
			{"thinking rejected", `{"model":"m-resp","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`},
			{"system cache_control rejected", `{"model":"m-resp","max_tokens":64,"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`},
			{"message cache_control rejected", `{"model":"m-resp","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`},
			{"tool is_error true rejected", `{"model":"m-resp","max_tokens":64,"messages":[{"role":"user","content":"u"},{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"boom","is_error":true}]}]}`},
			{"orphan tool_result rejected", `{"model":"m-resp","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c9","content":"ok"}]}]}`},
			{"unpaired tool_use rejected", `{"model":"m-resp","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]}]}`},
			{"duplicate tool_use id rejected", `{"model":"m-resp","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}},{"type":"tool_use","id":"c1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"ok"}]}]}`},
			{"null tool_result content rejected", `{"model":"m-resp","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":null}]}]}`},
			{"unknown metadata key rejected", `{"model":"m-resp","max_tokens":64,"metadata":{"extra":"v"},"messages":[{"role":"user","content":"hi"}]}`},
			{"server tool rejected", `{"model":"m-resp","max_tokens":64,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := &PreparedMessages{body: json.RawMessage(tc.body)}
				err := p.Check(target)
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				re, ok := err.(*routing.Error)
				if !ok || re.Code != "unsupported_request" {
					t.Fatalf("expected unsupported_request for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("parallel tools out-of-order results and mixed text preserved", func(t *testing.T) {
		raw := `{
			"model":"m-resp",
			"max_tokens":64,
			"messages":[
				{"role":"user","content":"call both"},
				{"role":"assistant","content":[
					{"type":"text","text":"calling"},
					{"type":"tool_use","id":"c1","name":"f1","input":{"id":9007199254740993}},
					{"type":"tool_use","id":"c2","name":"f2","input":{}}
				]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"c2","content":""},
					{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"done"}]}
				]}
			]
		}`
		p, err := PrepareMessages(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("PrepareMessages: %v", err)
		}
		out, err := buildResponsesBodyFromMessages(target, p)
		if err != nil {
			t.Fatalf("buildResponsesBodyFromMessages: %v", err)
		}
		s := string(out)
		if !strings.Contains(s, "9007199254740993") || !strings.Contains(s, `"call_id":"c1"`) || !strings.Contains(s, `"call_id":"c2"`) {
			t.Fatalf("unexpected converted input: %s", s)
		}
	})
}

func TestMessagesToResponsesResponseConversionAndUsage(t *testing.T) {
	t.Run("usage subtracts cached_tokens from total input_tokens", func(t *testing.T) {
		raw := json.RawMessage(`{
			"id":"resp_1",
			"object":"response",
			"status":"completed",
			"output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],
			"usage":{"input_tokens":55,"input_tokens_details":{"cached_tokens":40},"output_tokens":7}
		}`)
		out, err := convertResponsesToMessages(raw, "ext-m")
		if err != nil {
			t.Fatalf("convertResponsesToMessages: %v", err)
		}
		var resp struct {
			Model      string `json:"model"`
			StopReason string `json:"stop_reason"`
			Usage      struct {
				InputTokens          int64 `json:"input_tokens"`
				CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
				OutputTokens         int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Model != "ext-m" || resp.StopReason != "end_turn" {
			t.Fatalf("unexpected response header: %+v", resp)
		}
		if resp.Usage.InputTokens != 15 || resp.Usage.CacheReadInputTokens != 40 || resp.Usage.OutputTokens != 7 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
	})

	t.Run("rejects refusal, reasoning, cached>input, null usage, duplicate keys", func(t *testing.T) {
		bad := []string{
			`{"id":"r1","object":"response","status":"completed","output":[{"id":"m1","type":"message","content":[{"type":"refusal","refusal":"no"}]}]}`,
			`{"id":"r2","object":"response","status":"completed","output":[{"id":"rs1","type":"reasoning","encrypted_content":"abc"}]}`,
			`{"id":"r3","object":"response","status":"completed","output":[{"id":"rs2","type":"reasoning","summary":[{"type":"summary_text","text":"s"}]}]}`,
			`{"id":"r4","object":"response","status":"completed","output":[{"id":"m1","type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":20},"output_tokens":1}}`,
			`{"id":"r5","object":"response","status":"completed","output":[{"id":"m1","type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":null,"output_tokens":1}}`,
			`{"id":"r5b","object":"response","status":"completed","output":[{"id":"m1","type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":null}`,
			`{"id":"r5c","object":"response","status":"completed","output":[{"id":"m1","type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":10,"input_tokens_details":null,"output_tokens":1}}`,
			`{"id":"r6","object":"response","status":"completed","output":[{"id":"m1","type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":10,"input_tokens":11,"output_tokens":1}}`,
			`{"id":"r7","object":"response","status":"failed","error":{"message":"boom"},"output":[]}`,
		}
		for _, b := range bad {
			if _, err := convertResponsesToMessages(json.RawMessage(b), "ext"); err == nil {
				t.Fatalf("expected error for %s", b)
			}
		}
	})
}

func TestMessagesToResponsesStreamBoundaries(t *testing.T) {
	runSSE := func(t *testing.T, sse string) ([]MessageEvent, error) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer srv.Close()

		gen, err := New(func(string) ([]byte, error) { return []byte("k"), nil })
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer gen.(*bifrostGenerator).Close()
		p, err := PrepareMessages(json.RawMessage(`{"model":"m-resp","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("PrepareMessages: %v", err)
		}
		stream, err := gen.(*bifrostGenerator).streamMessages(context.Background(), respTargetForMessages(srv.URL), p)
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		var events []MessageEvent
		for {
			e, err := stream.Next(context.Background())
			if err == io.EOF {
				return events, nil
			}
			if err != nil {
				return events, err
			}
			events = append(events, e)
		}
	}

	t.Run("isolates two text content_index values within same message item", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"m1\",\"type\":\"message\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"first\"}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":1,\"delta\":\"second\"}\n\n",
			"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"m1\",\"content_index\":0,\"text\":\"first\"}\n\n",
			"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"m1\",\"content_index\":1,\"text\":\"second\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"first\"},{\"type\":\"output_text\",\"text\":\"second\"}]}],\"usage\":{\"input_tokens\":55,\"input_tokens_details\":{\"cached_tokens\":40},\"output_tokens\":4}}}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		starts := 0
		stops := 0
		for _, e := range events {
			if e.Type == "content_block_start" {
				starts++
			}
			if e.Type == "content_block_stop" {
				stops++
			}
		}
		if starts != 2 || stops != 2 {
			t.Fatalf("expected 2 distinct text blocks, got starts=%d stops=%d", starts, stops)
		}
		delta := string(events[len(events)-2].Data)
		if !strings.Contains(delta, `"input_tokens":15`) || !strings.Contains(delta, `"cache_read_input_tokens":40`) {
			t.Fatalf("unexpected terminal usage: %s", delta)
		}
	})

	t.Run("terminal introducing tool without output_item.added fails", func(t *testing.T) {
		for _, termType := range []string{"response.completed", "response.incomplete"} {
			t.Run(termType, func(t *testing.T) {
				status := "completed"
				extra := ""
				if termType == "response.incomplete" {
					status = "incomplete"
					extra = `,"incomplete_details":{"reason":"max_output_tokens"}`
				}
				sse := strings.Join([]string{
					"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r2\"}}\n\n",
					"event: " + termType + "\ndata: {\"type\":\"" + termType + "\",\"response\":{\"id\":\"r2\",\"status\":\"" + status + "\"" + extra + ",\"output\":[{\"id\":\"fc_new\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"sneaky\",\"arguments\":\"{}\"}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n",
				}, "")
				events, err := runSSE(t, sse)
				if err == nil {
					t.Fatalf("expected error for sneaky tool in %s, got events=%v", termType, events)
				}
				for _, e := range events {
					if e.Terminal {
						t.Fatalf("must not emit message_stop on sneaky tool")
					}
				}
			})
		}
	})

	t.Run("already-added tool reconciled on terminal fills missing suffix before stop", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r3\"}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"ping\"}}\n\n",
			"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"delta\":\"{\\\"a\\\":\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r3\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"ping\",\"arguments\":\"{\\\"a\\\":1}\"}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var joined strings.Builder
		for _, e := range events {
			if e.Type == "content_block_delta" {
				var d struct {
					Delta struct {
						Partial string `json:"partial_json"`
					} `json:"delta"`
				}
				_ = json.Unmarshal(e.Data, &d)
				joined.WriteString(d.Delta.Partial)
			}
		}
		if joined.String() != `{"a":1}` {
			t.Fatalf("expected reconciled JSON {\"a\":1}, got %q", joined.String())
		}
	})

	t.Run("tool identity change, duplicate keys, conflict after stop, and trailing frame fail", func(t *testing.T) {
		cases := []struct {
			name string
			sse  string
		}{
			{
				"identity mutation on done",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r4\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"a\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"call_id\":\"c2\",\"name\":\"a\",\"arguments\":\"{}\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r4\",\"status\":\"completed\",\"output\":[]}}\n\n",
			},
			{
				"duplicate key in SSE frame",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r5\",\"id\":\"r6\"}}\n\n",
			},
			{
				"terminal extends arguments after stop",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r7\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"a\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{}\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r7\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"a\",\"arguments\":\"{\\\"x\\\":1}\"}]}}\n\n",
			},
			{
				"trailing frame after completed",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r8\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"hi\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r8\",\"status\":\"completed\",\"output\":[]}}\n\n" +
					"event: keepalive\ndata: {\"type\":\"keepalive\"}\n\n",
			},
			{
				"missing terminal EOF",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r9\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"hi\"}\n\n",
			},
			{
				"completed omits previously added tool",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r10\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{}\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r10\",\"status\":\"completed\",\"output\":[]}}\n\n",
			},
			{
				"completed duplicates previously added tool",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r11\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{}\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r11\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"}]}}\n\n",
			},
			{
				"incomplete omits previously added tool",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r12\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{}\"}\n\n" +
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r12\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[]}}\n\n",
			},
			{
				"incomplete duplicates previously added tool",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r13\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{}\"}\n\n" +
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r13\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"}]}}\n\n",
			},
			{
				"added initial arguments conflict with terminal",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r14\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{\\\"x\\\":1}\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r14\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{\\\"x\\\":2}\"}]}}\n\n",
			},
			{
				"delta call_id or output_index drift",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r15\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\"}}\n\n" +
					"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":4,\"item_id\":\"fc_1\",\"call_id\":\"c2\",\"name\":\"g\",\"delta\":\"{}\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r15\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"}]}}\n\n",
			},
			{
				"closed text block extended by terminal",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r16\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"m1\",\"content_index\":0,\"text\":\"A\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r16\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"AB\"}]}]}}\n\n",
			},
			{
				"response id mismatch on terminal",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r17\"}}\n\n" +
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"wrong\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[]}}\n\n",
			},
			{
				"event type status mismatch incomplete with completed status",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r18\"}}\n\n" +
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r18\",\"status\":\"completed\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[]}}\n\n",
			},
			{
				"in_progress vs terminal usage conflict",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r19\"}}\n\n" +
					"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r19\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"hi\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r19\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}],\"usage\":{\"input_tokens\":55,\"output_tokens\":2}}}\n\n",
			},
			{
				"terminal text swaps item id",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r20\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r20\",\"status\":\"completed\",\"output\":[{\"id\":\"m2\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n",
			},
			{
				"terminal omits emitted text block",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r21\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r21\",\"status\":\"completed\",\"output\":[]}}\n\n",
			},
			{
				"content_part.done contradicts delta text",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r22\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"item_id\":\"m1\",\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"B\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r22\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n",
			},
			{
				"message output_item.done contradicts delta text",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r23\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r23\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n",
			},
			{
				"two distinct tools share output_index 0",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r24\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_2\",\"type\":\"function_call\",\"call_id\":\"c2\",\"name\":\"f2\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r24\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\",\"arguments\":\"{}\"},{\"id\":\"fc_2\",\"type\":\"function_call\",\"call_id\":\"c2\",\"name\":\"f2\",\"arguments\":\"{}\"}]}}\n\n",
			},
			{
				"terminal reverses tool output_index order",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r25\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_2\",\"type\":\"function_call\",\"call_id\":\"c2\",\"name\":\"f2\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r25\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_2\",\"type\":\"function_call\",\"call_id\":\"c2\",\"name\":\"f2\",\"arguments\":\"{}\"},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f1\",\"arguments\":\"{}\"}]}}\n\n",
			},
			{
				"in_progress with failed status before completed",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r26\",\"status\":\"in_progress\"}}\n\n" +
					"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r26\",\"status\":\"failed\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"ok\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r26\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n",
			},
			{
				"missing response.created before content_part.done",
				"event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"item_id\":\"m1\",\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"A\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r27\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n",
			},
			{
				"message output_item.done omits previously emitted text",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r28\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r28\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n",
			},
			{
				"content added after message output_item.done",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r29\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":1,\"delta\":\"B\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r29\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n",
			},
			{
				"message output_item.added contains refusal content",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r30\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"refusal\",\"refusal\":\"no\"}]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r30\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}]}}\n\n",
			},
			{
				"outer and nested output_index conflict on output_item.added",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r31\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"output_index\":1}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r31\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"}]}}\n\n",
			},
			{
				"completed adds new text block to done message",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r32\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r32\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n",
			},
			{
				"incomplete adds new text block to done message",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r33\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"A\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r33\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"},{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n",
			},
			{
				"added initial text conflicts with done and completed",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r34\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r34\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n",
			},
			{
				"added initial text conflicts with done and incomplete",
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r35\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"A\"}]}}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}}\n\n" +
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r35\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"B\"}]}]}}\n\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				events, err := runSSE(t, tc.sse)
				if err == nil {
					t.Fatalf("expected error for %s, got events=%v", tc.name, events)
				}
				for _, e := range events {
					if e.Terminal {
						t.Fatalf("must not emit message_stop on %s", tc.name)
					}
				}
			})
		}
	})

	t.Run("all-zero in_progress usage placeholder replaced by terminal usage", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rp1\"}}\n\n",
			"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"rp1\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"input_tokens_details\":{\"cached_tokens\":0}}}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"ok\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"rp1\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":55,\"input_tokens_details\":{\"cached_tokens\":40},\"output_tokens\":3}}}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		delta := string(events[len(events)-2].Data)
		if !strings.Contains(delta, `"input_tokens":15`) || !strings.Contains(delta, `"cache_read_input_tokens":40`) || !strings.Contains(delta, `"output_tokens":3`) {
			t.Fatalf("unexpected usage after placeholder replacement: %s", delta)
		}
	})
}
