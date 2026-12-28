package httptransport

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestUnmodifiedOpenAISDK(t *testing.T) {
	root := os.Getenv("JEV_TEST_OPENAI_SDK")
	if root == "" {
		t.Skip("set JEV_TEST_OPENAI_SDK to a Node project with openai installed")
	}

	chatUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(body, "late reasoning stream") {
				_, _ = w.Write([]byte(
					"data: {\"id\":\"chat_late\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"think\"}}]}\n\n" +
						"data: {\"id\":\"chat_late\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"text\"}}]}\n\n" +
						"data: {\"id\":\"chat_late\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"LATE\"}}]}\n\n" +
						"data: {\"id\":\"chat_late\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			if strings.Contains(body, "reasoning stream") {
				_, _ = w.Write([]byte(
					"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"think-1 \"}}]}\n\n" +
						"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"think-2\"}}]}\n\n" +
						"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"rs-sse-ok\"}}]}\n\n" +
						"data: {\"id\":\"chat_rs\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			_, _ = w.Write([]byte(
				"data: {\"id\":\"chat_s\",\"created\":1,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"fwd-sse-ok\"}}]}\n\n" +
					"data: {\"id\":\"chat_s\",\"created\":1,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, `"role":"tool"`) && strings.Contains(body, `"call_1"`) && strings.Contains(body, `"ok"`) && strings.Contains(body, `"hello"`) {
			_, _ = w.Write([]byte(`{"id":"chat_2","created":2,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"replayed-ok"}}]}`))
			return
		}
		if strings.Contains(body, `"role":"tool"`) && strings.Contains(body, `"call_rs_1"`) && strings.Contains(body, `"rs-ok"`) && strings.Contains(body, `"reasoning_content":"plan-json"`) {
			_, _ = w.Write([]byte(`{"id":"chat_rs_2","created":2,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"rs-replayed-ok"}}]}`))
			return
		}
		if strings.Contains(body, "reasoning json") {
			_, _ = w.Write([]byte(`{"id":"chat_rs_1","created":1,"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"calling-rs","reasoning_content":"plan-json","tool_calls":[{"id":"call_rs_1","type":"function","function":{"name":"tool_1","arguments":"{}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chat_1","created":1,"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"hello","tool_calls":[{"id":"call_1","type":"function","function":{"name":"tool_1","arguments":"{}"}}]}}]}`))
	}))
	defer chatUpstream.Close()

	respUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(body, "native stream") {
				_, _ = w.Write([]byte(
					"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_ns\",\"created_at\":1,\"model\":\"resp-up\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
						"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"msg_ns\",\"output_index\":0,\"content_index\":0,\"delta\":\"native-sse-ok\"}\n\n" +
						"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_ns\",\"created_at\":1,\"model\":\"resp-up\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_ns\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"native-sse-ok\"}]}]}}\n\n",
				))
				return
			}
			_, _ = w.Write([]byte(
				"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"created_at\":1,\"model\":\"resp-up\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"tool_1\",\"arguments\":\"\"}}\n\n" +
					"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":2,\"item_id\":\"fc_1\",\"output_index\":0,\"delta\":\"{\"}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"sequence_number\":3,\"item_id\":\"fc_1\",\"output_index\":0,\"arguments\":\"{}\"}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":4,\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"tool_1\",\"arguments\":\"{}\",\"status\":\"completed\"}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":5,\"response\":{\"id\":\"resp_1\",\"created_at\":1,\"model\":\"resp-up\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"tool_1\",\"arguments\":\"{}\",\"status\":\"completed\"}]}}\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, "native hello") {
			_, _ = w.Write([]byte(`{"id":"resp_nat","object":"response","created_at":1,"model":"resp-up","status":"completed","output":[{"id":"msg_n","type":"message","role":"assistant","content":[{"type":"output_text","text":"native-ok"}]}]}`))
			return
		}
		if strings.Contains(body, "function_call_output") && strings.Contains(body, "call_nat_1") && strings.Contains(body, "nat-result") {
			_, _ = w.Write([]byte(`{"id":"resp_nt2","object":"response","created_at":2,"model":"resp-up","status":"completed","output":[{"id":"msg_nt2","type":"message","role":"assistant","content":[{"type":"output_text","text":"native-replayed-ok"}]}]}`))
			return
		}
		if strings.Contains(body, "native tool call") {
			_, _ = w.Write([]byte(`{"id":"resp_nt1","object":"response","created_at":1,"model":"resp-up","status":"completed","output":[{"id":"fc_nat_1","type":"function_call","call_id":"call_nat_1","name":"nat_tool","arguments":"{}","status":"completed"}]}`))
			return
		}
		if strings.Contains(body, "function_call_output") && strings.Contains(body, "call_rev_1") && strings.Contains(body, "rev-ok") {
			_, _ = w.Write([]byte(`{"id":"resp_r2","object":"response","created_at":2,"model":"resp-up","status":"completed","output":[{"id":"msg_r2","type":"message","role":"assistant","content":[{"type":"output_text","text":"rev-replayed-ok"}]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"resp_r1","object":"response","created_at":1,"model":"resp-up","status":"completed","output":[{"id":"fc_rev_1","type":"function_call","call_id":"call_rev_1","name":"tool_1","arguments":"{}","status":"completed"}]}`))
	}))
	defer respUpstream.Close()

	gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("provider.New failed: %v", err)
	}
	if c, ok := gen.(io.Closer); ok {
		defer c.Close()
	}

	anthUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(body, `"tool_result"`) && strings.Contains(body, `"tu_anth_sse_1"`) && strings.Contains(body, `"anth-sse-res"`) {
				_, _ = w.Write([]byte(
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_as2\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
						"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
						"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"anth-sse-replayed-ok\"}}\n\n" +
						"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
						"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
						"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
				))
				return
			}
			_, _ = w.Write([]byte(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_as1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":40,\"cache_creation_input_tokens\":5,\"output_tokens\":1}}}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"calling-sse \"}}\n\n" +
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_anth_sse_1\",\"name\":\"anth_tool\",\"input\":{}}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}}\n\n" +
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":6}}\n\n" +
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, `"tool_result"`) && strings.Contains(body, `"tu_anth_1"`) && strings.Contains(body, `"anth-res"`) {
			_, _ = w.Write([]byte(`{"id":"msg_a2","type":"message","role":"assistant","content":[{"type":"text","text":"anth-replayed-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":15,"output_tokens":4}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg_a1","type":"message","role":"assistant","content":[{"type":"text","text":"calling-json"},{"type":"tool_use","id":"tu_anth_1","name":"anth_tool","input":{"city":"Tokyo"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_read_input_tokens":40,"cache_creation_input_tokens":5,"output_tokens":8}}`))
	}))
	defer anthUpstream.Close()

	snap := routing.Snapshot{
		Version:  1,
		Decision: routing.DecisionConfig{BaseURL: "http://dec", Model: "jev", SecretRef: "env:DEC"},
		Providers: []routing.Provider{
			{ID: "p-chat", BaseURL: chatUpstream.URL + "/v1", SecretRef: "env:K", Protocol: routing.ProtocolOpenAI},
			{ID: "p-resp", BaseURL: respUpstream.URL + "/v1", SecretRef: "env:K", Protocol: routing.ProtocolOpenAIResponses},
			{ID: "p-anth", BaseURL: anthUpstream.URL + "/v1", SecretRef: "env:K", Protocol: routing.ProtocolAnthropic},
		},
		Models: []routing.Model{
			{ID: "chat-m", ProviderID: "p-chat", UpstreamName: "chat-up", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
			{ID: "resp-m", ProviderID: "p-resp", UpstreamName: "resp-up", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
			{ID: "anth-m", ProviderID: "p-anth", UpstreamName: "anth-up", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}},
		},
	}
	h := NewHandler(nil, responsesTestStore{snapshot: snap}, &routing.Planner{Check: provider.Check, PrepareCheck: provider.PrepareCheck}, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
		return management.Principal{ID: "inf", Role: "inference"}, nil
	}, Limits{})
	srv := httptest.NewServer(h)
	defer srv.Close()

	cmd := exec.Command("node", "testdata/openai-responses-sdk.mjs")
	cmd.Env = append(os.Environ(),
		"JEV_TEST_OPENAI_SDK_ROOT="+root,
		"JEV_BASE_URL="+srv.URL+"/v1",
		"JEV_API_KEY=test-inference",
		"JEV_CHAT_MODEL=chat-m",
		"JEV_RESP_MODEL=resp-m",
		"JEV_ANTH_MODEL=anth-m",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("official OpenAI SDK script failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "OPENAI_SDK_OK") {
		t.Fatalf("unexpected SDK output: %s", string(out))
	}
}
