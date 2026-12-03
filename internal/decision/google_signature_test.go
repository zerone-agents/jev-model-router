package decision

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestGoogleSignaturesExcludedFromSelection(t *testing.T) {
	in := input()
	signature := strings.Repeat("PRIVATE_GOOGLE_SIGNATURE", 2000)
	raw := []byte(`{"model":"auto","messages":[{"role":"user","content":"read the file"},{"role":"assistant","content":"I will inspect it","extra_content":{"google":{"thought_signature":"` + signature + `"}}},{"role":"assistant","tool_calls":[{"id":"call","type":"function","function":{"name":"read","arguments":"{}"},"extra_content":{"google":{"thought_signature":"` + signature + `"}}}]},{"role":"tool","tool_call_id":"call","content":"private result"}]}`)
	if err := json.Unmarshal(raw, &in.Request); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(in.Request)
	if err != nil || !bytes.Contains(before, []byte(signature)) {
		t.Fatal("fixture did not preserve Google signatures")
	}
	state, err := BuildState(in, BudgetPolicy{MaxBytes: 2000})
	if err != nil {
		t.Fatalf("opaque signatures consumed decision budget: %v", err)
	}
	for _, excluded := range []string{"PRIVATE_GOOGLE_SIGNATURE", "thought_signature", "extra_content", "private result"} {
		if bytes.Contains(state, []byte(excluded)) {
			t.Fatalf("selection received excluded field %q", excluded)
		}
	}
	for _, retained := range []string{"read the file", "I will inspect it", `"name":"read"`, `"id":"call"`, `"tool_call_id":"call"`} {
		if !bytes.Contains(state, []byte(retained)) {
			t.Errorf("selection lost supported history %q", retained)
		}
	}
	after, err := json.Marshal(in.Request)
	if err != nil || !bytes.Equal(before, after) || !bytes.Equal(in.Request.PrivacyInput(), raw) {
		t.Fatal("selection changed full generation or privacy input")
	}
}
