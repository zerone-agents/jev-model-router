package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestGoogleSignaturesCLIInspection(t *testing.T) {
	i := newInstance(t)
	i.provider()
	i.put("models.put", model("signed", true))
	var out, errs bytes.Buffer
	if code := cli.Run(context.Background(), []string{"schema", "route.inspect", "--url", i.server.URL}, nil, &out, &errs); code != 0 {
		t.Fatalf("schema exit %d: %s", code, out.String())
	}
	var discovery struct {
		Data contracts.Capability `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &discovery); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(discovery.Data.InputSchema, []byte(`"thought_signature"`)) || !bytes.Contains(discovery.Data.Call.Schema, []byte(`"thought_signature"`)) {
		t.Fatal("signature history missing from CLI discovery")
	}
	const signature = "OPAQUE_SIGNATURE_CLI_SENTINEL"
	extra := map[string]any{"google": map[string]string{"thought_signature": signature}}
	for _, messages := range [][]any{
		{map[string]any{"role": "assistant", "extra_content": extra}, map[string]string{"role": "user", "content": "continue"}},
		{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]string{"name": "lookup", "arguments": "{}"}, "extra_content": extra}}}, map[string]string{"role": "tool", "tool_call_id": "call_1", "content": "result"}},
	} {
		before := i.version()
		result := i.call("route.inspect", map[string]any{"model": "signed", "messages": messages, "reasoning_effort": "high"}, 0, "")
		if !result.OK || !bytes.Contains(result.Data, []byte(`"model_id":"signed"`)) {
			t.Fatalf("signed history inspection failed: %s %+v", result.Data, result.Error)
		}
		if bytes.Contains(result.Data, []byte(signature)) {
			t.Fatal("inspection exposed signature")
		}
		if i.version() != before || i.calls.Load() != 0 {
			t.Fatal("explicit inspection mutated configuration or called upstream")
		}
	}
}
