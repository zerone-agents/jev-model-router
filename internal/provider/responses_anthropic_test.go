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

func anthTargetForResponses(baseURL string) routing.Target {
	return routing.Target{
		Provider: routing.Provider{
			ID:        "p-anth",
			BaseURL:   baseURL,
			Protocol:  routing.ProtocolAnthropic,
			SecretRef: "test-key",
		},
		Model: routing.Model{
			ID:           "m-anth",
			ProviderID:   "p-anth",
			UpstreamName: "claude-sonnet-4-5",
			Enabled:      true,
			Capabilities: routing.Capabilities{
				ContextLimit: 200000,
				Images:       true,
				Tools:        true,
			},
		},
	}
}

func TestResponsesToAnthropicRequestValidationAndDefaults(t *testing.T) {
	target := anthTargetForResponses("http://127.0.0.1")

	t.Run("omitted max_output_tokens defaults to 4096 and ExplicitReserve is false", func(t *testing.T) {
		p, err := PrepareResponses(json.RawMessage(`{"model":"m-anth","input":"hello"}`))
		if err != nil {
			t.Fatalf("PrepareResponses: %v", err)
		}
		est, ok, err := p.Estimate(target)
		if err != nil || !ok {
			t.Fatalf("Estimate failed: ok=%v err=%v", ok, err)
		}
		if est.OutputReserve != 4096 || est.ExplicitReserve {
			t.Fatalf("expected OutputReserve=4096 ExplicitReserve=false, got %+v", est)
		}
		body, err := buildAnthropicBodyFromResponses(target, p)
		if err != nil {
			t.Fatalf("buildAnthropicBodyFromResponses: %v", err)
		}
		var out map[string]any
		if json.Unmarshal(body, &out) != nil {
			t.Fatalf("invalid json: %s", body)
		}
		if out["max_tokens"] != float64(4096) {
			t.Fatalf("expected max_tokens=4096, got %v", out["max_tokens"])
		}
		if out["model"] != "claude-sonnet-4-5" {
			t.Fatalf("expected upstream model name, got %v", out["model"])
		}
	})

	t.Run("explicit max_output_tokens 4096 sets ExplicitReserve true", func(t *testing.T) {
		p, err := PrepareResponses(json.RawMessage(`{"model":"m-anth","input":"hello","max_output_tokens":4096}`))
		if err != nil {
			t.Fatalf("PrepareResponses: %v", err)
		}
		est, _, _ := p.Estimate(target)
		if est.OutputReserve != 4096 || !est.ExplicitReserve {
			t.Fatalf("expected OutputReserve=4096 ExplicitReserve=true, got %+v", est)
		}
	})

	t.Run("tools strict rules and numeric precision", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{"omitted strict rejected", `{"model":"m-anth","input":"hi","tools":[{"type":"function","name":"f","parameters":{"type":"object"}}]}`, "unsupported_request"},
			{"strict true rejected", `{"model":"m-anth","input":"hi","tools":[{"type":"function","name":"f","strict":true,"parameters":{"type":"object"}}]}`, "unsupported_request"},
			{"non-function tool rejected", `{"model":"m-anth","input":"hi","tools":[{"type":"web_search"}]}`, "unsupported_request"},
			{"reasoning rejected", `{"model":"m-anth","input":"hi","reasoning":{"effort":"medium"}}`, "unsupported_request"},
			{"json_schema rejected", `{"model":"m-anth","input":"hi","text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object"}}}}`, "unsupported_request"},
			{"json_object rejected", `{"model":"m-anth","input":"hi","text":{"format":{"type":"json_object"}}}`, "unsupported_request"},
			{"developer plus instructions conflict", `{"model":"m-anth","instructions":"sys","input":[{"role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`, "unsupported_request"},
			{"developer plus system conflict", `{"model":"m-anth","input":[{"role":"system","content":"sys"},{"role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`, "unsupported_request"},
			{"temperature out of range", `{"model":"m-anth","input":"hi","temperature":1.5}`, "unsupported_request"},
			{"top_p out of range", `{"model":"m-anth","input":"hi","top_p":1.1}`, "unsupported_request"},
			{"parallel false conflicts with none", `{"model":"m-anth","input":"hi","tool_choice":"none","parallel_tool_calls":false}`, "unsupported_request"},
			{"metadata keys rejected", `{"model":"m-anth","input":"hi","metadata":{"a":"b"}}`, "unsupported_request"},
			{"image detail low rejected", `{"model":"m-anth","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png","detail":"low"}]}]}`, "unsupported_request"},
			{"image detail high rejected", `{"model":"m-anth","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png","detail":"high"}]}]}`, "unsupported_request"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p, err := PrepareResponses(json.RawMessage(tc.body))
				if err != nil {
					t.Fatalf("PrepareResponses unexpected err: %v", err)
				}
				err = p.Check(target)
				if err == nil {
					t.Fatalf("expected error %s, got nil", tc.want)
				}
				if !strings.Contains(err.Error(), tc.want) && err.(*routing.Error).Code != tc.want {
					t.Fatalf("expected code %s, got %v", tc.want, err)
				}
			})
		}

		// Valid explicit strict: false preserves large integer in input_schema.
		raw := `{"model":"m-anth","input":"hi","tools":[{"type":"function","name":"calc","strict":false,"description":"d","parameters":{"type":"object","properties":{"n":{"const":9007199254740993}}}}],"tool_choice":"required","parallel_tool_calls":false,"user":"u1","text":{"format":{"type":"text"}}}`
		p, err := PrepareResponses(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("PrepareResponses: %v", err)
		}
		out, err := buildAnthropicBodyFromResponses(target, p)
		if err != nil {
			t.Fatalf("buildAnthropicBodyFromResponses: %v", err)
		}
		s := string(out)
		if !strings.Contains(s, "9007199254740993") {
			t.Fatalf("expected large integer precision preserved, got %s", s)
		}
		if !strings.Contains(s, `"disable_parallel_tool_use":true`) || !strings.Contains(s, `"type":"any"`) {
			t.Fatalf("expected tool_choice any + disable_parallel_tool_use:true, got %s", s)
		}
		if !strings.Contains(s, `"user_id":"u1"`) {
			t.Fatalf("expected metadata.user_id=u1, got %s", s)
		}
	})

	t.Run("tool history pairing, out-of-order results, duplicates, and large integers", func(t *testing.T) {
		valid := `{"model":"m-anth","input":[
			{"role":"user","content":"call both"},
			{"role":"assistant","content":[{"type":"output_text","text":"calling"}]},
			{"type":"function_call","call_id":"c1","name":"f1","arguments":"{\"id\":9007199254740993}"},
			{"type":"function_call","call_id":"c2","name":"f2","arguments":"{}"},
			{"type":"function_call_output","call_id":"c2","output":""},
			{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"ok"}]}
		]}`
		p, err := PrepareResponses(json.RawMessage(valid))
		if err != nil {
			t.Fatalf("PrepareResponses: %v", err)
		}
		out, err := buildAnthropicBodyFromResponses(target, p)
		if err != nil {
			t.Fatalf("buildAnthropicBodyFromResponses: %v", err)
		}
		if !strings.Contains(string(out), "9007199254740993") {
			t.Fatalf("lost precision in tool_use.input: %s", out)
		}

		badCases := []struct {
			name string
			body string
		}{
			{"duplicate key in arguments", `{"model":"m-anth","input":[{"type":"function_call","call_id":"c1","name":"f1","arguments":"{\"a\":1,\"a\":2}"},{"type":"function_call_output","call_id":"c1","output":"ok"}]}`},
			{"duplicate call_id", `{"model":"m-anth","input":[{"type":"function_call","call_id":"c1","name":"f1","arguments":"{}"},{"type":"function_call","call_id":"c1","name":"f1","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"ok"}]}`},
			{"orphan output", `{"model":"m-anth","input":[{"type":"function_call_output","call_id":"c9","output":"ok"}]}`},
			{"unpaired call", `{"model":"m-anth","input":[{"type":"function_call","call_id":"c1","name":"f1","arguments":"{}"}]}`},
			{"null output", `{"model":"m-anth","input":[{"type":"function_call","call_id":"c1","name":"f1","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":null}]}`},
			{"missing output", `{"model":"m-anth","input":[{"type":"function_call","call_id":"c1","name":"f1","arguments":"{}"},{"type":"function_call_output","call_id":"c1"}]}`},
			{"duplicate output id", `{"model":"m-anth","input":[{"type":"function_call","call_id":"c1","name":"f1","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"a"},{"type":"function_call_output","call_id":"c1","output":"b"}]}`},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				p, err := PrepareResponses(json.RawMessage(tc.body))
				if err != nil {
					t.Fatalf("PrepareResponses: %v", err)
				}
				if err := p.Check(target); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})
}

func TestResponsesToAnthropicResponseConversionAndUsage(t *testing.T) {
	t.Run("usage sums input + cache_read + cache_creation", func(t *testing.T) {
		raw := json.RawMessage(`{
			"id":"msg_1",
			"type":"message",
			"role":"assistant",
			"content":[{"type":"text","text":"hello"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":10,"cache_read_input_tokens":40,"cache_creation_input_tokens":5,"output_tokens":7}
		}`)
		out, err := convertAnthropicToResponses(raw, "ext-model")
		if err != nil {
			t.Fatalf("convertAnthropicToResponses: %v", err)
		}
		var resp struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
				TotalTokens  int64 `json:"total_tokens"`
				Details      struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Model != "ext-model" {
			t.Fatalf("expected model ext-model, got %s", resp.Model)
		}
		if resp.Usage.InputTokens != 55 || resp.Usage.Details.CachedTokens != 40 || resp.Usage.OutputTokens != 7 || resp.Usage.TotalTokens != 62 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
	})

	t.Run("refusal with text maps to incomplete content_filter", func(t *testing.T) {
		raw := json.RawMessage(`{
			"id":"msg_ref",
			"type":"message",
			"role":"assistant",
			"content":[{"type":"text","text":"cannot comply"}],
			"stop_reason":"refusal",
			"usage":{"input_tokens":5,"output_tokens":2}
		}`)
		out, err := convertAnthropicToResponses(raw, "ext")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		s := string(out)
		if !strings.Contains(s, `"status":"incomplete"`) || !strings.Contains(s, `"reason":"content_filter"`) || !strings.Contains(s, "cannot comply") {
			t.Fatalf("unexpected refusal response: %s", s)
		}
	})

	t.Run("rejects unconvertible blocks and bad stop reasons", func(t *testing.T) {
		bad := []string{
			`{"id":"m","type":"message","role":"assistant","content":[],"stop_reason":"refusal"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":""}],"stop_reason":"refusal"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"   "}],"stop_reason":"refusal"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"hmm"}],"stop_reason":"end_turn"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"redacted_thinking","data":"abc"}],"stop_reason":"end_turn"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"web","input":{}}],"stop_reason":"tool_use"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"pause_turn"}`,
			`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":-1,"output_tokens":1}}`,
		}
		for _, b := range bad {
			if _, err := convertAnthropicToResponses(json.RawMessage(b), "ext"); err == nil {
				t.Fatalf("expected error for %s", b)
			}
		}
	})
}

func TestResponsesToAnthropicStreamBoundaries(t *testing.T) {
	runSSE := func(t *testing.T, sse string) ([]ResponsesEvent, error) {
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
		p, err := PrepareResponses(json.RawMessage(`{"model":"m-anth","input":"hi","stream":true}`))
		if err != nil {
			t.Fatalf("PrepareResponses: %v", err)
		}
		stream, err := gen.(*bifrostGenerator).streamResponses(context.Background(), anthTargetForResponses(srv.URL), p)
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		var events []ResponsesEvent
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

	t.Run("text done order and merged usage without double counting", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":40,\"cache_creation_input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var types []string
		for _, e := range events {
			types = append(types, e.Type)
		}
		want := "response.created,response.in_progress,response.output_item.added,response.content_part.added,response.output_text.delta,response.output_text.done,response.content_part.done,response.output_item.done,response.completed"
		if strings.Join(types, ",") != want {
			t.Fatalf("unexpected event order:\ngot:  %s\nwant: %s", strings.Join(types, ","), want)
		}
		term := string(events[len(events)-1].Data)
		if !strings.Contains(term, `"input_tokens":55`) || !strings.Contains(term, `"cached_tokens":40`) || !strings.Contains(term, `"output_tokens":7`) {
			t.Fatalf("unexpected merged usage in terminal: %s", term)
		}
	})

	t.Run("confirmed empty object tool input finalizes to {}", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"ping\",\"input\":{}}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		term := string(events[len(events)-1].Data)
		if !strings.Contains(term, `"arguments":"{}"`) {
			t.Fatalf("expected {} arguments, got %s", term)
		}
	})

	t.Run("truncated JSON tool input fails instead of becoming {}", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m3\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"ping\",\"input\":{}}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for truncated JSON, got events=%v", events)
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event on truncated JSON: %s", e.Data)
			}
		}
	})

	t.Run("trailing frame after message_stop fails without terminal", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m4\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			"event: ping\ndata: {\"type\":\"ping\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for trailing frame after message_stop")
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event after trailing frame")
			}
		}
	})

	t.Run("EOF before message_stop fails without terminal", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m5\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for missing message_stop")
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event on missing message_stop")
			}
		}
	})

	t.Run("duplicate key in content_block_start fails", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m6\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"ping\",\"name\":\"other\",\"input\":{}}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for duplicate key in content_block_start, got events=%v", events)
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event on duplicate key frame")
			}
		}
	})

	t.Run("conflicting stop_reason updates fail", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m7\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"cut\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for conflicting stop_reason, got events=%v", events)
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event on conflicting stop_reason")
			}
		}
	})

	t.Run("new content_block_start after stop_reason set fails", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m8\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"late\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for content_block_start after stop_reason, got events=%v", events)
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event after late content")
			}
		}
	})

	t.Run("cumulative usage regression fails", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m9\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":40,\"cache_creation_input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":1,\"output_tokens\":0}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for usage regression, got events=%v", events)
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event on usage regression")
			}
		}
	})

	t.Run("refusal with empty text block fails in SSE", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m10\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"},\"usage\":{\"output_tokens\":1}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err == nil {
			t.Fatalf("expected error for refusal with empty text block, got events=%v", events)
		}
		for _, e := range events {
			if e.Terminal {
				t.Fatalf("must not emit terminal event on empty refusal")
			}
		}
	})

	t.Run("conflicting input or cache partition rewrite and null partitions fail", func(t *testing.T) {
		cases := []struct {
			name  string
			delta string
		}{
			{"input rewrite", `{"input_tokens":20}`},
			{"cache_read rewrite", `{"cache_read_input_tokens":41}`},
			{"cache_creation rewrite", `{"cache_creation_input_tokens":6}`},
			{"explicit null input", `{"input_tokens":null}`},
			{"explicit null cache_read", `{"cache_read_input_tokens":null}`},
			{"explicit null cache_creation", `{"cache_creation_input_tokens":null}`},
			{"explicit null output", `{"output_tokens":null}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sse := strings.Join([]string{
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"mc\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":40,\"cache_creation_input_tokens\":5,\"output_tokens\":1}}}\n\n",
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n",
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":" + tc.delta + "}\n\n",
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
				}, "")
				events, err := runSSE(t, sse)
				if err == nil {
					t.Fatalf("expected error for %s, got events=%v", tc.name, events)
				}
				for _, e := range events {
					if e.Terminal {
						t.Fatalf("must not emit terminal event on %s", tc.name)
					}
				}
			})
		}
	})

	t.Run("all-zero start placeholder replaced by delta and output growth allowed", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"mp\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":0,\"cache_read_input_tokens\":0,\"cache_creation_input_tokens\":0,\"output_tokens\":0}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":40,\"cache_creation_input_tokens\":5,\"output_tokens\":7}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}, "")
		events, err := runSSE(t, sse)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		term := string(events[len(events)-1].Data)
		if !strings.Contains(term, `"input_tokens":55`) || !strings.Contains(term, `"cached_tokens":40`) || !strings.Contains(term, `"output_tokens":7`) {
			t.Fatalf("unexpected usage after placeholder replacement: %s", term)
		}
	})
}
