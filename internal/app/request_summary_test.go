package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/app"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestRequestSummaryThroughCLI(t *testing.T) {
	t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
	t.Setenv("SUMMARY_TEST_KEY", "provider-test")
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	type forwardedRequest struct {
		Model    string    `json:"model"`
		Messages []message `json:"messages"`
	}
	forwarded := make(chan forwardedRequest, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request forwardedRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		forwarded <- request
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"summary","object":"chat.completion","created":1,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	cfg, err := app.LoadConfig("", os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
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
	runCLI(t, `{"id":"m","provider_id":"p","upstream_name":"up","enabled":true,"location":"cloud","description":"summary fixture","capabilities":{"context_limit":32768,"tools":false,"images":false,"structured_output":false}}`, "call", "models.put", "--json", "-", "--expected-version", "2", "--idempotency-key", "summary-model")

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
	for _, protocol := range []struct{ name, path string }{
		{"Chat", "/v1/chat/completions"},
		{"Messages", "/v1/messages"},
	} {
		for _, tc := range []struct{ name, latest, want string }{
			{"visible text", reminder + "\n\t" + visible, string([]rune(visible)[:500])},
			{"only reminder", reminder, ""},
		} {
			t.Run(protocol.name+"/"+tc.name, func(t *testing.T) {
				messages := []message{{Role: "user", Content: "Earlier task must not appear in the summary."}, {Role: "assistant", Content: "Earlier answer."}, {Role: "user", Content: tc.latest}}
				body, err := json.Marshal(map[string]any{"model": "m", "max_tokens": 1024, "messages": messages})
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
				requestID := response.Header.Get("X-Request-ID")
				if requestID == "" {
					t.Fatal("generation did not return a request ID")
				}
				select {
				case got := <-forwarded:
					if got.Model != "up" || !reflect.DeepEqual(got.Messages, messages) {
						t.Fatalf("summary filtering changed upstream generation history: %+v", got)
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
				t.Fatalf("CLI records.list did not return request %s", requestID)
			})
		}
	}
}
