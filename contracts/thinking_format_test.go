package contracts

import (
	"encoding/json"
	"testing"
)

func TestProviderThinkingFormatContracts(t *testing.T) {
	config, err := files.ReadFile("schemas/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var definitions map[string]json.RawMessage
	if err := json.Unmarshal(config, &definitions); err != nil {
		t.Fatal(err)
	}
	schemas := map[string]json.RawMessage{
		"provider":       definitions["provider"],
		"provider_write": definitions["provider_write"],
	}
	var put Capability
	for _, capability := range Catalog() {
		var output struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		switch capability.ID {
		case "providers.put", "providers.get":
			if err := json.Unmarshal(capability.OutputSchema, &output); err != nil {
				t.Fatal(err)
			}
			schemas[capability.ID+" output"] = output.Properties["resource"]
			if capability.ID == "providers.put" {
				put = capability
				schemas["providers.put input"] = capability.InputSchema
			}
		case "providers.list":
			if err := json.Unmarshal(capability.OutputSchema, &output); err != nil {
				t.Fatal(err)
			}
			var items struct{ Items json.RawMessage }
			if err := json.Unmarshal(output.Properties["items"], &items); err != nil {
				t.Fatal(err)
			}
			schemas["providers.list output"] = items.Items
		}
	}
	for _, tc := range []struct {
		fields string
		valid  bool
	}{
		{"", true},
		{`,"thinking_format":"chat_template_kwargs"`, true},
		{`,"thinking_format":"top_level"`, true},
		{`,"thinking_format":"top_level","protocol":"anthropic"`, true},
		{`,"thinking_format":"always_on"`, true},
		{`,"thinking_format":"always_on","protocol":"openai"`, true},
		{`,"thinking_format":"always_on","protocol":"anthropic"`, false},
		{`,"thinking_format":"always_on","protocol":null`, false},
		{`,"thinking_format":"unknown"`, false},
		{`,"thinking_format":null`, false},
	} {
		body := json.RawMessage(`{"id":"p","base_url":"https://example.com/v1","secret_ref":"env:KEY"` + tc.fields + `}`)
		value, err := Decode(body)
		if err != nil {
			t.Fatal(err)
		}
		for name, schema := range schemas {
			if valid := compile(schema).Validate(value) == nil; valid != tc.valid {
				t.Errorf("%s %s: valid=%t, want %t", name, tc.fields, valid, tc.valid)
			}
		}
		if valid := Validate("providers.put", body) == nil; valid != tc.valid {
			t.Errorf("write validation %s: valid=%t, want %t", tc.fields, valid, tc.valid)
		}
		envelope := map[string]any{"input": value, "expected_version": 1, "idempotency_key": "thinking-format"}
		if valid := compile(put.Call.Schema).Validate(envelope) == nil; valid != tc.valid {
			t.Errorf("discovered call %s: valid=%t, want %t", tc.fields, valid, tc.valid)
		}
	}
}
