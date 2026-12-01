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
