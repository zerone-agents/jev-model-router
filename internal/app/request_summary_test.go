package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/app"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestRequestSummaryThroughCLI(t *testing.T) {
	t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
	t.Setenv("SUMMARY_TEST_KEY", "provider-test")
	type function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type toolCall struct {
		ID       string   `json:"id"`
		Type     string   `json:"type"`
		Function function `json:"function"`
	}
	type message struct {
		Role       string     `json:"role"`
		Content    any        `json:"content,omitempty"`
		ToolCalls  []toolCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
	}
	type forwardedRequest struct {
		Model    string    `json:"model"`
		Messages []message `json:"messages"`
		Stream   bool      `json:"stream"`
	}
	forwarded := make(chan forwardedRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request forwardedRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		forwarded <- request
		if request.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"up\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"},\"finish_reason\":null}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"up\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"summary","object":"chat.completion","created":1,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	cfg, err := app.LoadConfig("", os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	// The summary assertions require a committed record even on slow race runners.
	cfg.RecordTimeout = 2 * time.Second
	cfg.Database = filepath.Join(t.TempDir(), "router.db")
	handler, cleanup, err := app.Handler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	server := httptest.NewServer(handler)
	defer server.Close()
	t.Setenv("JEV_ROUTER_URL", server.URL)
	runCLI := func(t *testing.T, input string, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := cli.Run(context.Background(), args, strings.NewReader(input), &stdout, &stderr); code != 0 {
			t.Fatalf("CLI %v exited %d: %s %s", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	provider, err := json.Marshal(map[string]string{"id": "p", "base_url": upstream.URL + "/v1", "secret_ref": "env:SUMMARY_TEST_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, string(provider), "call", "providers.put", "--json", "-", "--expected-version", "1", "--idempotency-key", "summary-provider")
	runCLI(t, `{"id":"m","provider_id":"p","upstream_name":"up","enabled":true,"location":"cloud","description":"summary fixture","capabilities":{"context_limit":32768,"tools":true,"images":false,"structured_output":false}}`, "call", "models.put", "--json", "-", "--expected-version", "2", "--idempotency-key", "summary-model")

	t.Run("runtime schema", func(t *testing.T) {
		type schemaNode struct {
			Properties map[string]schemaNode `json:"properties"`
			Items      *schemaNode           `json:"items"`
			MaxLength  int                   `json:"maxLength"`
		}
		var schema struct {
			Data struct {
				Output schemaNode `json:"output_schema"`
			}
		}
		if err := json.Unmarshal([]byte(runCLI(t, "", "schema", "records.list")), &schema); err != nil {
			t.Fatal(err)
		}
		items := schema.Data.Output.Properties["records"].Items
		if items == nil || items.Properties["request_summary"].MaxLength != 500 {
			t.Fatalf("records.list must discover the 500-character summary limit: %+v", items)
		}
	})

	visible := strings.Repeat("中🙂文", 200)
	reminder := "<system-reminder>" + strings.Repeat("hidden metadata ", 100) + "</system-reminder>"
	const query = "Find the current daily report."
	base := []message{{Role: "user", Content: "An obsolete task."}, {Role: "assistant", Content: "The old task is complete."}, {Role: "user", Content: query}}
	for _, protocol := range []struct{ name, path string }{
		{"Chat", "/v1/chat/completions"},
		{"Messages", "/v1/messages"},
	} {
		chatTools := append([]message(nil), base...)
		nativeTools := append([]message(nil), base...)
		for _, id := range []string{"first", "second"} {
			chatTools = append(chatTools,
				message{Role: "assistant", ToolCalls: []toolCall{{ID: id, Type: "function", Function: function{Name: "lookup", Arguments: `{"source":"private"}`}}}},
				message{Role: "tool", ToolCallID: id, Content: "private tool result " + id},
			)
			nativeTools = append(nativeTools,
				message{Role: "assistant", Content: []any{map[string]any{"type": "tool_use", "id": id, "name": "lookup", "input": map[string]any{"source": "private"}}}},
				message{Role: "user", Content: []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "private tool result " + id}}},
			)
		}
		tools := chatTools
		if protocol.name == "Messages" {
			tools = nativeTools
		}
		withReminder := func(messages []message) []message {
			return append(append([]message(nil), messages...), message{Role: "user", Content: reminder})
		}
		forwardedWithReminder := func(messages []message) []message {
			out := append([]message(nil), messages...)
			// Messages-to-Chat conversion joins adjacent user text messages.
			// The original reminder text must survive that equivalent encoding.
			if protocol.name == "Messages" && out[len(out)-1].Role == "user" {
				out[len(out)-1].Content = out[len(out)-1].Content.(string) + reminder
				return out
			}
			return withReminder(out)
		}
		longQuery := []message{{Role: "user", Content: reminder + "\n\t" + visible}}
		for _, tc := range []struct {
			name, want string
			messages   []message
			forwarded  []message
		}{
			{"visible text", string([]rune(visible)[:500]), longQuery, longQuery},
			{"SDK todo reminder", query, withReminder(base), forwardedWithReminder(base)},
			{"multiple reminders", query, withReminder(withReminder(base)), forwardedWithReminder(forwardedWithReminder(base))},
			{"long query behind reminder", string([]rune(visible)[:500]), withReminder(longQuery), forwardedWithReminder(longQuery)},
			{"only reminder without query", "", []message{{Role: "user", Content: reminder}}, []message{{Role: "user", Content: reminder}}},
			{"tool continuation", query, tools, chatTools},
			{"tools and reminder", query, withReminder(tools), forwardedWithReminder(chatTools)},
		} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", protocol.name, tc.name, stream), func(t *testing.T) {
					body, err := json.Marshal(map[string]any{"model": "m", "max_tokens": 1024, "stream": stream, "messages": tc.messages})
					if err != nil {
						t.Fatal(err)
					}
					req, err := http.NewRequest(http.MethodPost, server.URL+protocol.path, bytes.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Authorization", "Bearer inference-test")
					req.Header.Set("Content-Type", "application/json")
					if protocol.name == "Messages" {
						req.Header.Set("anthropic-version", "2023-06-01")
					}
					response, err := server.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer response.Body.Close()
					responseBody, err := io.ReadAll(response.Body)
					if err != nil {
						t.Fatal(err)
					}
					if response.StatusCode != http.StatusOK {
						t.Fatalf("generation failed: %d %s", response.StatusCode, responseBody)
					}
					if stream {
						terminal := "data: [DONE]"
						if protocol.name == "Messages" {
							terminal = "event: message_stop"
						}
						if !strings.Contains(string(responseBody), terminal) || strings.Contains(string(responseBody), `"type":"error"`) {
							t.Fatalf("stream did not complete successfully: %s", responseBody)
						}
					}
					requestID := response.Header.Get("X-Request-ID")
					if requestID == "" {
						t.Fatal("generation did not return a request ID")
					}
					select {
					case got := <-forwarded:
						// Tool-call index metadata added by protocol conversion is not
						// decoded here; roles, full text, arguments, IDs and ordering are.
						if got.Model != "up" || got.Stream != stream || !reflect.DeepEqual(got.Messages, tc.forwarded) {
							t.Fatalf("summary filtering changed upstream generation history:\n got: %#v\nwant: %#v", got.Messages, tc.forwarded)
						}
					default:
						t.Fatal("generation did not reach the upstream")
					}
					var result struct {
						Data struct {
							Records []routing.Record `json:"records"`
						}
					}
					if err := json.Unmarshal([]byte(runCLI(t, "{}", "call", "records.list", "--json", "-")), &result); err != nil {
						t.Fatal(err)
					}
					for _, record := range result.Data.Records {
						if record.RequestID != requestID {
							continue
						}
						if record.Outcome != "success" || record.RequestSummary != tc.want {
							t.Fatalf("unexpected persisted CLI record: outcome=%q summary=%q; want %q", record.Outcome, record.RequestSummary, tc.want)
						}
						return
					}
					var status struct {
						Data struct {
							Storage json.RawMessage `json:"record_storage"`
						} `json:"data"`
					}
					if err := json.Unmarshal([]byte(runCLI(t, "{}", "call", "status.get", "--json", "-")), &status); err != nil {
						t.Fatal(err)
					}
					t.Fatalf("CLI records.list did not return request %s, record_storage=%s", requestID, status.Data.Storage)
				})
			}
		}
	}
}
