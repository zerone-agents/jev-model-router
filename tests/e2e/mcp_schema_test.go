package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestMCPToolSchema(t *testing.T) {
	for _, protocol := range []string{"openai", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			i := newInstance(t)
			i.upstream.Close()
			wires := make(chan []map[string]any, 8)
			i.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Tools []map[string]any }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				wires <- body.Tools
				w.Header().Set("Content-Type", "application/json")
				if protocol == "anthropic" {
					fmt.Fprint(w, `{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
				} else {
					fmt.Fprint(w, `{"id":"c","object":"chat.completion","created":1,"model":"test","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
				}
			}))
			i.put("providers.put", map[string]any{"id": "p", "base_url": i.upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY", "protocol": protocol})
			i.put("models.put", model("test", true))
			var tools []any
			schema := map[string]any{"type": "object", "$schema": "https://json-schema.org/draft/2020-12/schema", "properties": map[string]any{"title": map[string]any{"type": "string", "pattern": "^[a-z]+$"}}, "required": []any{"title"}, "additionalProperties": false}
			names := []string{}
			for _, op := range []string{"open", "navigate", "snapshot", "end"} {
				name := "mcp__ego-browser-mcp__browser." + op
				names = append(names, name)
				tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": name, "description": "Browser tool", "parameters": schema}})
			}
			q := map[string]any{"model": "auto", "messages": []any{
				map[string]any{"role": "user", "content": "Load browser tools"},
				map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "FindTool", "arguments": `{"query":"select:` + strings.Join(names, ",") + `"}`}}}},
				map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "Loaded tools"},
			}}
			for _, n := range []int{1, 4} {
				q["tools"] = tools[:n]
				if r := i.call("route.inspect", q, 0, ""); !r.OK {
					t.Fatalf("inspect: %+v", r.Error)
				}
				status, b := i.request("POST", "/v1/chat/completions", "inference-secret", string(mustJSON(q)))
				if status != 200 {
					t.Fatalf("chat: %d %s", status, b)
				}
				got := <-wires
				if len(got) != n {
					t.Fatalf("got %d tools, want %d", len(got), n)
				}
				for j, tool := range got {
					name, params := tool["name"], tool["input_schema"]
					if protocol == "openai" {
						fn := tool["function"].(map[string]any)
						name, params = fn["name"], fn["parameters"]
					}
					if name != names[j] || !reflect.DeepEqual(params, schema) {
						t.Fatalf("changed tool %d: %v", j, tool)
					}
				}
			}
			q["tools"] = tools[:1]
			for _, keyword := range []string{"const", "maximum", "default", "additionalProperties", "oneOf"} {
				t.Run(keyword, func(t *testing.T) {
					const large = json.Number("9007199254740993")
					property := map[string]any{"type": "integer"}
					params := map[string]any{"$schema": schema["$schema"], "type": "object", "properties": map[string]any{"value": property}}
					switch keyword {
					case "additionalProperties":
						params[keyword] = map[string]any{"maximum": large}
					case "oneOf":
						property[keyword] = []any{map[string]any{"const": large}}
					default:
						property[keyword] = large
					}
					fn := tools[0].(map[string]any)["function"].(map[string]any)
					fn["parameters"] = params
					defer func() { fn["parameters"] = schema }()
					r := i.call("route.inspect", q, 0, "")
					if r.OK || r.Error == nil || r.Error.Code != "no_candidates" {
						t.Errorf("lossy schema admitted by inspect: %+v", r.Error)
					}
					status, _ := i.request("POST", "/v1/chat/completions", "inference-secret", string(mustJSON(q)))
					if status != 422 || len(wires) > 0 {
						t.Fatalf("lossy chat: status %d, upstream calls %d", status, len(wires))
					}
				})
			}
			// Unrepresentable validation constraints must still block generation.
			schema["not"] = map[string]any{"const": "sensitive-fixture"}
			r := i.call("route.inspect", q, 0, "")
			if r.OK || r.Error == nil || r.Error.Code != "no_candidates" {
				t.Fatal("lossy conversion admitted")
			}
			details := r.Error.CandidateExclusions
			if len(details) != 1 || details[0].ModelID != "test" || details[0].Reason != "adapter_incompatible" || details[0].Field != "tools" {
				t.Fatalf("inspect exclusions: %+v", details)
			}
			status, b := i.request("POST", "/v1/chat/completions", "inference-secret", string(mustJSON(q)))
			if status != 422 || strings.Contains(string(b), "sensitive-fixture") || !strings.Contains(string(b), `"candidate_exclusions"`) || len(wires) > 0 {
				t.Fatalf("unsafe or missing diagnostic: %d %s", status, b)
			}
			records := i.call("records.list", map[string]any{}, 0, "")
			if !records.OK || !strings.Contains(string(records.Data), string(mustJSON(details))) || strings.Contains(string(records.Data), "sensitive-fixture") {
				t.Fatalf("record exclusions missing or unsafe: %s", records.Data)
			}
		})
	}
}
