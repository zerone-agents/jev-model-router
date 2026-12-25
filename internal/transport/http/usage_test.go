package httptransport

import "testing"

func TestInputFeedback(t *testing.T) {
	var u usageCounter
	u.messages([]byte(`{"message":{"usage":{"input_tokens":12,"cache_read_input_tokens":13,"cache_creation_input_tokens":1}}}`))
	u.messages([]byte(`{"usage":{"output_tokens":42}}`))
	if u.input != 26 {
		t.Fatal(u.input)
	}
	u.messages([]byte(`{"usage":{"input_tokens":12,"cache_read_input_tokens":13,"cache_creation_input_tokens":1}}`))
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

func TestMessagesUsagePartitions(t *testing.T) {
	for _, tc := range []struct {
		start, delta string
		want         int64
	}{
		{`{"input_tokens":1111}`, `{"cache_read_input_tokens":3000,"output_tokens":2}`, 4111},
		{`{"input_tokens":1111,"cache_read_input_tokens":2000}`, `{"cache_read_input_tokens":3000}`, 0},
		{`{"input_tokens":1111,"cache_read_input_tokens":2000}`, `{"input_tokens":2111,"cache_read_input_tokens":1000}`, 0},
		{`{"cache_read_input_tokens":2000}`, `{"output_tokens":2}`, 0},
		{`{"input_tokens":1111,"cache_creation_input_tokens":20}`, `{"cache_creation_input_tokens":20,"cache_read_input_tokens":10}`, 1141},
	} {
		var u usageCounter
		u.messages([]byte(`{"message":{"usage":` + tc.start + `}}`))
		u.messages([]byte(`{"usage":` + tc.delta + `}`))
		if u.input != tc.want {
			t.Errorf("%s then %s: got %d want %d", tc.start, tc.delta, u.input, tc.want)
		}
	}
}

func TestCacheCreationAcrossFrames(t *testing.T) {
	var u usageCounter
	u.messages([]byte(`{"message":{"usage":{"input_tokens":1111,"cache_creation":{"ephemeral_5m_input_tokens":3000}}}}`))
	if u.input != 0 {
		t.Fatal("missing total")
	}
	u.messages([]byte(`{"usage":{"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_1h_input_tokens":0}}}`))
	if u.input != 4111 {
		t.Fatal(u.input)
	}
	u.messages([]byte(`{"usage":{"cache_creation":{"ephemeral_5m_input_tokens":2999,"ephemeral_1h_input_tokens":1}}}`))
	if u.input != 0 {
		t.Fatal("conflicting partitions")
	}
}

func TestMessagesUsageRejectsDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"dup_input_tokens", `{"usage":{"input_tokens":9999,"input_tokens":1111,"output_tokens":1}}`},
		{"case_folded_usage", `{"Usage":{"input_tokens":9999,"output_tokens":1},"usage":{"input_tokens":1111,"output_tokens":1}}`},
		{"case_folded_input_tokens", `{"usage":{"Input_Tokens":9999,"input_tokens":1111,"output_tokens":1}}`},
		{"dup_nested_cache_creation", `{"usage":{"input_tokens":1111,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":9999,"ephemeral_5m_input_tokens":3000}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var u usageCounter
			u.messages([]byte(tc.raw))
			if !u.invalid || u.input != 0 {
				t.Fatalf("invalid=%v input=%d want invalid=true input=0", u.invalid, u.input)
			}
		})
	}
}
