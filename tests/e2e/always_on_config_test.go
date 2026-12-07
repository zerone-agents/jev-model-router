package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestAlwaysOnProviderCLIWorkflow(t *testing.T) {
	i := newInstance(t)
	i.server.Close()
	i.close()
	t.Setenv("THINKING_TEST_MASTER", strings.Repeat("ab", 32))
	i.cfg.EncryptionKeyRef = "env:THINKING_TEST_MASTER"
	i.start()
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"schema", "--url", i.server.URL}, nil, &out, &stderr); code != 0 {
		t.Fatalf("schema discovery failed: %d %s", code, stderr.String())
	}
	var schema struct{ Data []contracts.Capability }
	if err := json.Unmarshal(out.Bytes(), &schema); err != nil {
		t.Fatal(err)
	}
	discovered := false
	for _, capability := range schema.Data {
		if capability.ID != "providers.put" {
			continue
		}
		var input struct {
			Properties map[string]struct{ Enum []string }
		}
		if err := json.Unmarshal(capability.InputSchema, &input); err != nil {
			t.Fatal(err)
		}
		for _, mode := range input.Properties["thinking_format"].Enum {
			discovered = discovered || mode == "always_on"
		}
	}
	if !discovered {
		t.Fatal("runtime CLI schema does not expose always_on")
	}
	i.put("providers.put", map[string]any{
		"id": "p", "base_url": i.upstream.URL + "/v1", "api_key": "thinking-test-secret",
		"protocol": "openai", "thinking_format": "top_level", "chat_unsigned_thinking": true,
		"proxy_url": "http://proxy.invalid:7890",
	})
	resource := proxyResource(t, i, "http://proxy.invalid:7890")
	if ref, ok := resource["secret_ref"].(string); !ok || !strings.HasPrefix(ref, "managed:") {
		t.Fatal("managed reference missing")
	}
	resource["thinking_format"] = "always_on"
	version := i.version()
	saved := i.call("providers.put", resource, version, "always-on")
	if !saved.OK {
		t.Fatal(saved.Error)
	}
	if got := proxyResource(t, i, "http://proxy.invalid:7890"); !reflect.DeepEqual(got, resource) {
		t.Fatal("CLI replacement lost provider fields")
	}
	if i.calls.Load() != 0 {
		t.Fatal("saving thinking policy contacted upstream")
	}
	i.server.Close()
	i.close()
	i.start()
	if got := proxyResource(t, i, "http://proxy.invalid:7890"); !reflect.DeepEqual(got, resource) {
		t.Fatal("restart changed provider fields")
	}
	replay := i.call("providers.put", resource, version, "always-on")
	if !replay.OK || replay.Meta.OperationID != saved.Meta.OperationID {
		t.Fatal("CLI retry lost idempotent result")
	}
	version = i.version()
	resource["protocol"] = "anthropic"
	invalid := i.call("providers.put", resource, version, "invalid-native")
	if invalid.OK || invalid.Error == nil || invalid.Error.Code != "invalid_request" || i.version() != version {
		t.Fatal("CLI accepted always_on for native Anthropic or mutated version")
	}
	resource["protocol"] = "openai"
	if got := proxyResource(t, i, "http://proxy.invalid:7890"); !reflect.DeepEqual(got, resource) {
		t.Fatal("rejected replacement changed provider")
	}
}
