package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/app"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestModelProbeDiagnosticsThroughCLI(t *testing.T) {
	for _, protocol := range []string{"openai", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
			t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
			t.Setenv("PROBE_TEST_KEY", "probe-provider-secret")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":{"type":"permission_denied_error","message":"Subscription access denied","api_key":"probe-provider-secret","request":{"messages":["private-echo"]}}}`))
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
			run := func(input string, args ...string) management.Result {
				t.Helper()
				var stdout, stderr bytes.Buffer
				if code := cli.Run(context.Background(), args, strings.NewReader(input), &stdout, &stderr); code != 0 {
					t.Fatalf("CLI %v exited %d: %s %s", args, code, &stdout, &stderr)
				}
				if strings.Contains(stdout.String(), "probe-provider-secret") || strings.Contains(stdout.String(), "private-echo") || stderr.Len() != 0 {
					t.Fatal("CLI exposed sensitive response data")
				}
				var result management.Result
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || !result.OK {
					t.Fatalf("invalid CLI operation: %s %v", &stdout, err)
				}
				return result
			}
			provider, _ := json.Marshal(map[string]any{"id": "p", "protocol": protocol, "base_url": upstream.URL + "/v1", "secret_ref": "env:PROBE_TEST_KEY"})
			run(string(provider), "call", "providers.put", "--json", "-", "--expected-version", "1", "--idempotency-key", "p")
			run(`{"id":"m","provider_id":"p","upstream_name":"up","enabled":true,"location":"cloud","description":"test","capabilities":{"context_limit":8192,"tools":false,"images":false,"structured_output":false}}`, "call", "models.put", "--json", "-", "--expected-version", "2", "--idempotency-key", "m")
			schemaResult := run("", "schema", "models.test")
			var capability contracts.Capability
			if err := json.Unmarshal(schemaResult.Data, &capability); err != nil || !bytes.Contains(capability.OutputSchema, []byte(`"diagnostic"`)) {
				t.Fatalf("CLI discovery lacks diagnostic schema: %s %v", capability.OutputSchema, err)
			}
			probe := run(`{"id":"m"}`, "call", "models.test", "--json", "-")
			var data struct {
				OK            bool
				Diagnostic    *routing.Diagnostic
				ConfigVersion int64 `json:"config_version"`
				Persisted     bool
				Health        struct{ State string }
			}
			if err := json.Unmarshal(probe.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data.OK || data.Diagnostic == nil || data.Diagnostic.UpstreamStatus != 403 || data.Diagnostic.UpstreamCode != "permission_denied_error" || data.Diagnostic.UpstreamError == nil || !data.Persisted || data.Health.State != "isolated" || data.ConfigVersion != 3 {
				t.Fatalf("CLI lost failure or isolation: %s", probe.Data)
			}
			if !bytes.Contains(probe.Data, []byte("Subscription access denied")) || probe.Meta.OperationID == "" {
				t.Fatalf("missing reason or operation ID: %+v", probe)
			}
			model := run(`{"id":"m"}`, "call", "models.get", "--json", "-")
			if !bytes.Contains(model.Data, []byte(`"enabled":true`)) || !bytes.Contains(model.Data, []byte(`"version":3`)) || bytes.Contains(model.Data, []byte("Subscription access denied")) {
				t.Fatalf("probe changed config or persisted details: %s", model.Data)
			}
		})
	}
}
