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

func TestMessagesToResponsesAnthropicSDK(t *testing.T) {
	root := os.Getenv("JEV_TEST_ANTHROPIC_SDK")
	if root == "" {
		t.Skip("set JEV_TEST_ANTHROPIC_SDK to a Node project with @anthropic-ai/sdk installed")
	}

	respUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if !strings.Contains(body, `"store":false`) {
			t.Errorf("expected outbound store:false, got %s", body)
		}
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(body, "function_call_output") && strings.Contains(body, "call_sse_1") && strings.Contains(body, "sse-res") {
				_, _ = w.Write([]byte(
					"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_s2\"}}\n\n" +
						"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m_s2\",\"content_index\":0,\"delta\":\"sdk-sse-replayed-ok\"}\n\n" +
						"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"m_s2\",\"content_index\":0,\"text\":\"sdk-sse-replayed-ok\"}\n\n" +
						"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_s2\",\"status\":\"completed\",\"output\":[{\"id\":\"m_s2\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"sdk-sse-replayed-ok\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":4}}}\n\n",
				))
				return
			}
			_, _ = w.Write([]byte(
				"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_s1\"}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"m_s1\",\"type\":\"message\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m_s1\",\"content_index\":0,\"delta\":\"sdk-sse-text\"}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"m_s1\",\"content_index\":0,\"text\":\"sdk-sse-text\"}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_s1\",\"type\":\"function_call\",\"call_id\":\"call_sse_1\",\"name\":\"weather\"}}\n\n" +
					"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_s1\",\"delta\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_s1\",\"arguments\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_s1\",\"status\":\"completed\",\"output\":[{\"id\":\"m_s1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"sdk-sse-text\"}]},{\"id\":\"fc_s1\",\"type\":\"function_call\",\"call_id\":\"call_sse_1\",\"name\":\"weather\",\"arguments\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}],\"usage\":{\"input_tokens\":55,\"input_tokens_details\":{\"cached_tokens\":40},\"output_tokens\":6}}}\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, "function_call_output") && strings.Contains(body, "call_json_1") && strings.Contains(body, "json-res") {
			_, _ = w.Write([]byte(`{"id":"resp_j2","object":"response","status":"completed","model":"gpt-4.1","output":[{"id":"m_j2","type":"message","role":"assistant","content":[{"type":"output_text","text":"sdk-json-replayed-ok"}]}],"usage":{"input_tokens":15,"output_tokens":4}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"resp_j1","object":"response","status":"completed","model":"gpt-4.1","output":[{"id":"m_j1","type":"message","role":"assistant","content":[{"type":"output_text","text":"sdk-json-text"}]},{"id":"fc_j1","type":"function_call","call_id":"call_json_1","name":"weather","arguments":"{\"city\":\"Tokyo\"}"}],"usage":{"input_tokens":55,"input_tokens_details":{"cached_tokens":40},"output_tokens":8}}`))
	}))
	defer respUpstream.Close()

	gen, err := provider.New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	if c, ok := gen.(io.Closer); ok {
		defer c.Close()
	}

	snap := routing.Snapshot{
		Version:   1,
		Providers: []routing.Provider{{ID: "p-resp", BaseURL: respUpstream.URL + "/v1", Protocol: routing.ProtocolOpenAIResponses, SecretRef: "k"}},
		Models:    []routing.Model{{ID: "resp-m", ProviderID: "p-resp", UpstreamName: "gpt-4.1", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true}}},
		Decision:  routing.DecisionConfig{BaseURL: "http://dec", Model: "jev", SecretRef: "env:DEC"},
	}
	h := NewHandler(nil, responsesTestStore{snapshot: snap}, &routing.Planner{Check: provider.Check, PrepareCheck: provider.PrepareCheck}, &routing.Executor{Generator: gen}, func(string) (management.Principal, error) {
		return management.Principal{ID: "inf", Role: "inference"}, nil
	}, Limits{})
	srv := httptest.NewServer(h)
	defer srv.Close()

	cmd := exec.Command("node", "testdata/anthropic-responses-sdk.mjs")
	cmd.Env = append(os.Environ(),
		"JEV_TEST_ANTHROPIC_SDK_ROOT="+root,
		"JEV_BASE_URL="+srv.URL,
		"JEV_API_KEY=test-inference",
		"JEV_RESP_MODEL=resp-m",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("official Anthropic SDK script failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ANTHROPIC_SDK_OK") {
		t.Fatalf("unexpected SDK output: %s", string(out))
	}
}
