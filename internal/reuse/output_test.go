package reuse

import (
	"encoding/json"
	"testing"
)

func TestStreamPublish(t *testing.T) {
	for _, end := range []string{"", "[DONE]", "bad"} {
		c := New(DefaultConfig())
		n := c.Begin(false)
		n.Input(chat(user), true, false)
		for _, s := range []string{
			`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read","arguments":"{"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`, end} {
			if s != "" {
				n.Observe([]byte("data: " + s + "\n\n"))
			}
		}
		n.Complete(Decision{Model: "a", Target: "id"})
		r := c.Begin(false)
		r.Input(chat(user+","+call+","+tool), true, false)
		l, _ := r.Lookup(false)
		if (l.Model == "a") != (end == "[DONE]") {
			t.Fatal(end, l)
		}
	}
}

func TestSignedMessagesSSE(t *testing.T) {
	c := New(DefaultConfig())
	turn := c.Begin(false)
	turn.Input(chat(user), true, true)
	for _, data := range []string{
		`{"type":"message_start","message":{"role":"assistant","content":[]}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"a"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"b"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"x","name":"read","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`} {
		turn.Observe([]byte("event: " + str(object(decode([]byte(data)))["type"]) + "\ndata: " + data + "\n\n"))
	}
	turn.Complete(Decision{Model: "a", Target: "one"})
	n := c.Begin(false)
	n.Input(chat(user+`,{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"ab"},{"type":"tool_use","id":"x","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"ok"}]}`), true, true)
	l, _ := n.Lookup(false)
	if l.Model != "a" || n.Allows("b", "two") {
		t.Fatal(l)
	}
}
func TestNonPublishingOutput(t *testing.T) {
	c := New(DefaultConfig())
	for _, body := range []string{
		`{"choices":[{"finish_reason":"stop","message":` + call + `}]}`,
		`{"choices":[{"finish_reason":"tool_calls","message":` + call + `},{}]}`,
		`{"choices":[{"finish_reason":"tool_calls","message":` + call + `,"message":` + call + `}]}`,
		`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[]}}]}`,
	} {
		n := c.Begin(false)
		n.Input(chat(user), true, false)
		n.Observe([]byte(body))
		n.Complete(Decision{Target: "one"})
	}
	if c.Stats().Entries != 0 {
		t.Fatal(c.Stats())
	}
}

func TestInterleavedSignedChat(t *testing.T) {
	c := New(DefaultConfig())
	turn := c.Begin(false)
	turn.Input(chat(user), true, false)
	for _, data := range []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"a","function":{"name":"read","arguments":"{"}},{"index":1,"type":"function","id":"b","function":{"name":"read","arguments":"{"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"}"}},{"index":0,"function":{"arguments":"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"extra_content":{"google":{"thought_signature":"opaque"}},"function":{"arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"[DONE]"} {
		turn.Observe([]byte("data: " + data + "\n\n"))
	}
	turn.Complete(Decision{Target: "one", Model: "a"})
	const a = `{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"read","arguments":"{}"}},{"type":"function","id":"b","function":{"name":"read","arguments":"{}"},"extra_content":{"google":{"thought_signature":"opaque"}}}]}`
	const b = `{"role":"tool","tool_call_id":"b","content":"ok"}`
	for _, results := range []string{b + "," + tool, tool + "," + b, tool, b + "," + b} {
		n := c.Begin(false)
		n.Input(chat(user+","+a+","+results), true, false)
		l, _ := n.Lookup(false)
		if (l.Model == "a") != (results == b+","+tool || results == tool+","+b) {
			t.Fatal(results, l)
		}
	}
}

func TestRepeatedToolTypeAcrossDeltas(t *testing.T) {
	c := New(DefaultConfig())
	turn := c.Begin(false)
	turn.Input(chat(user), true, false)
	for _, s := range []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read","arguments":"{\"x\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
		"[DONE]",
	} {
		turn.Observe([]byte("data: " + s + "\n\n"))
	}
	calls := array(turn.output.msg["tool_calls"])
	if len(calls) != 1 {
		t.Fatalf("tool calls = %v", calls)
	}
	call := object(calls[0])
	fn := object(call["function"])
	if call["id"] != "a" || call["type"] != "function" || fn["name"] != "read" || fn["arguments"] != `{"x":1}` {
		t.Fatalf("assembled call = %v", call)
	}
	if got := turn.Complete(Decision{Model: "a", Target: "one"}); got != "published" {
		t.Fatalf("publication = %q, want published", got)
	}

	next := c.Begin(false)
	next.Input(chat(user+`,{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{\"x\":1}"}}]},`+tool), true, false)
	l, r := next.Lookup(false)
	if l.Model != "a" || r.Reason != "" {
		t.Fatalf("lookup = %+v, %+v", l, r)
	}
}

func TestRepeatedToolTypeKeepsParallelCallsSeparate(t *testing.T) {
	c := New(DefaultConfig())
	turn := c.Begin(false)
	turn.Input(chat(user), true, false)
	for _, s := range []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read","arguments":"{\"x\":"}},{"index":1,"id":"b","type":"function","function":{"name":"read","arguments":"{\"y\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":"1}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"type":"function","function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`,
		"[DONE]",
	} {
		turn.Observe([]byte("data: " + s + "\n\n"))
	}
	calls := array(turn.output.msg["tool_calls"])
	if len(calls) != 2 {
		t.Fatalf("tool calls = %v", calls)
	}
	for i, want := range []struct{ id, args string }{{"a", `{"x":1}`}, {"b", `{"y":2}`}} {
		call := object(calls[i])
		fn := object(call["function"])
		if call["id"] != want.id || call["type"] != "function" || fn["name"] != "read" || fn["arguments"] != want.args {
			t.Fatalf("call %d = %v", i, call)
		}
	}
	if got := turn.Complete(Decision{Model: "a", Target: "one"}); got != "published" {
		t.Fatalf("publication = %q, want published", got)
	}
}

func TestInvalidRepeatedToolTypePreventsPublication(t *testing.T) {
	framesFor := func(firstType, nextType string) []string {
		firstTypeField := ""
		if firstType != "" {
			firstTypeField = `,"type":` + firstType
		}
		nextTypeField := ""
		if nextType != "" {
			nextTypeField = `,"type":` + nextType
		}
		return []string{
			`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"a"` + firstTypeField + `,"function":{"name":"read","arguments":"{"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0` + nextTypeField + `,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
			"[DONE]",
		}
	}
	assertFramesValid := func(t *testing.T, frames []string) {
		t.Helper()
		for _, frame := range frames[:2] {
			if !json.Valid([]byte(frame)) {
				t.Fatalf("test frame is not valid JSON: %s", frame)
			}
		}
	}
	run := func(t *testing.T, frames []string, wantPublication string, wantEntries int) {
		t.Helper()
		assertFramesValid(t, frames)
		c := New(DefaultConfig())
		turn := c.Begin(false)
		turn.Input(chat(user), true, false)
		for _, s := range frames {
			turn.Observe([]byte("data: " + s + "\n\n"))
		}
		if wantPublication == "published" {
			calls := array(turn.output.msg["tool_calls"])
			if len(calls) != 1 {
				t.Fatalf("tool calls = %v", calls)
			}
			call := object(calls[0])
			fn := object(call["function"])
			if call["type"] != "function" || fn["arguments"] != "{}" {
				t.Fatalf("assembled control call = %v", call)
			}
		}
		if got := turn.Complete(Decision{Model: "a", Target: "one"}); got != wantPublication {
			t.Fatalf("publication = %q, want %q", got, wantPublication)
		}
		if c.Stats().Entries != wantEntries {
			t.Fatalf("entries = %d, want %d", c.Stats().Entries, wantEntries)
		}
	}

	t.Run("same-function-control-publishes", func(t *testing.T) {
		run(t, framesFor(`"function"`, `"function"`), "published", 1)
	})
	for _, tc := range []struct {
		name  string
		first string
		next  string
	}{
		{"conflict", `"function"`, `"tool"`},
		{"malformed-first", `"tool"`, `"function"`},
		{"malformed-repeat", `"function"`, `7`},
		{"null-repeat", `"function"`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, framesFor(tc.first, tc.next), "unsupported_output", 0)
		})
	}
}
