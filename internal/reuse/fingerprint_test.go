package reuse

import (
	"strings"
	"testing"
)

const call = `{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{}"}}]}`
const user = `{"role":"user","content":"👋"}`
const tool = `{"role":"tool","tool_call_id":"a","content":"ok"}`

func chat(messages string) []byte { return []byte(`{"messages":[` + messages + `]}`) }
func TestPrefix(t *testing.T) {
	c := New(DefaultConfig())
	turn := c.Begin(false)
	turn.Input(chat(user), true, false)
	turn.publish(object(decode([]byte(call))), Decision{Model: "a"})
	for _, tc := range []struct{ msg, want string }{
		{user + "," + call + "," + tool, ""},
		{user + "," + strings.Replace(call, `"content":null,`, "", 1) + "," + tool, ""},
		{user + "," + call + "," + tool + "," + tool, "incomplete_results"},
		{user + "," + call + "," + tool + "," + user, "mixed_input"},
		{user + "," + strings.Replace(call, "read", "write", 1) + "," + tool, "history_mismatch"},
		{strings.Replace(user, "👋", "x", 1) + "," + call + "," + tool, "history_mismatch"},
	} {
		n := c.Begin(false)
		n.Input(chat(tc.msg), true, false)
		_, r := n.Lookup(false)
		if r.Reason != tc.want {
			t.Errorf("%s => %+v", tc.msg, r)
		}
	}
}
func FuzzEvidence(f *testing.F) {
	f.Add(chat(user + "," + call + "," + tool))
	f.Add([]byte(`{"messages":[],"mess\u0061ges":[]}`))
	c := New(DefaultConfig())
	f.Fuzz(func(t *testing.T, b []byte) { n := c.Begin(false); n.Input(b, true, false); n.Lookup(false) })
}

func TestMessagesParallelAndHistory(t *testing.T) {
	c := New(DefaultConfig())
	scope := c.Scope(Digest{1}, 16<<20)
	const a = `{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"opaque"},{"type":"tool_use","name":"read","id":"a","input":{"x":9007199254740993,"z":true}},{"type":"tool_use","name":"read","id":"b","input":{}}]}`
	const result = `{"type":"tool_result","tool_use_id":"b","is_error":true,"content":"<system-reminder>ok"}`
	const other = `{"type":"tool_result","tool_use_id":"a","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid"}}]}`
	const extra = `{"type":"text","text":"<system-reminder>"}`
	h := `{"system":"fixed","messages":[{"role":"user","content":"` + strings.Repeat("x", 100000) + `"},` + user
	seed := scope.Begin(false)
	seed.Input([]byte(h+`]}`), true, true)
	seed.publish(object(decode([]byte(a))), Decision{Model: "a", Target: "one"})
	raw := h + `,` + a + `,{"role":"user","content":[` + result + `,` + other + `]}],"tools":[]}`
	for _, tc := range []struct{ from, to, reason string }{
		{"fixed", "edited", "history_mismatch"}, {"xxx", "zxx", "history_mismatch"},
		{"9007199254740993", "9007199254740992", "history_mismatch"},
		{"opaque", "changed", "history_mismatch"},
		{`"x":9007199254740993,"z":true`, `"z":true,"x":9007199254740993`, ""},
		{result + "," + other, other + "," + result, ""},
		{`,"tools":[]`, "", ""}, {"," + other, "", "incomplete_results"}, {other, result, "incomplete_results"},
		{other, other + "," + extra, "mixed_input"},
		{`"system":`, `"system":null,"system":`, "unsupported_shape"},
	} {
		n := scope.Begin(true)
		n.Input([]byte(strings.Replace(raw, tc.from, tc.to, 1)), true, true)
		l, r := n.Lookup(false)
		if r.Reason != tc.reason || tc.reason == "" && n.Hit(l, false) == nil {
			t.Errorf("%s: %+v", tc.from, r)
		}
	}
	for _, s := range []Scope{c.Scope(Digest{2}, 16<<20), New(DefaultConfig()).Scope(Digest{1}, 16<<20)} {
		n := s.Begin(false)
		n.Input([]byte(raw), true, true)
		_, r := n.Lookup(false)
		if r.Reason != "not_found" {
			t.Fatal(r)
		}
	}
}
func TestPreviousResultsAreBound(t *testing.T) {
	c := New(DefaultConfig())
	n := c.Begin(false)
	history := user + "," + call + "," + tool
	n.Input(chat(history), true, false)
	next := strings.Replace(call, `"id":"a"`, `"id":"b"`, 1)
	n.publish(object(decode([]byte(next))), Decision{Model: "a"})
	follow := strings.Replace(tool, `"a"`, `"b"`, 1)
	for _, change := range []bool{false, true} {
		q := c.Begin(false)
		prefix := history
		if change {
			prefix = strings.Replace(history, "ok", "changed", 1)
		}
		q.Input(chat(prefix+","+next+","+follow), true, false)
		l, _ := q.Lookup(false)
		if (l.Model == "a") == change {
			t.Fatal(change)
		}
	}
}
