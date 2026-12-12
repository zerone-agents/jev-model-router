package contracts

import (
	"encoding/json"
	"testing"
)

func TestModelProbeDiagnosticOutputContract(t *testing.T) {
	var schema json.RawMessage
	for _, c := range Catalog() {
		if c.ID == "models.test" {
			schema = c.OutputSchema
		}
	}
	validator := compile(schema)
	for _, sample := range []string{
		`{"ok":true,"duration_ms":1,"config_version":3}`,
		`{"ok":false,"duration_ms":1,"config_version":3,"error":{"code":"upstream_error","message":"generation provider failed","retryable":false},"diagnostic":{"code":"upstream_permission","message":"Provider denied access","upstream_status":403,"upstream_code":"permission_denied_error","upstream_error":{"body":{"error":{"message":"Subscription access denied"}},"truncated":false,"request_id":"up-123"}}}`,
		`{"ok":false,"duration_ms":1,"config_version":3,"diagnostic":{"code":"timeout","message":"Request failed (timeout)"}}`,
	} {
		v, err := Decode([]byte(sample))
		if err != nil {
			t.Fatal(err)
		}
		if err := validator.Validate(v); err != nil {
			t.Fatalf("probe output rejected by runtime contract: %v", err)
		}
	}
	for _, diagnostic := range []string{
		`{"message":"missing classification"}`,
		`{"code":"upstream_permission","message":"denied","upstream_status":200}`,
		`{"code":"upstream_permission","message":"denied","upstream_error":{"body":"denied"}}`,
		`{"code":"upstream_permission","message":"denied","raw_request":"private"}`,
	} {
		v, _ := Decode([]byte(`{"ok":false,"duration_ms":1,"config_version":3,"diagnostic":` + diagnostic + `}`))
		if err := validator.Validate(v); err == nil {
			t.Fatalf("invalid diagnostic allowed: %s", diagnostic)
		}
	}
}
