package reuse

import (
	"slices"
	"strings"
)

func signed(msg obj, native bool) bool {
	if native {
		for _, b := range array(msg["content"]) {
			m := object(b)
			if m["signature"] != nil || m["type"] == "redacted_thinking" {
				return true
			}
		}
		return false
	}
	if msg["extra_content"] != nil {
		return true
	}
	for _, v := range array(msg["tool_calls"]) {
		if object(v)["extra_content"] != nil {
			return true
		}
	}
	return false
}

func normalize(msg obj) {
	calls := array(msg["tool_calls"])
	if len(calls) == 0 {
		return
	}
	if msg["content"] == nil || msg["content"] == "" {
		delete(msg, "content")
	}
	// Only the private fingerprint tree is changed. Object hashing sorts keys
	// and preserves number lexemes, array order and exact string values.
	for _, call := range calls {
		f := object(object(call)["function"])
		if args := object(decode([]byte(str(f["arguments"])))); args != nil {
			f["arguments"] = args
		}
	}
}

func callIDs(msg obj, native bool) []string {
	if msg["role"] != "assistant" {
		return nil
	}
	blocks := array(msg["tool_calls"])
	if native {
		blocks = array(msg["content"])
	}
	var ids []string
	for _, v := range blocks {
		m := object(v)
		if native {
			switch m["type"] {
			case "text", "thinking", "redacted_thinking":
				continue
			case "tool_use":
				if str(m["name"]) == "" || object(m["input"]) == nil {
					return nil
				}
			default:
				return nil
			}
		} else {
			f := object(m["function"])
			if m["type"] != "function" || str(f["name"]) == "" || object(decode([]byte(str(f["arguments"])))) == nil {
				return nil
			}
		}
		id := str(m["id"])
		if strings.TrimSpace(id) == "" {
			return nil
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(slices.Compact(ids)) != len(ids) {
		return nil
	}
	return ids
}

// suffix only removes a direct, complete client result exchange. Its contents
// remain part of history for the next publication.
func suffix(ms []any, native bool) (int, []string, string) {
	n := len(ms)
	last := object(ms[n-1])
	var ids []string
	if native {
		if last["role"] != "user" {
			return 0, nil, "new_input"
		}
		items := array(last["content"])
		for _, item := range items {
			b := object(item)
			if b["type"] == "tool_result" {
				ids = append(ids, str(b["tool_use_id"]))
			}
		}
		if len(ids) == 0 {
			return 0, nil, "new_input"
		}
		if len(ids) != len(items) {
			return 0, nil, "mixed_input"
		}
		n--
	} else {
		for n > 0 && object(ms[n-1])["role"] == "tool" {
			ids = append(ids, str(object(ms[n-1])["tool_call_id"]))
			n--
		}
		if len(ids) == 0 {
			if n > 1 && object(ms[n-2])["role"] == "tool" {
				return 0, nil, "mixed_input"
			}
			return 0, nil, "new_input"
		}
	}
	if n == 0 {
		return 0, nil, "incomplete_results"
	}
	want := callIDs(object(ms[n-1]), native)
	if len(want) == 0 {
		return 0, nil, "unsupported_shape"
	}
	slices.Sort(ids)
	if !slices.Equal(want, ids) {
		return 0, nil, "incomplete_results"
	}
	return n, ids, ""
}
