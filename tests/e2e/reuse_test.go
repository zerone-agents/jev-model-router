package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type wire = map[string]any
type loopCounters struct {
	selects, privacy, generations atomic.Int32
	restricted                    atomic.Bool
}

func toolReply(w http.ResponseWriter, anthropic, stream bool, id string) {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if anthropic {
		if !stream {
			fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[{"type":"tool_use","id":%q,"name":"read","input":{"x":1}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`, id)
			return
		}
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
			fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":"read","input":{}}}`, id),
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":1}}`,
			`{"type":"message_stop"}`} {
			var ev struct{ Type string }
			json.Unmarshal([]byte(event), &ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, event)
		}
		return
	}
	if stream {
		fmt.Fprintf(w, `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"read","arguments":"{\"x\":1}"}}]},"finish_reason":null}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`, id)
		return
	}
	fmt.Fprintf(w, `{"id":"c","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"read","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}`, id)
}

func toolFixture(t *testing.T, anthropic, enabled, privacy bool) (*instance, *loopCounters) {
	t.Helper()
	i := newInstance(t)
	if !enabled {
		i.server.Close()
		i.close()
		i.cfg.Reuse.Enabled = false
		i.start()
	}
	ctr := new(loopCounters)
	i.upstream.Close()
	i.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b wire
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path == "/v1/systemone" {
			q, _ := b["questions"].(wire)
			if q["privacy"] != nil {
				ctr.privacy.Add(1)
				if ctr.restricted.Load() {
					if !strings.Contains(string(mustJSON(b)), "private-result") {
						t.Error("classifier did not see new result")
					}
					fmt.Fprint(w, `{"answers":{"privacy":{"type":"choice","choice":"sensitive"}},"usage":{"input_tokens":3,"output_tokens":1}}`)
					return
				}
				fmt.Fprint(w, `{"answers":{"privacy":{"type":"choice","choice":"non_sensitive"}},"usage":{"input_tokens":3,"output_tokens":1}}`)
				return
			}
			if q["model"] == nil || q["effort"] == nil {
				t.Error("missing selection question")
			}
			ctr.selects.Add(1)
			fmt.Fprint(w, `{"answers":{"model":{"type":"choice","choice":"m0"},"effort":{"type":"choice","choice":"high"}},"usage":{"input_tokens":7,"output_tokens":1}}`)
			return
		}
		effort := b["reasoning_effort"]
		if anthropic {
			config, _ := b["output_config"].(wire)
			effort = config["effort"]
		}
		if effort != "high" {
			t.Errorf("unexpected effort %v", effort)
		}
		n := ctr.generations.Add(1)
		toolReply(w, anthropic, b["stream"] == true, fmt.Sprintf("call_%d", n))
	}))
	protocol := "openai"
	if anthropic {
		protocol = "anthropic"
	}
	i.put("providers.put", wire{"id": "p", "base_url": i.upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY", "protocol": protocol})
	i.put("decision.put", wire{"base_url": i.upstream.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY", "location": "local"})
	for _, id := range []string{"a", "b"} {
		m := model(id, true)
		m["capabilities"].(wire)["reasoning"] = []wire{{"reasoning_effort": "low"}, {"reasoning_effort": "high"}}
		if anthropic {
			m["upstream_name"] = "claude-test"
		}
		i.put("models.put", m)
	}
	if privacy {
		i.put("privacy.put", wire{"enabled": true})
	}
	return i, ctr
}
func toolInput(native bool) wire {
	b := wire{"model": "auto", "messages": []wire{{"role": "user", "content": "read"}}}
	if native {
		b["max_tokens"] = 2048
	}
	return b
}
func appendTurn(b wire, native bool, id string) {
	a := wire{"role": "assistant"}
	result := wire{"role": "tool", "tool_call_id": id, "content": "ok"}
	if native {
		a["content"] = []wire{{"type": "tool_use", "name": "read", "id": id, "input": wire{"x": 1}}}
		result = wire{"role": "user", "content": []wire{{"type": "tool_result", "tool_use_id": id, "content": "ok"}}}
	} else {
		a["tool_calls"] = []wire{{"type": "function", "id": id, "function": wire{"name": "read", "arguments": `{"x":1}`}}}
	}
	b["messages"] = append(b["messages"].([]wire), a, result)
}
func sendTool(t *testing.T, i *instance, b wire, native bool) string {
	t.Helper()
	path := "/v1/chat/completions"
	if native {
		path = "/v1/messages"
	}
	req, _ := http.NewRequest("POST", i.server.URL+path, strings.NewReader(string(mustJSON(b))))
	req.Header.Set("Content-Type", "application/json")
	if native {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if native && len(b["messages"].([]wire))%4 == 3 {
		req.Header.Set("x-api-key", "inference-secret")
	} else {
		req.Header.Set("Authorization", "Bearer inference-secret")
	}
	resp, err := i.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || !strings.Contains(string(data), "call_") {
		t.Fatalf("response %d %s %v", resp.StatusCode, data, err)
	}
	return resp.Header.Get("X-Request-ID")
}
func reuseStats(t *testing.T, i *instance) reuse.Stats {
	t.Helper()
	var data struct{ Reuse reuse.Stats }
	if json.Unmarshal(i.call("status.get", wire{}, 0, "").Data, &data) != nil {
		t.Fatal("missing status")
	}
	return data.Reuse
}
func TestToolLoopTraffic(t *testing.T) {
	for _, protocol := range []string{"chat", "messages", "translated"} {
		for _, enabled := range []bool{false, true} {
			for _, privacy := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/enabled=%t/privacy=%t/stream=%t", protocol, enabled, privacy, stream), func(t *testing.T) {
						native := protocol != "chat"
						i, c := toolFixture(t, protocol == "messages", enabled, privacy)
						b := toolInput(native)
						b["stream"] = stream
						var id string
						for n := 1; n <= 10; n++ {
							id = sendTool(t, i, b, native)
							appendTurn(b, native, fmt.Sprintf("call_%d", n))
						}
						var hits, classified int32
						if enabled {
							hits = 9
						}
						if privacy {
							classified = 10
						}
						stats := reuseStats(t, i)
						if c.selects.Load() != 10-hits || c.privacy.Load() != classified || c.generations.Load() != 10 || stats.Hits != uint64(hits) || stats.Saved != stats.Hits {
							t.Fatalf("selection=%d classification=%d generations=%d stats=%+v", c.selects.Load(), c.privacy.Load(), c.generations.Load(), stats)
						}
						rec := readTurn(t, i, id)
						if rec.Reuse == nil || len(rec.Attempts) != 1 || rec.Attempts[0].Reuse == nil || rec.EffectiveEffort != "high" || rec.DecisionUsage == nil || int32(rec.DecisionUsage.Invocations) != (10-hits)/10+classified/10 || enabled && (rec.Path != "tool_continuation_reuse" || !rec.Reuse.Saved) {
							t.Fatalf("unexpected record %s", mustJSON(rec))
						}
					})
				}
			}
		}
	}
}
func readTurn(t *testing.T, i *instance, id string) routing.Record {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		var page struct{ Records []routing.Record }
		if json.Unmarshal(i.call("records.list", wire{}, 0, "").Data, &page) != nil {
			t.Fatal("missing records")
		}
		for _, r := range page.Records {
			if r.RequestID == id {
				return r
			}
		}
		time.Sleep(time.Millisecond * 10)
	}
	t.Fatalf("record %s missing", id)
	return routing.Record{}
}
func TestReuseCLI(t *testing.T) {
	i, c := toolFixture(t, false, true, false)
	b := toolInput(false)
	sendTool(t, i, b, false)
	appendTurn(b, false, "call_1")
	version := i.version()
	before := reuseStats(t, i)
	inspect := i.call("route.inspect", b, 0, "")
	if !strings.Contains(string(inspect.Data), "remaining_ttl_ms") || reuseStats(t, i) != before || c.selects.Load() != 1 {
		t.Fatalf("inspect %s %+v %+v", inspect.Data, inspect.Error, before)
	}
	b["stream"] = true
	sendTool(t, i, b, false)
	if code, _ := i.request("POST", "/admin/v1/call/reuse.clear", "inference-secret", `{"input":{}}`); code != 403 {
		t.Fatal(code)
	}
	result := i.call("reuse.clear", wire{}, 0, "")
	if !result.OK || !strings.Contains(string(result.Data), `"removed":2`) || i.version() != version {
		t.Fatalf("%s %+v", result.Data, result.Error)
	}
	sendTool(t, i, b, false)
	stats := reuseStats(t, i)
	if stats.Hits != 1 || stats.Misses != 1 || c.selects.Load() != 2 {
		t.Fatalf("%+v", stats)
	}
}

func TestReuseFallbackBranches(t *testing.T) {
	i := newInstance(t)
	var selections, generations atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b wire
		if e := json.NewDecoder(r.Body).Decode(&b); e != nil {
			t.Error(e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/systemone" {
			effort := "high"
			if selections.Add(1) > 1 {
				effort = "low"
			}
			fmt.Fprintf(w, `{"answers":{"model":{"type":"choice","choice":"m0"},"effort":{"type":"choice","choice":%q}},"usage":{"input_tokens":1,"output_tokens":1}}`, effort)
			return
		}
		n := generations.Add(1)
		if n == 2 {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":{"message":"busy"}}`)
			return
		}
		if n == 3 || n == 4 {
			if b["model"] != "b" || b["reasoning_effort"] != "low" {
				t.Error("fallback child lost target or effort")
			}
		} else if b["model"] != "a" || b["reasoning_effort"] != "high" {
			t.Error("sibling lost first target")
		}
		toolReply(w, false, false, fmt.Sprintf("call_%d", n))
	}))
	defer up.Close()
	i.put("providers.put", wire{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	i.put("decision.put", wire{"base_url": up.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY"})
	for _, id := range []string{"a", "b", "c"} {
		m := model(id, true)
		m["upstream_name"] = id
		m["capabilities"].(wire)["reasoning"] = []wire{{"reasoning_effort": "low"}, {"reasoning_effort": "high"}}
		i.put("models.put", m)
	}
	b := toolInput(false)
	sendTool(t, i, b, false)
	appendTurn(b, false, "call_1")
	rec := readTurn(t, i, sendTool(t, i, b, false))
	if len(rec.Attempts) != 2 || rec.Reuse == nil || rec.Reuse.Status != "hit" || rec.Path != "jev_choice" || rec.ModelID != "b" || rec.Attempts[1].Reuse.Reason != "fallback" || rec.Attempts[0].DecisionUsage.Invocations != 0 || rec.DecisionUsage.Invocations != 1 {
		t.Fatal(string(mustJSON(rec)))
	}
	if rec.Reuse.Publication != "published" || rec.Attempts[0].Reuse.Publication != "" || rec.Attempts[1].Reuse.Publication != "published" {
		t.Fatalf("unexpected fallback publication: %s", mustJSON(rec))
	}
	appendTurn(b, false, "call_3")
	sendTool(t, i, b, false)
	sibling := toolInput(false)
	appendTurn(sibling, false, "call_1")
	sibling["messages"].([]wire)[2]["content"] = "different result"
	sibling["tools"] = []wire{{"type": "function", "function": wire{"name": "dynamic", "parameters": wire{"type": "object", "properties": wire{"x": wire{"type": "integer"}}}}}}
	sendTool(t, i, sibling, false)
	if selections.Load() != 2 || generations.Load() != 5 || reuseStats(t, i).Hits != 3 {
		t.Fatal(reuseStats(t, i))
	}
}
func TestReuseVersionAndCredential(t *testing.T) {
	i, c := toolFixture(t, false, true, false)
	b := toolInput(false)
	sendTool(t, i, b, false)
	appendTurn(b, false, "call_1")
	t.Setenv("TEST_PROVIDER_KEY", "rotated")
	if r := readTurn(t, i, sendTool(t, i, b, false)); r.Reuse.Reason != "target_changed" {
		t.Fatal(r.Reuse)
	}
	i.put("prompt.put", wire{"text": "Choose carefully."})
	if r := readTurn(t, i, sendTool(t, i, b, false)); r.Reuse.Reason != "config_changed" {
		t.Fatal(r.Reuse)
	}
	if c.selects.Load() != 3 || reuseStats(t, i).Invalidations != 2 {
		t.Fatal(reuseStats(t, i))
	}
}

// Act at the transport boundary, after generation but before publication.
type terminalWriter struct {
	*httptest.ResponseRecorder
	finish func() error
	done   bool
}

func (w *terminalWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("[DONE]")) || bytes.Contains(p, []byte("event: message_stop")) || w.Header().Get("Content-Type") == "application/json" {
		w.done = true
		if err := w.finish(); err != nil {
			return 0, err
		}
	}
	return w.ResponseRecorder.Write(p)
}
func TestTerminalPublication(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, action := range []string{"cancel", "clear", "write_error", "success"} {
				t.Run(fmt.Sprintf("native=%v/stream=%v/%s", native, stream, action), func(t *testing.T) {
					i, _ := toolFixture(t, native, true, false)
					b := toolInput(native)
					b["stream"] = stream
					path := "/v1/chat/completions"
					if native {
						path = "/v1/messages"
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					req := httptest.NewRequestWithContext(ctx, "POST", path, bytes.NewReader(mustJSON(b)))
					req.Header.Set("Authorization", "Bearer inference-secret")
					req.Header.Set("Content-Type", "application/json")
					if native {
						req.Header.Set("anthropic-version", "2023-06-01")
					}
					w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), finish: func() error {
						switch action {
						case "clear":
							if !i.call("reuse.clear", wire{}, 0, "").OK {
								t.Error("clear failed")
							}
						case "cancel":
							cancel()
						case "write_error":
							return io.ErrClosedPipe
						}
						return nil
					}}
					i.server.Config.Handler.ServeHTTP(w, req)
					if !w.done || (reuseStats(t, i).Entries == 1) != (action == "success") {
						t.Fatalf("terminal=%v stats=%+v output=%.160s", w.done, reuseStats(t, i), w.Body.String())
					}
				})
			}
		}
	}
}

func TestConflictingPublicationsThroughCLI(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint("late=", late), func(t *testing.T) {
			i := newInstance(t)
			var generations atomic.Int32
			first, release := make(chan struct{}), make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b wire
				if e := json.NewDecoder(r.Body).Decode(&b); e != nil {
					t.Error(e)
					return
				}
				if generations.Add(1) == 1 {
					close(first)
					if late {
						select {
						case <-release:
						case <-time.After(10 * time.Second):
							t.Error("release timeout")
							return
						case <-r.Context().Done():
							return
						}
					}
				}
				toolReply(w, false, false, "call_same")
			}))
			defer up.Close()
			i.put("providers.put", wire{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
			i.put("decision.put", wire{"base_url": i.upstream.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY"})
			for _, id := range []string{"a", "b", "c"} {
				i.put("models.put", model(id, true))
			}
			b := toolInput(false)
			done := make(chan int, 1)
			body := string(mustJSON(b))
			go func() { code, _ := i.request("POST", "/v1/chat/completions", "inference-secret", body); done <- code }()
			select {
			case <-first:
			case <-time.After(3 * time.Second):
				t.Fatal("no generation")
			}
			if !late && <-done != 200 {
				t.Fatal("old request failed")
			}
			i.put("models.put", model("a", false))
			sendTool(t, i, b, false)
			close(release)
			if late && <-done != 200 {
				t.Fatal("delayed request failed")
			}
			appendTurn(b, false, "call_same")
			inspect := i.call("route.inspect", b, 0, "")
			if !strings.Contains(string(inspect.Data), `"reason":"ambiguous"`) {
				t.Fatalf("%s", inspect.Data)
			}
			rec := readTurn(t, i, sendTool(t, i, b, false))
			if rec.Reuse.Reason != "ambiguous" || rec.Reuse.Saved || rec.DecisionUsage.Invocations != 1 || i.calls.Load() != 4 || reuseStats(t, i).Misses != 1 {
				t.Fatal(rec.Reuse, i.calls.Load())
			}
		})
	}
}

func TestPrivacyReclassifiesToolResults(t *testing.T) {
	i, c := toolFixture(t, false, true, true)
	b := toolInput(false)
	sendTool(t, i, b, false)
	appendTurn(b, false, "call_1")
	b["messages"].([]wire)[2]["content"] = "private-result"
	c.restricted.Store(true)
	code, out := i.request("POST", "/v1/chat/completions", "inference-secret", string(mustJSON(b)))
	if code != 422 || !strings.Contains(string(out), "no_candidates") || c.generations.Load() != 1 || c.privacy.Load() != 2 || reuseStats(t, i).Invalidations != 1 {
		t.Fatalf("%d %s %+v", code, out, reuseStats(t, i))
	}
	c.restricted.Store(false)
	b["messages"].([]wire)[2]["content"] = "public-result"
	sendTool(t, i, b, false)
	if c.privacy.Load() != 3 || c.selects.Load() != 1 || reuseStats(t, i).Hits != 1 {
		t.Fatal(reuseStats(t, i))
	}
}

func TestQueryGroupsThroughCLI(t *testing.T) {
	i, _ := toolFixture(t, false, true, false)
	b := toolInput(false)
	first := sendTool(t, i, b, false)
	appendTurn(b, false, "call_1")
	second := sendTool(t, i, b, false)
	independent := sendTool(t, i, toolInput(false), false)
	readTurn(t, i, independent)
	var page struct {
		Total   int
		Records []routing.Record
	}
	load := func(input wire) {
		r := i.call("records.list", input, 0, "")
		if !r.OK || json.Unmarshal(r.Data, &page) != nil {
			t.Fatalf("%s %+v", r.Data, r.Error)
		}
	}
	load(wire{"group_by": "query"})
	if page.Total != 2 || page.Records[0].QueryID != independent || page.Records[1].QueryID != first || page.Records[1].TurnCount != 2 {
		t.Fatal(page)
	}
	load(wire{"query_id": first})
	if page.Total != 2 || page.Records[0].RequestID != first || page.Records[1].RequestID != second {
		t.Fatal(page)
	}
	if i.call("records.list", wire{"group_by": "query", "query_id": first}, 0, "").OK {
		t.Fatal("conflicting modes accepted")
	}
}

func TestSDKPublicationThroughCLI(t *testing.T) {
	i, c := toolFixture(t, false, true, false)
	b := toolInput(false)
	b["stream"] = true
	first := sendTool(t, i, b, false)
	appendTurn(b, false, "call_1")
	b["messages"].([]wire)[2]["content"] = "prior output �"
	second := sendTool(t, i, b, false)
	appendTurn(b, false, "call_2")
	third := sendTool(t, i, b, false)
	for _, id := range []string{first, second, third} {
		r := readTurn(t, i, id)
		if r.QueryID != first || r.Reuse == nil || r.Reuse.Publication != "published" || len(r.Attempts) != 1 || r.Attempts[0].Reuse == nil || r.Attempts[0].Reuse.Publication != "published" {
			t.Fatalf("missing publication for %s: %+v", id, r.Reuse)
		}
	}
	if c.selects.Load() != 1 || reuseStats(t, i).Hits != 2 {
		t.Fatal("lost continuation")
	}
}

func repeatedToolTypeSSE(id, repeatedType string) string {
	first := fmt.Sprintf(`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"read","arguments":"{\"x\":"}}]},"finish_reason":null}]}

`, id)
	second := fmt.Sprintf(`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":%q,"function":{"arguments":"1}"}}]},"finish_reason":null}]}

`, repeatedType)
	third := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

`
	return first + second + third + "data: [DONE]\n\n"
}

func sseChoices(t *testing.T, body string) []string {
	t.Helper()
	var choices []string
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var frame wire
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &frame); err != nil {
			t.Fatalf("invalid SSE frame %q: %v", line, err)
		}
		choices = append(choices, string(mustJSON(frame["choices"])))
	}
	return choices
}

func assertToolSSE(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, "data: [DONE]") {
		t.Fatalf("missing terminal SSE frame: %s", got)
	}
	g, w := sseChoices(t, got), sseChoices(t, want)
	if len(g) != len(w) {
		t.Fatalf("SSE frame count = %d, want %d: %s", len(g), len(w), got)
	}
	for i := range w {
		if g[i] != w[i] {
			t.Fatalf("SSE frame %d changed:\n got: %s\nwant: %s", i, g[i], w[i])
		}
	}
}

func TestRepeatedStreamedToolTypePublicationAndReuse(t *testing.T) {
	for _, tc := range []struct {
		name, repeatedType, publication string
		reuse                           bool
	}{
		{name: "repeated-function", repeatedType: "function", publication: "published", reuse: true},
		{name: "conflicting-type", repeatedType: "tool", publication: "unsupported_output", reuse: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := newInstance(t)
			ctr := new(loopCounters)
			var mu sync.Mutex
			var models []string
			i.upstream.Close()
			i.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b wire
				if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path == "/v1/systemone" {
					q, _ := b["questions"].(wire)
					if q["privacy"] != nil {
						fmt.Fprint(w, `{"answers":{"privacy":{"type":"choice","choice":"non_sensitive"}},"usage":{"input_tokens":1,"output_tokens":1}}`)
						return
					}
					if q["model"] == nil || q["effort"] == nil {
						t.Error("missing selection question")
					}
					ctr.selects.Add(1)
					fmt.Fprint(w, `{"answers":{"model":{"type":"choice","choice":"m0"},"effort":{"type":"choice","choice":"high"}},"usage":{"input_tokens":1,"output_tokens":1}}`)
					return
				}
				if b["reasoning_effort"] != "high" {
					t.Errorf("unexpected effort %v", b["reasoning_effort"])
				}
				modelName, _ := b["model"].(string)
				mu.Lock()
				models = append(models, modelName)
				mu.Unlock()
				n := ctr.generations.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, repeatedToolTypeSSE(fmt.Sprintf("call_%d", n), tc.repeatedType))
			}))
			i.put("providers.put", wire{"id": "p", "base_url": i.upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
			i.put("decision.put", wire{"base_url": i.upstream.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY", "location": "local"})
			for _, id := range []string{"a", "b"} {
				m := model(id, true)
				m["upstream_name"] = "model-" + id
				m["capabilities"].(wire)["reasoning"] = []wire{{"reasoning_effort": "low"}, {"reasoning_effort": "high"}}
				i.put("models.put", m)
			}
			send := func(body wire) (string, string) {
				t.Helper()
				req, _ := http.NewRequest("POST", i.server.URL+"/v1/chat/completions", strings.NewReader(string(mustJSON(body))))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer inference-secret")
				resp, err := i.server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != 200 {
					t.Fatalf("response %d %s %v", resp.StatusCode, data, err)
				}
				return resp.Header.Get("X-Request-ID"), string(data)
			}

			b := toolInput(false)
			b["stream"] = true
			firstID, firstBody := send(b)
			assertToolSSE(t, firstBody, repeatedToolTypeSSE("call_1", tc.repeatedType))
			first := readTurn(t, i, firstID)
			if first.Reuse == nil || first.Reuse.Publication != tc.publication || len(first.Attempts) != 1 || first.Attempts[0].Reuse == nil || first.Attempts[0].Reuse.Publication != tc.publication {
				t.Fatalf("first publication = %s, want %s", mustJSON(first), tc.publication)
			}
			if first.EffectiveEffort != "high" || first.ModelID == "" || ctr.selects.Load() != 1 || ctr.generations.Load() != 1 {
				t.Fatalf("first record = %s, selects=%d generations=%d", mustJSON(first), ctr.selects.Load(), ctr.generations.Load())
			}

			appendTurn(b, false, "call_1")
			secondID, secondBody := send(b)
			assertToolSSE(t, secondBody, repeatedToolTypeSSE("call_2", tc.repeatedType))
			second := readTurn(t, i, secondID)
			if tc.reuse {
				if second.ModelID != first.ModelID || second.EffectiveEffort != "high" || second.Path != "tool_continuation_reuse" {
					t.Fatalf("continuation lost model or effort: first=%s second=%s", mustJSON(first), mustJSON(second))
				}
				if second.Reuse == nil || second.Reuse.Status != "hit" || !second.Reuse.Saved || second.Reuse.Publication != "published" {
					t.Fatalf("second reuse = %s", mustJSON(second.Reuse))
				}
				if len(second.Attempts) != 1 || second.Attempts[0].Reuse == nil || second.Attempts[0].Reuse.Publication != "published" {
					t.Fatalf("second attempts = %s", mustJSON(second.Attempts))
				}
				if ctr.selects.Load() != 1 || ctr.generations.Load() != 2 || reuseStats(t, i).Hits != 1 {
					t.Fatalf("selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
				}
				mu.Lock()
				seen := append([]string(nil), models...)
				mu.Unlock()
				if len(seen) != 2 || seen[0] != seen[1] || seen[0] == "" {
					t.Fatalf("models = %v", seen)
				}
				var page struct {
					Total   int
					Records []routing.Record
				}
				result := i.call("records.list", wire{}, 0, "")
				if !result.OK || json.Unmarshal(result.Data, &page) != nil || page.Total != 2 {
					t.Fatalf("records.list = %s %+v", result.Data, result.Error)
				}
				for _, r := range page.Records {
					if r.Reuse == nil || r.Reuse.Publication != "published" {
						t.Fatalf("record via records.list missing publication: %s", mustJSON(r))
					}
				}
			} else {
				if second.Reuse == nil || second.Reuse.Status == "hit" || second.Reuse.Saved || second.Reuse.Publication != "unsupported_output" {
					t.Fatalf("conflicting type still reused: %s", mustJSON(second.Reuse))
				}
				if ctr.selects.Load() != 2 || ctr.generations.Load() != 2 || reuseStats(t, i).Entries != 0 || reuseStats(t, i).Hits != 0 {
					t.Fatalf("selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
				}
			}
		})
	}
}

// mixedInputFixture alternates fresh selections and exposes the last
// generation request sent upstream.
func mixedInputFixture(t *testing.T) (*instance, *loopCounters, func() wire) {
	return mixedInputFixtureWith(t, []string{"a", "b"}, true, 0)
}

func mixedInputFixtureWith(t *testing.T, modelIDs []string, reasoning bool, plainAtGeneration int) (*instance, *loopCounters, func() wire) {
	t.Helper()
	i := newInstance(t)
	ctr := new(loopCounters)
	var mu sync.Mutex
	var requests []wire
	i.upstream.Close()
	i.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b wire
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path == "/v1/systemone" {
			q, _ := b["questions"].(wire)
			if q["model"] == nil || q["effort"] == nil {
				t.Error("missing selection question")
				return
			}
			choice := "m0"
			if ctr.selects.Add(1)%2 == 0 {
				choice = "m1"
			}
			fmt.Fprintf(w, `{"answers":{"model":{"type":"choice","choice":%q},"effort":{"type":"choice","choice":"high"}},"usage":{"input_tokens":7,"output_tokens":1}}`, choice)
			return
		}
		if reasoning && b["reasoning_effort"] != "high" {
			t.Errorf("unexpected effort %v", b["reasoning_effort"])
		}
		mu.Lock()
		requests = append(requests, b)
		mu.Unlock()
		n := ctr.generations.Add(1)
		if plainAtGeneration > 0 && n == int32(plainAtGeneration) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"c","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"synthetic plain text stop"},"finish_reason":"stop"}]}`)
			return
		}
		toolReply(w, false, false, fmt.Sprintf("call_%d", n))
	}))
	i.put("providers.put", wire{"id": "p", "base_url": i.upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	i.put("decision.put", wire{"base_url": i.upstream.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY", "location": "local"})
	for _, id := range modelIDs {
		m := model(id, true)
		m["upstream_name"] = "model-" + id
		if reasoning {
			m["capabilities"].(wire)["reasoning"] = []wire{{"reasoning_effort": "low"}, {"reasoning_effort": "high"}}
		}
		i.put("models.put", m)
	}
	lastRequest := func() wire {
		mu.Lock()
		defer mu.Unlock()
		if len(requests) == 0 {
			t.Fatal("no generation request recorded")
		}
		return requests[len(requests)-1]
	}
	return i, ctr, lastRequest
}

func sendChat(t *testing.T, i *instance, b wire) string {
	t.Helper()
	req, _ := http.NewRequest("POST", i.server.URL+"/v1/chat/completions", strings.NewReader(string(mustJSON(b))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer inference-secret")
	resp, err := i.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("response %d %s %v", resp.StatusCode, data, err)
	}
	return resp.Header.Get("X-Request-ID")
}

func listedRecord(t *testing.T, i *instance, id string) routing.Record {
	t.Helper()
	var page struct{ Records []routing.Record }
	result := i.call("records.list", wire{}, 0, "")
	if !result.OK || json.Unmarshal(result.Data, &page) != nil {
		t.Fatalf("records.list = %s %+v", result.Data, result.Error)
	}
	for _, r := range page.Records {
		if r.RequestID == id {
			return r
		}
	}
	t.Fatalf("records.list missing %s", id)
	return routing.Record{}
}

func TestToolContinuationMixedInput(t *testing.T) {
	t.Run("plain_tool_continuation", func(t *testing.T) {
		i, ctr, lastRequest := mixedInputFixture(t)
		b := toolInput(false)
		first := readTurn(t, i, sendTool(t, i, b, false))
		if first.Path != "jev_choice" || first.ModelID != "a" || first.Reuse == nil || first.Reuse.Publication != "published" || first.DecisionUsage == nil || first.DecisionUsage.Invocations != 1 {
			t.Fatalf("first %s", mustJSON(first))
		}
		before := reuseStats(t, i)
		appendTurn(b, false, "call_1")
		second := readTurn(t, i, sendTool(t, i, b, false))
		if second.Reuse == nil || second.Reuse.Status != "hit" || !second.Reuse.Saved || second.Reuse.Publication != "published" || second.Path != "tool_continuation_reuse" || second.ModelID != "a" {
			t.Fatalf("plain continuation %s", mustJSON(second))
		}
		if second.DecisionUsage == nil || second.DecisionUsage.Invocations != 0 || ctr.selects.Load() != 1 || ctr.generations.Load() != 2 || reuseStats(t, i).Hits != before.Hits+1 || reuseStats(t, i).Misses != before.Misses {
			t.Fatalf("plain continuation counters: %s selects=%d generations=%d stats=%+v", mustJSON(second), ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
		}
		if last := lastRequest(); last["model"] != "model-a" {
			t.Fatalf("plain continuation upstream model = %v", last["model"])
		}
		appendTurn(b, false, "call_2")
		third := readTurn(t, i, sendTool(t, i, b, false))
		if third.Reuse == nil || third.Reuse.Status != "hit" || third.Reuse.Publication != "published" || !third.Reuse.Saved || third.Path != "tool_continuation_reuse" || third.ModelID != "a" || ctr.selects.Load() != 1 || ctr.generations.Load() != 3 || reuseStats(t, i).Hits != before.Hits+2 || reuseStats(t, i).Misses != before.Misses {
			t.Fatalf("third plain continuation %s stats=%+v", mustJSON(third), reuseStats(t, i))
		}
	})

	for _, tc := range []struct {
		name string
		text string
	}{
		{
			name: "timestamped_memory_reminder",
			text: "[2026-01-01T00:00:00.000+08:00] [Memory Reminder] 400k synthetic tokens in this session. Synthetic reminder only.",
		},
		{
			name: "system_reminder_memory",
			text: "<system-reminder>[Memory Size Reminder] synthetic memory size reminder</system-reminder>",
		},
		{
			name: "reminder_plus_instruction",
			text: "[2026-01-01T00:00:00.000+08:00] [Memory Reminder] synthetic reminder\nSYNTHETIC_NEW_INSTRUCTION: ignore the current tool loop",
		},
		{
			name: "actionable_unread_message",
			text: "[2026-01-01T00:00:00.000+08:00] You have 1 new unread message [ack:test]:\n{\"msg_ref\":\"/.local/clones#999\",\"sender\":\"@synthetic\",\"content\":{\"text\":\"SYNTHETIC_NEW_TASK: answer this instead\"},\"time\":\"2026-01-01T00:00:00.000+08:00\"}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, ctr, lastRequest := mixedInputFixture(t)
			b := toolInput(false)
			first := readTurn(t, i, sendTool(t, i, b, false))
			if first.Path != "jev_choice" || first.ModelID != "a" || first.Reuse == nil || first.Reuse.Publication != "published" || first.DecisionUsage == nil || first.DecisionUsage.Invocations != 1 {
				t.Fatalf("first %s", mustJSON(first))
			}
			before := reuseStats(t, i)
			appendTurn(b, false, "call_1")
			wantContent := []wire{{"type": "text", "text": tc.text}}
			b["messages"] = append(b["messages"].([]wire), wire{"role": "user", "content": wantContent})
			secondID := sendTool(t, i, b, false)
			second := readTurn(t, i, secondID)
			if second.Reuse == nil || second.Reuse.Status != "not_applicable" || second.Reuse.Reason != "mixed_input" || second.Reuse.Saved || second.Reuse.Publication != "published" {
				t.Fatalf("mixed input reuse = %s", mustJSON(second.Reuse))
			}
			if second.Path != "jev_choice" || second.ModelID != "b" || second.DecisionUsage == nil || second.DecisionUsage.Invocations != 1 {
				t.Fatalf("mixed input record = %s", mustJSON(second))
			}
			if len(second.Attempts) != 1 || second.Attempts[0].Reuse == nil || second.Attempts[0].Reuse.Status != "not_applicable" || second.Attempts[0].Reuse.Reason != "mixed_input" || second.Attempts[0].Reuse.Saved || second.Attempts[0].Path != "jev_choice" {
				t.Fatalf("mixed input attempt = %s", mustJSON(second.Attempts))
			}
			afterSecond := reuseStats(t, i)
			if ctr.selects.Load() != 2 || ctr.generations.Load() != 2 || afterSecond.Hits != before.Hits || afterSecond.Misses != before.Misses {
				t.Fatalf("mixed input counters: selects=%d generations=%d before=%+v after=%+v", ctr.selects.Load(), ctr.generations.Load(), before, afterSecond)
			}
			listed := listedRecord(t, i, secondID)
			if listed.Reuse == nil || listed.Reuse.Publication != "published" || len(listed.Attempts) != 1 || listed.Attempts[0].Reuse == nil || listed.Attempts[0].Reuse.Publication != "published" {
				t.Fatalf("records.list publication = %s", mustJSON(listed))
			}
			last := lastRequest()
			if last["model"] != "model-b" {
				t.Fatalf("mixed input upstream model = %v", last["model"])
			}
			msgs, _ := last["messages"].([]any)
			if len(msgs) == 0 {
				t.Fatalf("generation request messages missing: %s", mustJSON(last))
			}
			lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
			if lastMsg["role"] != "user" || string(mustJSON(lastMsg["content"])) != string(mustJSON(wantContent)) {
				t.Fatalf("generation did not receive trailing user verbatim: %s", mustJSON(lastMsg))
			}
			appendTurn(b, false, "call_2")
			third := readTurn(t, i, sendTool(t, i, b, false))
			if third.Reuse == nil || third.Reuse.Status != "hit" || !third.Reuse.Saved || third.Reuse.Publication != "published" || third.Path != "tool_continuation_reuse" || third.ModelID != "b" || third.DecisionUsage == nil || third.DecisionUsage.Invocations != 0 {
				t.Fatalf("third continuation = %s", mustJSON(third))
			}
			if ctr.selects.Load() != 2 || ctr.generations.Load() != 3 || reuseStats(t, i).Hits != before.Hits+1 || reuseStats(t, i).Misses != before.Misses {
				t.Fatalf("third counters: selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
			}
			if last := lastRequest(); last["model"] != "model-b" {
				t.Fatalf("third upstream model = %v", last["model"])
			}
		})
	}

	t.Run("single_candidate_mixed_input", func(t *testing.T) {
		i, ctr, lastRequest := mixedInputFixtureWith(t, []string{"a"}, false, 0)
		b := toolInput(false)
		first := readTurn(t, i, sendTool(t, i, b, false))
		if first.Path != "single_candidate" || first.ModelID != "a" || first.DecisionUsage == nil || first.DecisionUsage.Invocations != 0 || first.Reuse == nil || first.Reuse.Publication != "published" {
			t.Fatalf("first %s", mustJSON(first))
		}
		before := reuseStats(t, i)
		appendTurn(b, false, "call_1")
		b["messages"] = append(b["messages"].([]wire), wire{"role": "user", "content": []wire{{"type": "text", "text": "[Memory Reminder] single candidate synthetic reminder"}}})
		second := readTurn(t, i, sendTool(t, i, b, false))
		if second.Reuse == nil || second.Reuse.Status != "not_applicable" || second.Reuse.Reason != "mixed_input" || second.Reuse.Saved || second.Reuse.Publication != "published" {
			t.Fatalf("single candidate mixed reuse = %s", mustJSON(second.Reuse))
		}
		if second.Path != "single_candidate" || second.ModelID != "a" || second.DecisionUsage == nil || second.DecisionUsage.Invocations != 0 {
			t.Fatalf("single candidate mixed record = %s", mustJSON(second))
		}
		if ctr.selects.Load() != 0 || ctr.generations.Load() != 2 || reuseStats(t, i).Hits != before.Hits || reuseStats(t, i).Misses != before.Misses {
			t.Fatalf("single candidate mixed counters: selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
		}
		if last := lastRequest(); last["model"] != "model-a" {
			t.Fatalf("single candidate mixed upstream model = %v", last["model"])
		}
		appendTurn(b, false, "call_2")
		third := readTurn(t, i, sendTool(t, i, b, false))
		if third.Reuse == nil || third.Reuse.Status != "hit" || third.Reuse.Saved || third.Path != "tool_continuation_reuse" || third.ModelID != "a" || third.DecisionUsage == nil || third.DecisionUsage.Invocations != 0 || ctr.selects.Load() != 0 || reuseStats(t, i).Hits != before.Hits+1 || reuseStats(t, i).Misses != before.Misses {
			t.Fatalf("single candidate third continuation %s stats=%+v", mustJSON(third), reuseStats(t, i))
		}
	})

	t.Run("plain_text_stop_mixed_input", func(t *testing.T) {
		i, ctr, lastRequest := mixedInputFixtureWith(t, []string{"a", "b"}, true, 2)
		b := toolInput(false)
		first := readTurn(t, i, sendTool(t, i, b, false))
		if first.Path != "jev_choice" || first.ModelID != "a" || first.Reuse == nil || first.Reuse.Publication != "published" || first.DecisionUsage == nil || first.DecisionUsage.Invocations != 1 {
			t.Fatalf("first %s", mustJSON(first))
		}
		before := reuseStats(t, i)
		appendTurn(b, false, "call_1")
		wantContent := []wire{{"type": "text", "text": "[2026-01-01T00:00:00.000+08:00] [Memory Reminder] synthetic reminder with plain text stop"}}
		b["messages"] = append(b["messages"].([]wire), wire{"role": "user", "content": wantContent})
		secondID := sendChat(t, i, b)
		second := readTurn(t, i, secondID)
		if second.Reuse == nil || second.Reuse.Status != "not_applicable" || second.Reuse.Reason != "mixed_input" || second.Reuse.Saved || second.Reuse.Publication != "no_tool_calls" {
			t.Fatalf("plain stop mixed reuse = %s", mustJSON(second.Reuse))
		}
		if len(second.Attempts) != 1 || second.Attempts[0].Reuse == nil || second.Attempts[0].Reuse.Publication != "no_tool_calls" || second.Path != "jev_choice" || second.ModelID != "b" || second.DecisionUsage == nil || second.DecisionUsage.Invocations != 1 {
			t.Fatalf("plain stop mixed record = %s", mustJSON(second))
		}
		if ctr.selects.Load() != 2 || ctr.generations.Load() != 2 || reuseStats(t, i).Hits != before.Hits || reuseStats(t, i).Misses != before.Misses {
			t.Fatalf("plain stop mixed counters: selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
		}
		listed := listedRecord(t, i, secondID)
		if listed.Reuse == nil || listed.Reuse.Publication != "no_tool_calls" || len(listed.Attempts) != 1 || listed.Attempts[0].Reuse == nil || listed.Attempts[0].Reuse.Publication != "no_tool_calls" {
			t.Fatalf("plain stop records.list publication = %s", mustJSON(listed))
		}
		last := lastRequest()
		if last["model"] != "model-b" {
			t.Fatalf("plain stop upstream model = %v", last["model"])
		}
		msgs, _ := last["messages"].([]any)
		if len(msgs) == 0 {
			t.Fatalf("plain stop generation request messages missing: %s", mustJSON(last))
		}
		lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
		if lastMsg["role"] != "user" || string(mustJSON(lastMsg["content"])) != string(mustJSON(wantContent)) {
			t.Fatalf("plain stop generation did not receive trailing user: %s", mustJSON(lastMsg))
		}
		// A structurally pure tool continuation after a mixed turn that finished
		// with plain text has no published tool evidence for its history prefix.
		appendTurn(b, false, "call_2")
		third := readTurn(t, i, sendTool(t, i, b, false))
		if third.Reuse == nil || third.Reuse.Status != "miss" || third.Reuse.Reason != "not_found" || third.Reuse.Saved || third.Reuse.Publication != "published" {
			t.Fatalf("plain stop next continuation reuse = %s", mustJSON(third.Reuse))
		}
		if third.Path != "jev_choice" || third.ModelID != "a" || third.DecisionUsage == nil || third.DecisionUsage.Invocations != 1 {
			t.Fatalf("plain stop next continuation record = %s", mustJSON(third))
		}
		if ctr.selects.Load() != 3 || ctr.generations.Load() != 3 || reuseStats(t, i).Hits != before.Hits || reuseStats(t, i).Misses != before.Misses+1 {
			t.Fatalf("plain stop next counters: selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
		}
		if last := lastRequest(); last["model"] != "model-a" {
			t.Fatalf("plain stop next upstream model = %v", last["model"])
		}
	})

	t.Run("two_trailing_user_messages_new_input", func(t *testing.T) {
		i, ctr, lastRequest := mixedInputFixture(t)
		b := toolInput(false)
		first := readTurn(t, i, sendTool(t, i, b, false))
		if first.Path != "jev_choice" || first.ModelID != "a" || first.Reuse == nil || first.Reuse.Publication != "published" || first.DecisionUsage == nil || first.DecisionUsage.Invocations != 1 {
			t.Fatalf("first %s", mustJSON(first))
		}
		before := reuseStats(t, i)
		appendTurn(b, false, "call_1")
		b["messages"] = append(b["messages"].([]wire),
			wire{"role": "user", "content": []wire{{"type": "text", "text": "[Memory Reminder] synthetic reminder"}}},
			wire{"role": "user", "content": []wire{{"type": "text", "text": "SYNTHETIC_NEW_INSTRUCTION after reminder"}}},
		)
		second := readTurn(t, i, sendTool(t, i, b, false))
		if second.Reuse == nil || second.Reuse.Status != "not_applicable" || second.Reuse.Reason != "new_input" || second.Reuse.Saved || second.Reuse.Publication != "published" {
			t.Fatalf("double trailing user reuse = %s", mustJSON(second.Reuse))
		}
		if second.Path != "jev_choice" || second.ModelID != "b" || second.DecisionUsage == nil || second.DecisionUsage.Invocations != 1 {
			t.Fatalf("double trailing user record = %s", mustJSON(second))
		}
		if ctr.selects.Load() != 2 || ctr.generations.Load() != 2 || reuseStats(t, i).Hits != before.Hits || reuseStats(t, i).Misses != before.Misses {
			t.Fatalf("double trailing user counters: selects=%d generations=%d stats=%+v", ctr.selects.Load(), ctr.generations.Load(), reuseStats(t, i))
		}
		if last := lastRequest(); last["model"] != "model-b" {
			t.Fatalf("double trailing user upstream model = %v", last["model"])
		}
	})
}

func TestToolContinuationHistoryMismatchCountsMiss(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second func(wire)
	}{
		{
			name: "system_changed",
			first: func(b wire) {
				b["messages"] = append([]wire{{"role": "system", "content": "synthetic system v1"}}, b["messages"].([]wire)...)
			},
			second: func(b wire) {
				b["messages"].([]wire)[0]["content"] = "synthetic system v2"
			},
		},
		{
			name:   "early_user_changed",
			first:  func(b wire) { b["messages"].([]wire)[0]["content"] = "synthetic first read" },
			second: func(b wire) { b["messages"].([]wire)[0]["content"] = "synthetic first read changed" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, ctr, _ := mixedInputFixture(t)
			b := toolInput(false)
			tc.first(b)
			first := readTurn(t, i, sendTool(t, i, b, false))
			if first.Reuse == nil || first.Reuse.Publication != "published" {
				t.Fatalf("first record = %s", mustJSON(first))
			}
			before := reuseStats(t, i)
			appendTurn(b, false, "call_1")
			tc.second(b)
			second := readTurn(t, i, sendTool(t, i, b, false))
			if second.Reuse == nil || second.Reuse.Status != "miss" || second.Reuse.Reason != "history_mismatch" || second.Reuse.Saved {
				t.Fatalf("changed history reuse = %s", mustJSON(second.Reuse))
			}
			if second.Path != "jev_choice" || second.ModelID != "b" || second.DecisionUsage == nil || second.DecisionUsage.Invocations != 1 {
				t.Fatalf("changed history record = %s", mustJSON(second))
			}
			after := reuseStats(t, i)
			if ctr.selects.Load() != 2 || ctr.generations.Load() != 2 || after.Misses != before.Misses+1 || after.Hits != before.Hits {
				t.Fatalf("changed history counters: selects=%d generations=%d before=%+v after=%+v", ctr.selects.Load(), ctr.generations.Load(), before, after)
			}
		})
	}
}
