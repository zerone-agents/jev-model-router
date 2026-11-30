package e2e

import (
	"bytes"
	"context"
	"encoding/json"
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
