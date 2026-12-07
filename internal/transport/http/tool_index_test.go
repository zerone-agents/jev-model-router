package httptransport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const parallelToolSignature = "synthetic-parallel-signature"
const parallelToolsJSON = `[{"type":"function","function":{"name":"WebSearch","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}}]`

func toolIndexHandler(t *testing.T, upstream string) http.Handler {
	t.Helper()
	g, err := provider.New(func(string) ([]byte, error) { return []byte("test"), nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.(io.Closer).Close() })
	cfg := snapshot()
	cfg.Providers[0].BaseURL = upstream
	cfg.Providers[0].ThinkingFormat = "always_on"
	cfg.Models[0].UpstreamName = "gemini-fixture"
	cfg.Models[0].Capabilities.Tools = true
	store := testStore{cfg}
	return NewHandler(management.New(store, nil), store, &routing.Planner{PrepareCheck: provider.PrepareCheck}, &routing.Executor{Generator: g}, func(string) (management.Principal, error) {
		return management.Principal{Role: "inference"}, nil
	}, Limits{})
}

func parallelToolDelta(id, name, args string, index *int, signed bool) map[string]any {
	call := map[string]any{"function": map[string]any{"arguments": args}}
	if id != "" {
		call["id"] = id
	}
	if name != "" {
		call["type"] = "function"
		call["function"].(map[string]any)["name"] = name
	}
	if index != nil {
		call["index"] = *index
	}
	if signed {
		call["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": parallelToolSignature}}
	}
	return call
}

func parallelFrame(calls ...map[string]any) string {
	body, _ := json.Marshal(map[string]any{"id": "parallel", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": calls}}}})
	return "data: " + string(body) + "\n\n"
}

func parallelFrames(explicit, fragmented, batch bool) string {
	var first, second *int
	if explicit {
		first, second = new(0), new(1)
	}
	if fragmented {
		return parallelFrame(parallelToolDelta("call-a", "WebSearch", `{"query":"al`, first, false)) +
			parallelFrame(parallelToolDelta("call-b", "WebSearch", `{"query":"beta"}`, second, false)) +
			parallelFrame(parallelToolDelta("call-a", "", `pha"}`, first, false)) +
			parallelFrame(parallelToolDelta("call-a", "", "", first, true))
	}
	a := parallelToolDelta("call-a", "WebSearch", `{"query":"alpha"}`, first, true)
	b := parallelToolDelta("call-b", "WebSearch", `{"query":"beta"}`, second, false)
	if batch {
		return parallelFrame(a, b)
	}
	return parallelFrame(a) + parallelFrame(b)
}

const parallelFinish = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

func parallelUpstream(t *testing.T, frames string) (*httptest.Server, *atomic.Int32, <-chan routing.Request) {
	t.Helper()
	calls := new(atomic.Int32)
	history := make(chan routing.Request, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if string(body["stream"]) != "true" || string(body["reasoning_effort"]) != `"high"` || body["chat_template_kwargs"] != nil || body["enable_thinking"] != nil {
			t.Error("streaming/effort controls changed or redundant thinking switch reached upstream")
		}
		var request routing.Request
		if err := json.Unmarshal(body["messages"], &request.Messages); err != nil {
			t.Error(err)
		}
		history <- request
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			fmt.Fprint(w, frames)
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ALPHA_17 BETA_29\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream, calls, history
}

func assembledParallelTools(t *testing.T, sse string) []routing.ToolCall {
	t.Helper()
	byIndex := map[int]*routing.ToolCall{}
	for _, line := range strings.Split(sse, "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var frame routing.Completion
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &frame); err != nil {
			t.Fatal(err)
		}
		for _, choice := range frame.Choices {
			if choice.Delta == nil {
				continue
			}
			for _, delta := range choice.Delta.ToolCalls {
				if delta.Index == nil {
					t.Fatal("outgoing tool delta has no index")
				}
				index := *delta.Index
				if byIndex[index] == nil {
					byIndex[index] = &routing.ToolCall{Type: "function"}
				}
				tool := byIndex[index]
				if delta.ID != "" {
					if tool.ID != "" && tool.ID != delta.ID {
						t.Fatalf("different tool IDs share index %d", index)
					}
					tool.ID = delta.ID
				}
				tool.Function.Name += delta.Function.Name
				tool.Function.Arguments += delta.Function.Arguments
				if delta.ExtraContent != nil {
					tool.ExtraContent = delta.ExtraContent
				}
			}
		}
	}
	if len(byIndex) != 2 || byIndex[0] == nil || byIndex[1] == nil {
		t.Fatalf("expected two stable indexes, got %d", len(byIndex))
	}
	return []routing.ToolCall{*byIndex[0], *byIndex[1]}
}

func assertParallelHistory(t *testing.T, messages []routing.Message) {
	t.Helper()
	if len(messages) != 4 || messages[1].Role != "assistant" || messages[2].Role != "tool" || messages[3].Role != "tool" {
		t.Fatal("continuation must keep the assistant calls before both tool results")
	}
	tools := messages[1].ToolCalls
	if len(tools) != 2 {
		t.Fatal("parallel history calls were merged")
	}
	for i, query := range []string{"alpha", "beta"} {
		wantID := []string{"call-a", "call-b"}[i]
		if tools[i].ID != wantID || tools[i].Function.Name != "WebSearch" || messages[i+2].ToolCallID != wantID {
			t.Fatal("tool identity changed in continuation")
		}
		var input map[string]string
		if json.Unmarshal([]byte(tools[i].Function.Arguments), &input) != nil || input["query"] != query {
			t.Fatal("tool arguments changed in continuation")
		}
	}
	if tools[0].ExtraContent == nil || tools[0].ExtraContent.Google.ThoughtSignature != parallelToolSignature || tools[1].ExtraContent != nil {
		t.Fatal("thought signature moved, changed or was copied to the unsigned sibling")
	}
}

func TestParallelToolIndexesAndContinuation(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		explicit, fragmented, batch bool
	}{
		{name: "missing_separate"},
		{name: "missing_same_frame", batch: true},
		{name: "missing_fragmented", fragmented: true},
		{name: "explicit_preserved", explicit: true, fragmented: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, calls, history := parallelUpstream(t, parallelFrames(tc.explicit, tc.fragmented, tc.batch)+parallelFinish)
			h := toolIndexHandler(t, upstream.URL)
			body := `{"model":"external","stream":true,"chat_template_kwargs":{"enable_thinking":true},"reasoning_effort":"high","messages":[{"role":"user","content":"Use both fixtures"}],"tools":` + parallelToolsJSON + `}`
			first := googleHTTPCall(h, "POST", "/v1/chat/completions", body)
			if first.Code != 200 || !strings.Contains(first.Body.String(), "data: [DONE]") {
				t.Fatalf("first stream failed: %d %s", first.Code, first.Body.String())
			}
			tools := assembledParallelTools(t, first.Body.String())
			var request map[string]any
			_ = json.Unmarshal([]byte(body), &request)
			request["messages"] = append(request["messages"].([]any), map[string]any{"role": "assistant", "tool_calls": tools}, map[string]any{"role": "tool", "tool_call_id": "call-a", "content": "ALPHA_17"}, map[string]any{"role": "tool", "tool_call_id": "call-b", "content": "BETA_29"})
			encoded, _ := json.Marshal(request)
			second := googleHTTPCall(h, "POST", "/v1/chat/completions", string(encoded))
			if second.Code != 200 || !strings.Contains(second.Body.String(), "ALPHA_17 BETA_29") || !strings.Contains(second.Body.String(), "data: [DONE]") || calls.Load() != 2 {
				t.Fatalf("continuation failed: calls=%d status=%d body=%s", calls.Load(), second.Code, second.Body.String())
			}
			<-history
			assertParallelHistory(t, (<-history).Messages)
		})
	}
}

func TestAmbiguousToolIndexFailsStream(t *testing.T) {
	ambiguous := parallelFrames(false, false, false) + parallelFrame(parallelToolDelta("", "", "AMBIGUOUS_ARGUMENT", nil, true)) + parallelFinish
	upstream, calls, _ := parallelUpstream(t, ambiguous)
	response := googleHTTPCall(toolIndexHandler(t, upstream.URL), "POST", "/v1/chat/completions", `{"model":"external","stream":true,"chat_template_kwargs":{"enable_thinking":true},"reasoning_effort":"high","messages":[{"role":"user","content":"Use both fixtures"}],"tools":`+parallelToolsJSON+`}`)
	body := response.Body.String()
	if calls.Load() != 1 || response.Code != 200 || !strings.Contains(body, `"error"`) || strings.Contains(body, "data: [DONE]") || strings.Contains(body, "AMBIGUOUS_ARGUMENT") {
		t.Fatalf("ambiguous continuation was not rejected: status=%d body=%s", response.Code, body)
	}
}

// Opt in with a published SDK package directory. This runs the unmodified full
// Agent loop, two synthetic tool executions and its real history serializer.
func TestPublishedAgentSDKParallelTools(t *testing.T) {
	sdk := os.Getenv("JEV_TEST_AGENT_SDK_PACKAGE")
	if sdk == "" {
		t.Skip("set JEV_TEST_AGENT_SDK_PACKAGE to an installed agent-sdk package")
	}
	upstream, calls, history := parallelUpstream(t, parallelFrames(false, true, false)+parallelFinish)
	server := httptest.NewServer(toolIndexHandler(t, upstream.URL))
	defer server.Close()
	script, err := filepath.Abs("../../../scripts/verify-agent-sdk-tools.mjs")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "node", script, sdk, server.URL+"/v1", t.TempDir())
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("SDK parallel tools: %v\n%s", err, output)
	}
	t.Log(string(output))
	if calls.Load() != 2 {
		t.Fatalf("expected exactly two model requests, got %d", calls.Load())
	}
	<-history
	second := <-history
	// SDK inserts its system message; validate the stable final conversation.
	if len(second.Messages) < 4 {
		t.Fatal("SDK continuation history missing")
	}
	assertParallelHistory(t, second.Messages[len(second.Messages)-4:])
}

func TestMessagesMissingToolIndexesAndContinuation(t *testing.T) {
	frames := parallelFrame(parallelToolDelta("call-a", "WebSearch", `{"query":"al`, nil, false)) +
		parallelFrame(parallelToolDelta("call-b", "WebSearch", `{"query":"beta"}`, nil, false)) +
		parallelFrame(parallelToolDelta("call-a", "", `pha"}`, nil, false)) + parallelFinish
	upstream, calls, history := parallelUpstream(t, frames)
	h := toolIndexHandler(t, upstream.URL)
	body := `{"model":"external","max_tokens":1024,"stream":true,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"Use both fixtures"}],"tools":[{"name":"WebSearch","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}`
	first := messagesCall(h, body, "router-key")
	if first.Code != 200 || !strings.Contains(first.Body.String(), "event: message_stop") {
		t.Fatalf("Messages stream failed: %d %s", first.Code, first.Body.String())
	}
	type block struct {
		ID, Name, Arguments string
	}
	blocks := map[int]*block{}
	for _, line := range strings.Split(first.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Type         string
			Index        int
			ContentBlock struct {
				Type, ID, Name string
			} `json:"content_block"`
			Delta struct {
				Type        string
				PartialJSON string `json:"partial_json"`
			}
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case "content_block_start":
			if event.ContentBlock.Type == "tool_use" {
				if blocks[event.Index] != nil {
					t.Fatal("tool block index reused")
				}
				blocks[event.Index] = &block{ID: event.ContentBlock.ID, Name: event.ContentBlock.Name}
			}
		case "content_block_delta":
			if event.Delta.Type == "input_json_delta" {
				if blocks[event.Index] == nil {
					t.Fatal("argument delta has no tool block")
				}
				blocks[event.Index].Arguments += event.Delta.PartialJSON
			}
		}
	}
	if len(blocks) != 2 || blocks[0] == nil || blocks[1] == nil {
		t.Fatalf("expected two independent Messages tool blocks, got %v", blocks)
	}
	assistant := []any{}
	for i, query := range []string{"alpha", "beta"} {
		got := blocks[i]
		var input map[string]string
		if got.ID != []string{"call-a", "call-b"}[i] || got.Name != "WebSearch" || json.Unmarshal([]byte(got.Arguments), &input) != nil || input["query"] != query {
			t.Fatal("Messages tool identity or arguments were merged")
		}
		assistant = append(assistant, map[string]any{"type": "tool_use", "id": got.ID, "name": got.Name, "input": input})
	}
	var request map[string]any
	_ = json.Unmarshal([]byte(body), &request)
	request["messages"] = append(request["messages"].([]any), map[string]any{"role": "assistant", "content": assistant}, map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "call-a", "content": "ALPHA_17"},
		map[string]any{"type": "tool_result", "tool_use_id": "call-b", "content": "BETA_29"},
	}})
	encoded, _ := json.Marshal(request)
	second := messagesCall(h, string(encoded), "router-key")
	if second.Code != 200 || !strings.Contains(second.Body.String(), "ALPHA_17 BETA_29") || !strings.Contains(second.Body.String(), "event: message_stop") || calls.Load() != 2 {
		t.Fatalf("Messages continuation failed: calls=%d status=%d body=%s", calls.Load(), second.Code, second.Body.String())
	}
	<-history
	messages := (<-history).Messages
	if len(messages) != 4 || len(messages[1].ToolCalls) != 2 || messages[2].ToolCallID != "call-a" || messages[3].ToolCallID != "call-b" {
		t.Fatal("Messages continuation history lost tool association")
	}
}
