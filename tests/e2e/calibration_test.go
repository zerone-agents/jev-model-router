package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestCalibrationCLIWriteReadback(t *testing.T) {
	i := newInstance(t)
	i.provider()
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"schema", "models.put", "--url", i.server.URL}, nil, &out, &stderr); code != 0 {
		t.Fatalf("schema: %d %s", code, stderr.String())
	}
	var schema map[string]any
	if json.Unmarshal(out.Bytes(), &schema) != nil || !bytes.Contains(out.Bytes(), []byte(`"context_calibration"`)) {
		t.Fatal("calibration undiscoverable")
	}
	m := model("small", true)
	m["context_calibration"] = map[string]any{"factor_bps": 12500, "binding": map[string]any{"provider_id": "p", "upstream_name": "gpt-4o-mini", "endpoint": i.upstream.URL + "/v1", "protocol": "openai", "estimator_version": "semantic_bytes_v1", "coverage": "text_only"}}
	i.put("models.put", m)
	r := i.call("models.get", map[string]any{"id": "small"}, 0, "")
	var read struct{ Resource map[string]any }
	if !r.OK || json.Unmarshal(r.Data, &read) != nil || read.Resource["context_calibration"] == nil {
		t.Fatalf("readback: %s", r.Data)
	}
	delete(read.Resource, "health")
	delete(read.Resource, "automatic_effort_levels")
	read.Resource["description"] = "Changed through CLI"
	i.put("models.put", read.Resource)
	r = i.call("models.get", map[string]any{"id": "small"}, 0, "")
	if !r.OK || json.Unmarshal(r.Data, &read) != nil || read.Resource["context_calibration"].(map[string]any)["factor_bps"] != float64(12500) {
		t.Fatal("roundtrip lost calibration")
	}
}

func TestCalibrationInspectionMatchesGeneration(t *testing.T) {
	i := newInstance(t)
	received := make(chan map[string]json.RawMessage, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid generation request")
		}
		received <- body
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"c","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9}}`))
	}))
	defer up.Close()
	i.put("providers.put", map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	small := model("small", true)
	small["upstream_name"] = "small-upstream"
	small["capabilities"].(map[string]any)["context_limit"] = 256000
	small["context_calibration"] = map[string]any{"factor_bps": 12500, "binding": map[string]any{"provider_id": "p", "upstream_name": "small-upstream", "endpoint": up.URL + "/v1", "protocol": "openai", "estimator_version": "semantic_bytes_v1", "coverage": "text_only"}}
	large := model("large", true)
	large["upstream_name"] = "large-upstream"
	large["capabilities"].(map[string]any)["context_limit"] = 1000000
	i.put("models.put", small)
	i.put("models.put", large)
	long := strings.Repeat("x", 959549)
	for _, test := range []struct{ name, text, model, path string }{
		{"filtered", long, "large", "single_candidate"},
		{"fitting", "short", "small", "single_candidate"},
		{"fallback", long, "small", "context_estimate_fallback"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "fitting" {
				large["enabled"] = false
				i.put("models.put", large)
			}
			body := map[string]any{"model": "auto", "messages": []map[string]string{{"role": "system", "content": ""}, {"role": "user", "content": test.text}}, "max_completion_tokens": 8192}
			inspect := i.call("route.inspect", body, 0, "")
			var plan routing.Plan
			if !inspect.OK || json.Unmarshal(inspect.Data, &plan) != nil {
				t.Fatalf("inspect failed: %+v", inspect)
			}
			if plan.ModelID != test.model || plan.Path != test.path {
				t.Fatalf("inspect chose wrong model/path: %+v", plan)
			}
			if len(plan.CapacityChecks) == 0 {
				t.Fatal("inspection missing diagnostics")
			}
			select {
			case <-received:
				t.Fatal("inspection generated")
			default:
			}
			input, _ := json.Marshal(body)
			code, result := i.request("POST", "/v1/chat/completions", "inference-secret", string(input))
			if code != 200 {
				t.Fatalf("generation failed: %d %s", code, result)
			}
			var response struct{ Model string }
			json.Unmarshal(result, &response)
			if response.Model != test.model {
				t.Fatalf("generation differs from inspection: %s", result)
			}
			sent := <-received
			var messages []map[string]string
			if json.Unmarshal(sent["messages"], &messages) != nil || len(messages) != 2 || messages[1]["content"] != test.text {
				t.Fatal("generation lost full original input")
			}
			if string(sent["model"]) != `"`+test.model+`-upstream"` {
				t.Fatalf("wrong upstream: %s", sent["model"])
			}
		})
	}
}
