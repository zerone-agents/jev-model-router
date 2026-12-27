package reuse

import (
	"testing"
)

func TestResponsesToolContinuationReuse(t *testing.T) {
	c := New(DefaultConfig())

	t.Run("hit links query_id and isolates from chat cache", func(t *testing.T) {
		t1 := c.Begin(false)
		req1 := []byte(`{"model":"auto","input":"call tool_1"}`)
		t1.InputResponses(req1, true)
		if _, rep := t1.Lookup(false); rep.Status != "not_applicable" || rep.Reason != "new_input" {
			t.Fatalf("expected new_input on turn 1, got %+v", rep)
		}
		t1.Observe([]byte(`{"id":"resp_1","object":"response","status":"completed","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"tool_1","arguments":"{}"}]}`))
		if pub := t1.Complete(Decision{QueryID: "q-orig", Version: 1, Model: "m1", Target: "t1"}); pub != "published" {
			t.Fatalf("expected published, got %q", pub)
		}

		// Second turn with matching trailing function_call + function_call_output hits and links query_id.
		t2 := c.Begin(false)
		req2 := []byte(`{"model":"auto","input":[{"role":"user","content":"call tool_1"},{"id":"fc_1","type":"function_call","call_id":"call_1","name":"tool_1","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`)
		t2.InputResponses(req2, true)
		l, rep := t2.Lookup(false)
		if rep.Status != "miss" || rep.Reason != "" || l.Model != "m1" || l.Target != "t1" {
			t.Fatalf("expected live reuse lookup hit, got lookup=%+v report=%+v", l, rep)
		}
		if got := t2.QueryID("req-2"); got != "q-orig" {
			t.Fatalf("expected linked query_id q-orig, got %q", got)
		}
		if hit := t2.Hit(l, true); hit == nil || hit.Status != "hit" {
			t.Fatalf("expected hit report, got %+v", hit)
		}

		// New user input misses reuse.
		t3 := c.Begin(false)
		req3 := []byte(`{"model":"auto","input":[{"role":"user","content":"new question"}]}`)
		t3.InputResponses(req3, true)
		if _, rep := t3.Lookup(false); rep.Reason != "new_input" {
			t.Fatalf("expected new_input on new user message, got %+v", rep)
		}
		if got := t3.QueryID("req-3"); got != "req-3" {
			t.Fatalf("expected own request id on miss, got %q", got)
		}
	})

	t.Run("explicit model bypasses reuse and SSE response.completed publishes", func(t *testing.T) {
		te := c.Begin(false)
		te.InputResponses([]byte(`{"model":"m1","input":"hi"}`), false)
		if _, rep := te.Lookup(false); rep.Reason != "explicit" {
			t.Fatalf("expected explicit bypass, got %+v", rep)
		}

		ts := c.Begin(false)
		ts.InputResponses([]byte(`{"model":"auto","input":"sse tool"}`), true)
		ts.Observe([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r_s\"}}"))
		ts.Observe([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r_s\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_s\",\"type\":\"function_call\",\"call_id\":\"call_s\",\"name\":\"t\",\"arguments\":\"{}\"}]}}"))
		if pub := ts.Complete(Decision{QueryID: "q-sse", Version: 1, Model: "m2", Target: "t2"}); pub != "published" {
			t.Fatalf("expected SSE published, got %q", pub)
		}
	})

	t.Run("rejects missing output, duplicate call_ids, and mismatched terminal status", func(t *testing.T) {
		// Missing output field on function_call_output
		tm := c.Begin(false)
		tm.InputResponses([]byte(`{"model":"auto","input":[{"role":"user","content":"u"},{"type":"function_call","call_id":"c1","name":"t","arguments":"{}"},{"type":"function_call_output","call_id":"c1"}]}`), true)
		if _, rep := tm.Lookup(false); rep.Reason != "unsupported_shape" {
			t.Fatalf("expected unsupported_shape for missing output field, got %+v", rep)
		}

		// Duplicate call_id in function_call_output
		td := c.Begin(false)
		td.InputResponses([]byte(`{"model":"auto","input":[{"role":"user","content":"u"},{"type":"function_call","call_id":"c1","name":"t","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"a"},{"type":"function_call_output","call_id":"c1","output":"b"}]}`), true)
		if _, rep := td.Lookup(false); rep.Reason != "unsupported_shape" {
			t.Fatalf("expected unsupported_shape for duplicate output call_id, got %+v", rep)
		}

		// Duplicate call_id in published assistant output
		tp := c.Begin(false)
		tp.InputResponses([]byte(`{"model":"auto","input":"dup"}`), true)
		tp.Observe([]byte(`{"id":"r_d","object":"response","status":"completed","output":[{"id":"f1","type":"function_call","call_id":"dup","name":"t","arguments":"{}"},{"id":"f2","type":"function_call","call_id":"dup","name":"t","arguments":"{}"}]}`))
		if pub := tp.Complete(Decision{QueryID: "q-dup", Version: 1, Model: "m1", Target: "t1"}); pub != "invalid_tool_calls" {
			t.Fatalf("expected invalid_tool_calls for duplicate call_id in output, got %q", pub)
		}

		// Outer event response.completed with inner status: incomplete must NOT publish
		ti := c.Begin(false)
		ti.InputResponses([]byte(`{"model":"auto","input":"mismatch"}`), true)
		ti.Observe([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r_i\",\"status\":\"incomplete\",\"output\":[{\"id\":\"fc_i\",\"type\":\"function_call\",\"call_id\":\"call_i\",\"name\":\"t\",\"arguments\":\"{}\"}]}}"))
		if pub := ti.Complete(Decision{QueryID: "q-inc", Version: 1, Model: "m1", Target: "t1"}); pub != "no_tool_calls" && pub != "unsupported_output" {
			t.Fatalf("expected no publish on mismatched inner status incomplete, got %q", pub)
		}

		// output: null, boolean, number, object, or invalid array blocks must miss reuse; output: "" and valid content blocks must still work
		for _, bad := range []string{
			`null`,
			`true`,
			`123`,
			`{}`,
			`[false]`,
			`[null]`,
			`[{}]`,
			`[{"type":"input_text"}]`,
			`[{"type":"unknown","text":"x"}]`,
		} {
			tb := c.Begin(false)
			tb.InputResponses([]byte(`{"model":"auto","input":[{"role":"user","content":"call tool_1"},{"id":"fc_1","type":"function_call","call_id":"call_1","name":"tool_1","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":`+bad+`}]}`), true)
			if _, rep := tb.Lookup(false); rep.Reason != "unsupported_shape" {
				t.Fatalf("expected unsupported_shape for output=%s, got %+v", bad, rep)
			}
		}
		te0 := c.Begin(false)
		te0.InputResponses([]byte(`{"model":"auto","input":"empty out"}`), true)
		te0.Observe([]byte(`{"id":"r_e0","object":"response","status":"completed","output":[{"id":"fc_e0","type":"function_call","call_id":"call_e0","name":"t","arguments":"{}"}]}`))
		if pub := te0.Complete(Decision{QueryID: "q-e0", Version: 1, Model: "m1", Target: "t1"}); pub != "published" {
			t.Fatalf("expected published, got %q", pub)
		}
		for _, valid := range []string{`""`, `[{"type":"input_text","text":"ok"}]`} {
			te1 := c.Begin(false)
			te1.InputResponses([]byte(`{"model":"auto","input":[{"role":"user","content":"empty out"},{"id":"fc_e0","type":"function_call","call_id":"call_e0","name":"t","arguments":"{}"},{"type":"function_call_output","call_id":"call_e0","output":`+valid+`}]}`), true)
			l, rep := te1.Lookup(false)
			if rep.Status != "miss" || rep.Reason != "" || l.Model != "m1" {
				t.Fatalf("expected output=%s to hit reuse, got lookup=%+v report=%+v", valid, l, rep)
			}
		}
	})
}
