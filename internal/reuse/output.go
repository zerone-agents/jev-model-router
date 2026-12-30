package reuse

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// The final HTTP encoders write one JSON document or complete SSE frame
// per write. Unexpected framing disables publication without delaying delivery.
type response struct {
	msg                         obj
	started, finished, terminal bool
	noTools                     bool
	calls                       []any
	parts                       map[string]*strings.Builder
	blocks                      []any
	open                        obj
}

func (t *Turn) Observe(b []byte) {
	if t == nil || !t.eligible {
		return
	}
	t.remaining -= int64(len(b))
	ok := false
	if t.remaining >= 0 && !t.output.terminal {
		if t.responses {
			ok = t.output.observeResponses(bytes.TrimSpace(b))
		} else {
			ok = t.output.observe(bytes.TrimSpace(b), t.native)
		}
	}
	if !ok {
		t.eligible = false
		switch {
		case t.remaining < 0:
			t.skip = "output_limit"
		case t.output.noTools:
			t.skip = "no_tool_calls"
		default:
			t.skip = "unsupported_output"
		}
		t.output = response{}
	}
}

func (o *response) observeResponses(b []byte) bool {
	var body []byte
	if bytes.HasPrefix(b, []byte("event: ")) {
		_, data, ok := bytes.Cut(b, []byte("\ndata: "))
		if !ok {
			return false
		}
		body = data
	} else if bytes.HasPrefix(b, []byte("data: ")) {
		body = b[6:]
	} else {
		if o.started {
			return false
		}
		m := object(decode(b))
		if m == nil || m["object"] != "response" || m["status"] != "completed" {
			o.noTools = m != nil && m["status"] != nil
			return false
		}
		return o.finalizeResponsesOutput(array(m["output"]))
	}
	m := object(decode(body))
	if m == nil {
		return false
	}
	o.started = true
	if m["type"] == "response.completed" {
		resp := object(m["response"])
		if resp == nil || resp["status"] != "completed" {
			o.noTools = resp != nil && resp["status"] != nil
			return false
		}
		return o.finalizeResponsesOutput(array(resp["output"]))
	}
	return true
}

func (o *response) finalizeResponsesOutput(items []any) bool {
	hasTool := false
	for _, it := range items {
		if object(it)["type"] == "function_call" {
			hasTool = true
			break
		}
	}
	if !hasTool {
		o.noTools = true
		return false
	}
	o.msg = obj{"output": items}
	o.finished = true
	o.terminal = true
	return true
}

// Complete reports publication separately from the lookup on this request.
func (t *Turn) Complete(d Decision) string {
	switch {
	case t == nil || t.inspect || t.report.Status == "disabled" || t.report.Reason == "explicit":
		return ""
	case t.skip != "":
		return t.skip
	case !t.eligible:
		return "unsupported_input"
	case d.Target == "":
		return "missing_target"
	case !t.output.terminal || !t.output.finished:
		return "incomplete_output"
	}
	result := t.publish(t.output.msg, d)
	t.eligible = false
	return result
}
func (o *response) observe(b []byte, native bool) bool {
	if bytes.HasPrefix(b, []byte("event: ")) {
		if !native {
			return false
		}
		event, body, ok := bytes.Cut(b, []byte("\ndata: "))
		m := object(decode(body))
		return ok && string(event[7:]) == m["type"] && o.messageEvent(m)
	}
	if bytes.HasPrefix(b, []byte("data: ")) {
		if native {
			return false
		}
		body := b[6:]
		if bytes.Equal(body, []byte("[DONE]")) {
			o.terminal = true
			return o.finished
		}
		return o.chatEvent(object(decode(body)))
	}
	if o.started {
		return false
	}
	m := object(decode(b))
	if native {
		if m["stop_reason"] != "tool_use" {
			o.noTools = m["stop_reason"] != nil
			return false
		}
		o.msg = obj{"role": m["role"], "content": m["content"]}
	} else {
		a := array(m["choices"])
		if len(a) != 1 || object(a[0])["finish_reason"] != "tool_calls" {
			o.noTools = len(a) == 1 && object(a[0])["finish_reason"] != nil
			return false
		}
		o.msg = object(object(a[0])["message"])
	}
	o.finished = true
	o.terminal = true
	return true
}

func (o *response) append(key string, v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	if o.parts == nil {
		o.parts = map[string]*strings.Builder{}
	}
	if o.parts[key] == nil {
		o.parts[key] = new(strings.Builder)
	}
	o.parts[key].WriteString(s)
	return true
}
func index(v any) int {
	n, ok := v.(json.Number)
	if !ok {
		return -1
	}
	i, e := strconv.Atoi(string(n))
	if e != nil {
		return -1
	}
	return i
}
func (o *response) chatEvent(m obj) bool {
	choices := array(m["choices"])
	if len(choices) == 0 {
		return m["usage"] != nil
	}
	if len(choices) != 1 {
		return false
	}
	c := object(choices[0])
	if index(c["index"]) != 0 {
		return false
	}
	if o.finished {
		// Some streams carry usage in a final empty choice before [DONE].
		delta, ok := c["delta"].(obj)
		return object(m["usage"]) != nil && c["finish_reason"] == nil && c["message"] == nil && ok && len(delta) == 0
	}
	if !o.started {
		o.started = true
		o.msg = obj{}
	}
	for k, v := range object(c["delta"]) {
		if v == nil {
			continue
		}
		switch k {
		case "role":
			if v != "assistant" {
				return false
			}
			o.msg[k] = v
		case "tool_calls":
			for _, a := range array(v) {
				tc := object(a)
				i := index(tc["index"])
				if i < 0 || i > len(o.calls) || i >= 4096 {
					return false
				}
				if i == len(o.calls) {
					o.calls = append(o.calls, obj{"function": obj{}})
				}
				dest := object(o.calls[i])
				for field, value := range tc {
					switch field {
					case "index":
						continue
					case "function":
						for fk, fv := range object(value) {
							if fk != "arguments" && fk != "name" || !o.append(strconv.Itoa(i)+fk, fv) {
								return false
							}
						}
					case "type":
						s, ok := value.(string)
						if !ok || s != "function" {
							return false
						}
						if dest[field] != nil {
							if dest[field] != s {
								return false
							}
							continue
						}
						dest[field] = s
					case "id", "extra_content":
						if dest[field] != nil {
							return false
						}
						dest[field] = value
					default:
						return false
					}
				}
			}
		case "extra_content":
			if o.msg[k] != nil {
				return false
			}
			o.msg[k] = v
		case "content", "reasoning_content", "refusal":
			if !o.append(k, v) {
				return false
			}
		default:
			return false
		}
	}
	if c["finish_reason"] == nil {
		return true
	}
	if c["finish_reason"] != "tool_calls" {
		o.noTools = true
		return false
	}
	for _, k := range []string{"content", "reasoning_content", "refusal"} {
		if p := o.parts[k]; p != nil {
			o.msg[k] = p.String()
		}
	}
	for i, v := range o.calls {
		f := object(object(v)["function"])
		for _, k := range []string{"name", "arguments"} {
			if p := o.parts[strconv.Itoa(i)+k]; p != nil {
				f[k] = p.String()
			}
		}
	}
	o.msg["tool_calls"] = o.calls
	o.finished = true
	return true
}

func (o *response) messageEvent(m obj) bool {
	switch m["type"] {
	case "ping":
		return true
	case "message_start":
		a := object(m["message"])
		if o.started || a["role"] != "assistant" || len(array(a["content"])) != 0 {
			return false
		}
		o.started = true
		return true
	case "message_delta":
		stop := object(m["delta"])["stop_reason"]
		o.noTools = stop != nil && stop != "tool_use"
		if !o.started || o.open != nil || o.finished || stop != "tool_use" {
			return false
		}
		o.finished = true
		return true
	case "message_stop":
		if !o.finished {
			return false
		}
		o.terminal = true
		o.msg = obj{"role": "assistant", "content": o.blocks}
		return true
	}
	if !o.started || o.finished || index(m["index"]) != len(o.blocks) || len(o.blocks) >= 4096 {
		return false
	}
	switch m["type"] {
	case "content_block_start":
		if o.open != nil {
			return false
		}
		o.open = object(m["content_block"])
		o.parts = nil
		return o.open != nil
	case "content_block_delta":
		d := object(m["delta"])
		var key string
		switch d["type"] {
		case "input_json_delta":
			if o.open["type"] != "tool_use" {
				return false
			}
			key = "partial_json"
		case "text_delta":
			if o.open["type"] != "text" {
				return false
			}
			key = "text"
		case "thinking_delta", "signature_delta":
			if o.open["type"] != "thinking" {
				return false
			}
			key = strings.TrimSuffix(str(d["type"]), "_delta")
		default:
			return false
		}
		return o.append(key, d[key])
	case "content_block_stop":
		if o.open == nil {
			return false
		}
		for k, v := range o.parts {
			if k == "partial_json" {
				if len(object(o.open["input"])) != 0 {
					return false
				}
				o.open["input"] = decode([]byte(v.String()))
			} else {
				o.open[k] = str(o.open[k]) + v.String()
			}
		}
		o.blocks = append(o.blocks, o.open)
		o.open = nil
		return true
	}
	return false
}
