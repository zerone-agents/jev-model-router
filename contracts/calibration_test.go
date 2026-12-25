package contracts

import (
	"encoding/json"
	"testing"
)

func TestInspectionCalibrationOutputContract(t *testing.T) {
	var schema json.RawMessage
	for _, c := range Catalog() {
		if c.ID == "route.inspect" {
			schema = c.OutputSchema
		}
	}
	sample := json.RawMessage(`{"config_version":1,"model_id":"large","candidate_ids":["large"],"path":"single_candidate","context_exact":false,"capacity_checks":[{"model_id":"small","context_limit":256000,"method":"semantic_bytes_v1","exact":false,"base_input_tokens":239896,"adjusted_input_tokens":299870,"output_reserve":8192,"total_tokens":308062,"factor_bps":12500,"configured_factor_bps":12500,"outcome":"excluded","reason":"context_limit_exceeded"},{"model_id":"large","context_limit":1000000,"method":"semantic_bytes_v1","exact":false,"base_input_tokens":239896,"adjusted_input_tokens":239896,"output_reserve":8192,"total_tokens":248088,"factor_bps":10000,"outcome":"admitted","calibration_skip_reason":"not_configured"}]}`)
	v, err := Decode(sample)
	if err != nil {
		t.Fatal(err)
	}
	if err = compile(schema).Validate(v); err != nil {
		t.Fatal("discovered inspection schema rejects capacity diagnostics", err)
	}
}

func TestDynamicDiscovery(t *testing.T) {
	seen := 0
	for _, c := range Catalog() {
		switch c.ID {
		case "calibration.list", "calibration.get", "calibration.reset":
			seen++
			if c.Write != (c.ID == "calibration.reset") || c.Role != "settings" {
				t.Fatal(c.ID)
			}
			for _, e := range c.Examples {
				if Validate(c.ID, e) != nil {
					t.Fatalf("%s %s", c.ID, e)
				}
			}
		}
	}
	if seen != 3 {
		t.Fatal(seen)
	}
	if Validate("calibration.reset", json.RawMessage(`{"model_id":"m","length_bucket":"short"}`)) == nil {
		t.Fatal("ambiguous reset")
	}
}
