package reuse

import (
	"strings"
	"testing"
)

func TestSDKToolRoundTrip(t *testing.T) {
	const start = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`
	const end = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read","arguments":"{\"b\": 2, \"a\":1}"}}]},"finish_reason":"tool_calls"}]}`
	const usage = `data: {"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"completion_tokens":7}}`
	const echo = `{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{\"a\":1,\"b\":2}"}}]}`
	for _, tc := range []struct {
		frame string
		ok    bool
	}{
		{usage, true},
		{strings.Replace(usage, "{}", `{"content":"more"}`, 1), false},
		{strings.Replace(usage, "null", `"stop"`, 1), false},
		{strings.Replace(usage, `"index":0`, `"index":1`, 1), false},
		{strings.Replace(usage, `"usage"`, `"other"`, 1), false},
	} {
		c := New(DefaultConfig())
		n := c.Begin(false)
		n.Input(chat(user), true, false)
		for _, s := range []string{start, end, tc.frame, "data: [DONE]"} {
			n.Observe([]byte(s + "\n\n"))
		}
		n.Complete(Decision{Target: "p", Model: "a"})
		next := c.Begin(false)
		next.Input(chat(user+","+echo+","+tool), true, false)
		l, r := next.Lookup(false)
		if (l.Model == "a") != tc.ok {
			t.Errorf("%s: %+v", tc.frame, r)
		}
	}
}
func TestStrictUnicode(t *testing.T) {
	for _, s := range []string{`"�"`, `"\ufffd"`, `"\uD83D\uDE03"`, `"\\ud800"`, `{"�":1}`} {
		if decode([]byte(s)) == nil {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{`"\ud800"`, `"\ude00"`, `"\ud800\\udc00"`, `{"�":1,"\ufffd":2}`, `{"\udfff":1}`, "\"\xff\""} {
		if decode([]byte(s)) != nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestSDKHistoryBoundaries(t *testing.T) {
	const history = `{"role":"user","content":"old �"}`
	const original = `{"role":"assistant","content":"","tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{\"n\":9007199254740993,\"arr\":[1,2]}"}}]}`
	c := New(DefaultConfig())
	n := c.Begin(false)
	n.Input(chat(history), true, false)
	n.publish(object(decode([]byte(original))), Decision{Model: "a"})
	for _, tc := range []struct{ from, to, want string }{
		{"�", `\ufffd`, ""},
		{"�", "x", "history_mismatch"},
		{"9007199254740993", "9007199254740992", "history_mismatch"},
		{"[1,2]", "[2,1]", "history_mismatch"},
		{"[1,2]", `[1,2],\"n\":1`, "unsupported_shape"},
		{`"content":""`, `"content":" "`, "history_mismatch"},
	} {
		next := c.Begin(false)
		next.Input(chat(strings.Replace(history+","+original+","+tool, tc.from, tc.to, 1)), true, false)
		_, r := next.Lookup(false)
		if r.Reason != tc.want {
			t.Errorf("%s: %+v", tc.to, r)
		}
	}
}

func TestPublicationOutcome(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"", "incomplete_output"},
		{"data: invalid", "unsupported_output"},
		{`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`, "no_tool_calls"},
		{`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[]}}]}`, "invalid_tool_calls"},
	} {
		n := New(DefaultConfig()).Begin(false)
		n.Input(chat(user), true, false)
		if tc.body != "" {
			n.Observe([]byte(tc.body))
		}
		if got := n.Complete(Decision{Target: "one"}); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}
