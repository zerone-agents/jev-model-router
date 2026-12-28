package reuse

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"io"
	"maps"
	"slices"
	"strconv"
	"unicode/utf8"
)

type obj = map[string]any

func object(v any) obj  { m, _ := v.(obj); return m }
func array(v any) []any { a, _ := v.([]any); return a }
func str(v any) string  { s, _ := v.(string); return s }

// encoding/json replaces unpaired surrogate escapes with U+FFFD. Check the
// original escapes before decoding so a literal U+FFFD remains ordinary data.
// The decoder still validates JSON syntax, including all other escapes.
func validSurrogates(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		i++
		if i >= len(b) || b[i] != 'u' {
			continue
		}
		if i+5 > len(b) {
			return false
		}
		v, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if v < 0xd800 || v > 0xdfff {
			continue
		}
		if v >= 0xdc00 || i+7 > len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func decode(b []byte) any {
	if !utf8.Valid(b) || !validSurrogates(b) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	nodes := 0
	var read func(int) (any, bool)
	read = func(depth int) (any, bool) {
		nodes++
		if depth > 128 || nodes > 1<<18 {
			return nil, false
		}
		v, err := d.Token()
		if err != nil {
			return nil, false
		}
		switch v {
		case json.Delim('{'):
			m := obj{}
			for d.More() {
				k, e := d.Token()
				key, ok := k.(string)
				if !ok || e != nil {
					return nil, false
				}
				if _, dup := m[key]; dup {
					return nil, false
				}
				val, ok := read(depth + 1)
				if !ok {
					return nil, false
				}
				m[key] = val
			}
			end, e := d.Token()
			return m, e == nil && end == json.Delim('}')
		case json.Delim('['):
			var a []any
			for d.More() {
				val, ok := read(depth + 1)
				if !ok {
					return nil, false
				}
				a = append(a, val)
			}
			end, e := d.Token()
			return a, e == nil && end == json.Delim(']')
		}
		return v, true
	}
	v, ok := read(0)
	if _, err := d.Token(); !ok || err != io.EOF {
		return nil
	}
	return v
}
func encode(h hash.Hash, v any) {
	field := func(tag byte, n int) {
		var size [9]byte
		size[0] = tag
		binary.BigEndian.PutUint64(size[1:], uint64(n))
		h.Write(size[:])
	}
	switch x := v.(type) {
	case nil:
		field('n', 0)
	case bool:
		if x {
			field('t', 0)
		} else {
			field('f', 0)
		}
	case Digest:
		field('h', len(x))
		h.Write(x[:])
	case string:
		field('s', len(x))
		io.WriteString(h, x)
	case json.Number:
		field('d', len(x))
		io.WriteString(h, string(x))
	case obj:
		field('o', len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			encode(h, k)
			encode(h, x[k])
		}
	case []any:
		field('a', len(x))
		for _, item := range x {
			encode(h, item)
		}
	default:
		panic("unexpected internal fingerprint type")
	}
}
func digest(key Digest, domain string, values ...any) Digest {
	h := hmac.New(sha256.New, key[:])
	encode(h, "tool-reuse/v1/"+domain)
	for _, v := range values {
		encode(h, v)
	}
	var out Digest
	h.Sum(out[:0])
	return out
}

// A Scope binds the authenticated instance credential and its request limit.
type Scope struct {
	Cache *Cache
	key   Digest
	limit int64
}

func (c *Cache) Scope(principal Digest, limit int64) Scope {
	return Scope{c, digest(c.key, "inference", principal), limit}
}
func (c *Cache) Begin(inspect bool) *Turn { return c.Scope(Digest{}, 16<<20).Begin(inspect) }
func (s Scope) Begin(inspect bool) *Turn {
	if s.Cache == nil {
		return nil
	}
	return &Turn{scope: s, gen: s.Cache.Generation(), inspect: inspect}
}

type Turn struct {
	queryID                                      string
	output                                       response
	skip                                         string
	origin                                       *Decision
	scope                                        Scope
	gen                                          uint64
	inspect, native, responses, signed, eligible bool
	history                                      Digest
	key                                          Key
	report                                       Report
	remaining                                    int64
}

func (t *Turn) IsResponses() bool {
	return t != nil && t.responses
}

func (t *Turn) IsNativeMessages() bool {
	return t != nil && t.native
}

func (t *Turn) SkipPublish(reason string) {
	if t == nil {
		return
	}
	t.eligible = false
	if t.skip == "" {
		t.skip = reason
	}
}

func (t *Turn) Input(raw []byte, auto, native bool) {
	if t == nil {
		return
	}
	t.native = native
	t.report = Report{Status: "not_applicable", Reason: "new_input"}
	c := t.scope.Cache
	if !c.cfg.Enabled {
		t.report = Report{Status: "disabled"}
		return
	}
	if !auto {
		t.report.Reason = "explicit"
		return
	}
	t.remaining = t.scope.limit - int64(len(raw))
	root := object(decode(raw))
	ms := array(root["messages"])
	if len(ms) == 0 || t.remaining <= 0 {
		t.report = Report{Status: "miss", Reason: "unsupported_shape"}
		return
	}
	t.scope.key = digest(t.scope.key, "protocol", native)
	system, exists := root["system"]
	t.history = digest(t.scope.key, "system", exists, system)
	end, ids, reason := suffix(ms, native)
	for i, m := range ms {
		msg := object(m)
		if msg == nil {
			t.report = Report{Status: "miss", Reason: "unsupported_shape"}
			return
		}
		if msg["role"] == "assistant" {
			t.signed = t.signed || signed(msg, native)
			if !native {
				normalize(msg)
			}
		}
		t.history = digest(t.scope.key, "message", t.history, msg)
		if i+1 == end {
			t.key.Prefix = t.history
		}
	}
	t.eligible = c.stats.Available
	if reason == "mixed_input" || reason == "new_input" {
		t.report.Reason = reason
		return
	}
	if !t.eligible {
		reason = "unavailable"
	}
	t.report = Report{Status: "miss", Reason: reason}
	if reason == "" {
		t.key.Calls = t.calls(ids)
	}
}
func (t *Turn) calls(ids []string) Digest {
	slices.Sort(ids)
	a := make([]any, len(ids))
	for i, v := range ids {
		a[i] = v
	}
	return digest(t.scope.key, "ids", a)
}

func validResponsesOutput(val any) bool {
	switch v := val.(type) {
	case string:
		return true
	case []any:
		for _, elem := range v {
			block := object(elem)
			if block == nil {
				return false
			}
			typ := str(block["type"])
			switch typ {
			case "input_text", "output_text", "text":
				if _, ok := block["text"].(string); !ok {
					return false
				}
			default:
				return false
			}
		}
		return true
	default:
		return false
	}
}

// InputResponses tracks stateless Responses API tool continuations under an
// isolated protocol domain so it never collides with Chat or Messages caches.
func (t *Turn) InputResponses(raw []byte, auto bool) {
	if t == nil {
		return
	}
	t.responses = true
	t.report = Report{Status: "not_applicable", Reason: "new_input"}
	c := t.scope.Cache
	if !c.cfg.Enabled {
		t.report = Report{Status: "disabled"}
		return
	}
	if !auto {
		t.report.Reason = "explicit"
		return
	}
	t.remaining = t.scope.limit - int64(len(raw))
	root := object(decode(raw))
	if root == nil || t.remaining <= 0 {
		t.report = Report{Status: "miss", Reason: "unsupported_shape"}
		return
	}
	t.scope.key = digest(t.scope.key, "protocol", "responses")
	inst, exists := root["instructions"]
	t.history = digest(t.scope.key, "instructions", exists, inst)

	var items []any
	switch inp := root["input"].(type) {
	case string:
		items = []any{obj{"role": "user", "content": inp}}
	case []any:
		items = inp
	default:
		t.report = Report{Status: "miss", Reason: "unsupported_shape"}
		return
	}
	if len(items) == 0 {
		t.report = Report{Status: "miss", Reason: "unsupported_shape"}
		return
	}

	// Detect trailing function_call_output items strictly matched to immediately
	// preceding function_call items (unique 1:1 call_id pairing, output required).
	end := len(items)
	var outIDs []string
	seenOut := map[string]bool{}
	for end > 0 && object(items[end-1])["type"] == "function_call_output" {
		outItem := object(items[end-1])
		cid := str(outItem["call_id"])
		outVal, hasOutput := outItem["output"]
		if cid == "" || !hasOutput || !validResponsesOutput(outVal) || seenOut[cid] {
			t.report = Report{Status: "miss", Reason: "unsupported_shape"}
			return
		}
		seenOut[cid] = true
		outIDs = append(outIDs, cid)
		end--
	}
	reason := ""
	if len(outIDs) == 0 {
		reason = "new_input"
	} else {
		callEnd := end
		var wantIDs []string
		seenWant := map[string]bool{}
		for callEnd > 0 && object(items[callEnd-1])["type"] == "function_call" {
			cid := str(object(items[callEnd-1])["call_id"])
			if cid == "" || seenWant[cid] {
				t.report = Report{Status: "miss", Reason: "unsupported_shape"}
				return
			}
			seenWant[cid] = true
			wantIDs = append(wantIDs, cid)
			callEnd--
		}
		slices.Sort(outIDs)
		slices.Sort(wantIDs)
		if len(wantIDs) == 0 || !slices.Equal(wantIDs, outIDs) {
			reason = "incomplete_results"
		}
	}

	for i, it := range items {
		item := object(it)
		if item == nil {
			t.report = Report{Status: "miss", Reason: "unsupported_shape"}
			return
		}
		t.history = digest(t.scope.key, "item", t.history, item)
		if i+1 == end {
			t.key.Prefix = t.history
		}
	}
	t.eligible = c.stats.Available
	if reason == "new_input" {
		t.report.Reason = reason
		return
	}
	if !t.eligible {
		reason = "unavailable"
	}
	t.report = Report{Status: "miss", Reason: reason}
	if reason == "" {
		t.key.Calls = t.calls(outIDs)
	}
}

func (t *Turn) publish(msg obj, d Decision) string {
	if !t.eligible || t.inspect {
		return ""
	}
	if t.responses {
		items := array(msg["output"])
		var ids []string
		seen := map[string]bool{}
		h := t.history
		for _, it := range items {
			item := object(it)
			if item == nil {
				return "invalid_tool_calls"
			}
			h = digest(t.scope.key, "item", h, item)
			if item["type"] == "function_call" {
				cid := str(item["call_id"])
				if cid == "" || seen[cid] {
					return "invalid_tool_calls"
				}
				seen[cid] = true
				ids = append(ids, cid)
			}
		}
		if len(ids) == 0 {
			return "invalid_tool_calls"
		}
		k := Key{Calls: t.calls(ids), Prefix: h}
		return t.scope.Cache.Publish(t.gen, k, d)
	}
	ids := callIDs(msg, t.native)
	if len(ids) == 0 {
		return "invalid_tool_calls"
	}
	if !t.native {
		normalize(msg)
	}
	k := Key{Calls: t.calls(ids), Prefix: digest(t.scope.key, "message", t.history, msg)}
	return t.scope.Cache.Publish(t.gen, k, d)
}
func (t *Turn) Lookup(retry bool) (Lookup, *Report) {
	if t == nil {
		return Lookup{}, nil
	}
	if retry {
		return Lookup{}, &Report{Status: "not_applicable", Reason: "fallback"}
	}
	r := t.report
	if r.Status != "miss" || r.Reason != "" {
		return Lookup{}, &r
	}
	l := t.scope.Cache.Lookup(t.gen, t.key)
	if l.Reason == "" {
		t.queryID = l.QueryID
	} else {
		t.queryID = ""
	}
	if t.signed && l.rev != 0 {
		if t.origin != nil && (t.origin.Model != l.Model || t.origin.Target != l.Target) {
			t.origin = &Decision{}
		} else {
			d := l.Decision
			t.origin = &d
		}
	}
	r.Reason = l.Reason
	return l, &r
}

// QueryID links records only when an exact live continuation has one origin.
func (t *Turn) QueryID(requestID string) string {
	if t != nil && t.queryID != "" {
		return t.queryID
	}
	return requestID
}
func (t *Turn) Hit(l Lookup, saved bool) *Report {
	if !t.scope.Cache.Commit(l, !t.inspect) {
		return nil
	}
	now := t.scope.Cache.now()
	age := now.Sub(l.published).Milliseconds()
	r := &Report{Status: "hit", Age: &age, Saved: saved}
	if t.inspect {
		ms := max(int64(0), l.until.Sub(now).Milliseconds())
		r.Remaining = &ms
	}
	return r
}
func (t *Turn) Count(r *Report) {
	if t != nil && !t.inspect {
		t.scope.Cache.Count(r)
	}
}

// Origin survives invalidation and retry independently of the cache.
func (t *Turn) Allows(model, target string) bool {
	return t == nil || t.origin == nil || target != "" && t.origin.Model == model && t.origin.Target == target
}
func (t *Turn) Conflict() bool { return t != nil && t.origin != nil && t.origin.Target == "" }
