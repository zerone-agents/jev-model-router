package httptransport

import "testing"

func TestInputFeedback(t *testing.T) {
	var u usageCounter
	u.messages([]byte(`{"message":{"usage":{"input_tokens":12,"cache_read_input_tokens":13,"cache_creation_input_tokens":1}}}`))
	u.messages([]byte(`{"usage":{"output_tokens":42}}`))
	if u.input != 26 {
		t.Fatal(u.input)
	}
	u.messages([]byte(`{"usage":{"input_tokens":12,"cache_read_input_tokens":14}}`))
	if u.input != 26 {
		t.Fatal("double counted")
	}
	u.messages([]byte(`{"usage":{"input_tokens":22}}`))
	if u.input != 0 {
		t.Fatal("conflict")
	}
	u.messages([]byte(`{"usage":{"input_tokens":12,"cache_read_input_tokens":14}}`))
	if u.input != 0 {
		t.Fatal("accepted after conflict")
	}
}
