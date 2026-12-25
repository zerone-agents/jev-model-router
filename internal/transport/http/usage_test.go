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

func TestMessagesUsageBigModelZeroStart(t *testing.T) {
	t.Run("positive", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			frames []string
			want   int64
		}{
			{
				name: "bigmodel_direct_capture_shape",
				frames: []string{
					`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19,"cache_read_input_tokens":0,"server_tool_use":{"web_search_requests":0},"service_tier":"standard"}}`,
				},
				want: 931,
			},
			{
				name: "intermediate_output_only_delta",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"output_tokens":5}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19,"cache_read_input_tokens":0}}`,
				},
				want: 931,
			},
			{
				name: "zero_cache_fields_in_start",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":7,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`,
				},
				want: 931,
			},
			{
				name: "100pct_cache_hit_omitted_input",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"cache_read_input_tokens":1000,"output_tokens":19}}`,
				},
				want: 1000,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var u usageCounter
				for _, f := range tc.frames {
					u.messages([]byte(f))
				}
				if u.invalid || u.input != tc.want {
					t.Fatalf("invalid=%v input=%d want invalid=false input=%d", u.invalid, u.input, tc.want)
				}
			})
		}
	})

	t.Run("negative", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			frames      []string
			wantInvalid bool
		}{
			{
				name: "start_100pct_cache_hit_conflict",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":1000}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_nonzero_output_conflict",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":5}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_nonzero_cache_creation_conflict",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":10}}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "two_deltas_conflict_931_then_0",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":10}}`,
					`{"type":"message_delta","usage":{"input_tokens":0,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "two_deltas_conflict_0_then_931",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":0,"output_tokens":10}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "second_message_start_after_delta_conflict",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":10}}`,
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
				},
				wantInvalid: true,
			},
			{
				name: "second_message_start_before_delta_conflict",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":10}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_zero_with_duplicate_key",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":999,"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "delta_with_duplicate_key",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":999,"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_with_null_input",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":null,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_with_null_output",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":null}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "only_zero_input_in_entire_stream",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"output_tokens":5}}`,
				},
				wantInvalid: false,
			},
			{
				name: "two_deltas_conflict_931_then_932",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":10}}`,
					`{"type":"message_delta","usage":{"input_tokens":932,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_unknown_field_service_tier_conflict",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0,"service_tier":"standard"}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_zero_negative_zero_input",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":-0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_zero_top_level_usage_present",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}},"usage":{"input_tokens":0,"output_tokens":0}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_zero_top_level_empty_usage_object",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}},"usage":{}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
			{
				name: "delta_carrying_message_usage_rejected",
				frames: []string{
					`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","message":{"usage":{"cache_read_input_tokens":1000}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"cache_read_input_tokens":2000}}`,
				},
				wantInvalid: true,
			},
			{
				name: "start_zero_case_folded_outer_keys",
				frames: []string{
					`{"TYPE":"message_start","MESSAGE":{"USAGE":{"input_tokens":0,"output_tokens":0}}}`,
					`{"type":"message_delta","usage":{"input_tokens":931,"output_tokens":19}}`,
				},
				wantInvalid: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var u usageCounter
				for _, f := range tc.frames {
					u.messages([]byte(f))
				}
				if u.invalid != tc.wantInvalid || u.input != 0 {
					t.Fatalf("invalid=%v input=%d want invalid=%v input=0", u.invalid, u.input, tc.wantInvalid)
				}
			})
		}
	})
}
