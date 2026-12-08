package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/app"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestDecisionContextThroughCLIAndAuto(t *testing.T) {
	t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
	t.Setenv("CONTEXT_TEST_KEY", "upstream-test")
	// Index is SDK bookkeeping; compare the caller's tool identity and payload.
	type toolCall struct {
		ID       string               `json:"id"`
		Type     string               `json:"type"`
		Function routing.CallFunction `json:"function"`
	}
	type message struct {
		Role       string     `json:"role"`
		Content    any        `json:"content,omitempty"`
		ToolCalls  []toolCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
	}
	type generation struct {
		Model           string    `json:"model"`
		Messages        []message `json:"messages"`
		ReasoningEffort string    `json:"reasoning_effort"`
	}
	decisions := make(chan json.RawMessage, 2)
	generations := make(chan generation, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/systemone" {
			decisions <- body
			var request struct {
				State struct{ Candidates []routing.Model }
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// The response is a fixture. This test verifies the actual decision
			// projection and Agent workflow, not a model's semantic judgment.
			for index, candidate := range request.State.Candidates {
				if candidate.ID == "deep" {
					fmt.Fprintf(w, `{"answers":{"model":{"type":"choice","choice":"m%d"},"effort":{"type":"choice","choice":"high"}}}`, index)
					return
				}
			}
			t.Error("decision did not receive the configured candidate")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request generation
		if err := json.Unmarshal(body, &request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		generations <- request
		io.WriteString(w, `{"id":"context","object":"chat.completion","created":1,"model":"deep-up","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	cfg, err := app.LoadConfig("", os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = filepath.Join(t.TempDir(), "router.db")
	cfg.DecisionMaxBytes = 32000
	handler, cleanup, err := app.Handler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	server := httptest.NewServer(handler)
	defer server.Close()
	t.Setenv("JEV_ROUTER_URL", server.URL)
	runCLI := func(input any, args ...string) []byte {
		t.Helper()
		encoded, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if code := cli.Run(ctx, args, bytes.NewReader(encoded), &stdout, &stderr); code != 0 {
			t.Fatalf("CLI %v exited %d: %s %s", args, code, stdout.String(), stderr.String())
		}
		return stdout.Bytes()
	}
	version := 1
	put := func(capability string, input any) {
		t.Helper()
		runCLI(input, "call", capability, "--json", "-", "--expected-version", fmt.Sprint(version), "--idempotency-key", fmt.Sprintf("context-%d", version))
		version++
	}
	put("providers.put", map[string]string{"id": "p", "base_url": upstream.URL + "/v1", "secret_ref": "env:CONTEXT_TEST_KEY"})
	put("decision.put", map[string]string{"base_url": upstream.URL, "model": "jev-test", "secret_ref": "env:CONTEXT_TEST_KEY"})
	for _, id := range []string{"deep", "fast"} {
		put("models.put", map[string]any{
			"id": id, "provider_id": "p", "upstream_name": id + "-up", "enabled": true, "location": "cloud", "description": id + " fixture",
			"capabilities": map[string]any{"context_limit": 32768, "tools": true, "images": false, "structured_output": false,
				"reasoning": []map[string]string{{"reasoning_effort": "low"}, {"reasoning_effort": "high"}}},
		})
	}

	answer := strings.Repeat("a", 1700) + " REQUIRE_FORMAL_PROOF " + strings.Repeat("b", 1700) + " Shall I prove the safety invariants?"
	messages := []message{
		{Role: "user", Content: "Analyze a concurrent migration and plan a correctness proof."},
		{Role: "assistant", ToolCalls: []toolCall{{ID: "read1", Type: "function", Function: routing.CallFunction{Name: "Read", Arguments: `{"path":"GENERATION_ARGUMENT_SENTINEL"}`}}}},
		{Role: "tool", ToolCallID: "read1", Content: "GENERATION_RESULT_SENTINEL"},
		{Role: "assistant", Content: answer},
		{Role: "user", Content: "可以"},
	}
	request := map[string]any{
		"model": "auto", "messages": messages,
		"tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "Read", "description": "GENERATION_DEFINITION_SENTINEL", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]string{"type": "string"}}}}}},
	}
	checkDecision := func() {
		t.Helper()
		var body json.RawMessage
		select {
		case body = <-decisions:
		default:
			t.Fatal("request did not reach the decision backend")
		}
		var got struct {
			State struct {
				Current   []message `json:"current_request"`
				History   []message `json:"relevant_history"`
				Omitted   bool      `json:"history_omitted"`
				Truncated bool      `json:"content_truncated"`
			}
			Questions map[string]json.RawMessage
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if len(got.State.Current) != 1 || got.State.Current[0].Content != "可以" ||
			len(got.State.History) != 4 || got.State.History[0].Content != messages[0].Content || got.State.History[3].Content != answer ||
			got.State.Omitted || got.State.Truncated {
			t.Fatal("the latest confirmation lost its complete preceding question and answer")
		}
		if len(got.State.History[1].ToolCalls) != 1 || got.State.History[1].ToolCalls[0].ID != "read1" ||
			got.State.History[1].ToolCalls[0].Function.Name != "Read" || got.State.History[2].ToolCallID != "read1" ||
			bytes.Contains(body, []byte("GENERATION_")) {
			t.Fatal("decision lost tool associations or included tool payloads")
		}
		if len(got.Questions) != 2 || got.Questions["model"] == nil || got.Questions["effort"] == nil || len(body) > cfg.DecisionMaxBytes {
			t.Fatal("model/effort questions or serialized budget do not match the shared decision contract")
		}
	}
	var inspected struct{ Data routing.Plan }
	if err := json.Unmarshal(runCLI(request, "call", "route.inspect", "--json", "-"), &inspected); err != nil {
		t.Fatal(err)
	}
	if inspected.Data.ModelID != "deep" || inspected.Data.EffectiveEffort != "high" || inspected.Data.Path != "jev_choice" {
		t.Fatalf("unexpected CLI inspection: %+v", inspected.Data)
	}
	checkDecision()
	select {
	case <-generations:
		t.Fatal("route.inspect performed generation")
	default:
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer inference-test")
	req.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("auto generation failed: %d %s", response.StatusCode, body)
	}
	checkDecision()
	select {
	case got := <-generations:
		if got.Model != "deep-up" || got.ReasoningEffort != "high" || !reflect.DeepEqual(got.Messages, messages) {
			t.Fatalf("generation did not preserve the original history or selected target: %+v", got)
		}
	default:
		t.Fatal("auto did not reach the generation backend")
	}
}
