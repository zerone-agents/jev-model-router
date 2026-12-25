package jsoncheck

import "testing"

func TestRejectDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		ok   bool
	}{
		{"simple_valid", `{"a":1,"b":{"c":2},"d":[{"e":3}]}`, true},
		{"large_number_valid", `{"a":123456789012345678901234567890}`, true},
		{"duplicate_top", `{"a":1,"a":2}`, false},
		{"case_folded_top", `{"Input_Tokens":9999,"input_tokens":1111}`, false},
		{"duplicate_nested", `{"usage":{"cache_creation":{"ephemeral_5m_input_tokens":9999,"ephemeral_5m_input_tokens":3000}}}`, false},
		{"duplicate_in_array", `{"choices":[{"finish_reason":"error","finish_reason":"stop"}]}`, false},
		{"trailing_json", `{"a":1}{"b":2}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := RejectDuplicateKeys([]byte(tc.raw))
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
		})
	}
}
