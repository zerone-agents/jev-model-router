package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatThoughtSignatureContract(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		valid       bool
	}{
		{"opaque", `{"google":{"thought_signature":"opaque+/=签名"}}`, true},
		{"empty", `{"google":{"thought_signature":""}}`, false},
		{"wrong type", `{"google":{"thought_signature":1}}`, false},
		{"missing", `{"google":{}}`, false},
		{"unknown vendor", `{"other":{"thought_signature":"s"}}`, false},
		{"unknown nested field", `{"google":{"thought_signature":"s","override":true}}`, false},
		{"null", `null`, false},
		{"character boundary", `{"google":{"thought_signature":"` + strings.Repeat("中", 1048576) + `"}}`, true},
		{"too long", `{"google":{"thought_signature":"` + strings.Repeat("s", 1048577) + `"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, messages := range []string{
				`[{"role":"assistant","content":"answer","extra_content":` + tc.extra + `}]`,
				`[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":` + tc.extra + `}]},{"role":"tool","tool_call_id":"call_1","content":"OK"}]`,
			} {
				body := json.RawMessage(`{"model":"m","messages":` + messages + `}`)
				for _, id := range []string{"chat", "route.inspect"} {
					if got := Validate(id, body) == nil; got != tc.valid {
						t.Fatalf("%s valid=%t, want %t", id, got, tc.valid)
					}
				}
			}
		})
	}
	for _, role := range []string{"user", "tool", "system", "developer"} {
		for _, field := range []string{
			`"extra_content":{"google":{"thought_signature":"s"}}`,
			`"tool_calls":[{"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"s"}}}]`,
		} {
			body := json.RawMessage(`{"model":"m","messages":[{"role":"` + role + `","content":"hi",` + field + `}]}`)
			for _, id := range []string{"chat", "route.inspect"} {
				if Validate(id, body) == nil {
					t.Fatalf("%s accepted signature on %s", id, role)
				}
			}
		}
	}
}

func TestInspectionPublishesChatHistorySchema(t *testing.T) {
	b, err := files.ReadFile("schemas/chat.json")
	if err != nil {
		t.Fatal(err)
	}
	var chat map[string]any
	json.Unmarshal(b, &chat)
	want, _ := json.Marshal(chat["properties"].(map[string]any)["messages"])
	for _, c := range Catalog() {
		if c.ID != "route.inspect" {
			continue
		}
		var input map[string]any
		json.Unmarshal(c.InputSchema, &input)
		got, _ := json.Marshal(input["properties"].(map[string]any)["messages"])
		if string(got) != string(want) {
			t.Fatal("inspection and Chat history schemas differ")
		}
		return
	}
	t.Fatal("route.inspect missing")
}
