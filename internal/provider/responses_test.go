package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func responsesTarget(url string) routing.Target {
	return routing.Target{
		Provider: routing.Provider{ID: "p-resp", BaseURL: url, SecretRef: "env:TEST_KEY", Protocol: routing.ProtocolOpenAIResponses},
		Model:    routing.Model{ID: "public-resp", ProviderID: "p-resp", UpstreamName: "upstream-resp", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000, Tools: true, Images: true, StructuredOutput: true}},
	}
}

func TestPrepareResponsesValidationAndStatelessRejections(t *testing.T) {
	t.Run("duplicate top-level and nested keys rejected", func(t *testing.T) {
		for _, raw := range []string{
			`{"model":"m","model":"m2","input":"hi"}`,
			`{"model":"m","input":"hi","metadata":{"a":1,"a":2}}`,
		} {
			_, err := PrepareResponses(json.RawMessage(raw))
			var rErr *routing.Error
			if !errors.As(err, &rErr) || rErr.Code != "invalid_request" {
				t.Fatalf("expected invalid_request for %s, got %v", raw, err)
			}
		}
	})

	t.Run("stateful and unsupported fields return unsupported_request", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"store true", `{"model":"m","input":"hi","store":true}`},
			{"previous_response_id", `{"model":"m","input":"hi","previous_response_id":"resp_123"}`},
			{"conversation string", `{"model":"m","input":"hi","conversation":"conv_123"}`},
			{"conversation object", `{"model":"m","input":"hi","conversation":{"id":"conv_123"}}`},
			{"item_reference in input", `{"model":"m","input":[{"type":"item_reference","id":"item_1"}]}`},
			{"background true", `{"model":"m","input":"hi","background":true}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := PrepareResponses(json.RawMessage(tc.body))
				var rErr *routing.Error
				if !errors.As(err, &rErr) || rErr.Code != "unsupported_request" {
					t.Fatalf("expected unsupported_request, got %v", err)
				}
			})
		}
	})

	t.Run("nativeBody forces store false and preserves exact numbers", func(t *testing.T) {
		raw := `{"model":"public-resp","input":"hi","temperature":0.10000000000000000555,"text":{"format":{"type":"json_schema","name":"s","schema":{"type":"object","properties":{"n":{"minimum":9007199254740993}}}}}}`
		prep, err := PrepareResponses(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("PrepareResponses failed: %v", err)
		}
		out, err := prep.nativeBody(responsesTarget("http://127.0.0.1"))
		if err != nil {
			t.Fatalf("nativeBody failed: %v", err)
		}
		s := string(out)
		if !strings.Contains(s, `"store":false`) {
			t.Fatalf("expected forced store:false, got %s", s)
		}
		if !strings.Contains(s, `"model":"upstream-resp"`) {
			t.Fatalf("expected rewritten model, got %s", s)
		}
		if !strings.Contains(s, `9007199254740993`) {
			t.Fatalf("expected exact large integer preserved, got %s", s)
		}
		if !strings.Contains(s, `0.10000000000000000555`) {
			t.Fatalf("expected exact decimal preserved, got %s", s)
		}
	})
}

func TestResponsesProjectionSanitizesSensitiveContent(t *testing.T) {
	raw := `{
		"model":"auto",
		"instructions":"Be concise.",
		"input":[
			{"role":"user","content":[
				{"type":"input_text","text":"Check this image"},
				{"type":"input_image","image_url":"data:image/png;base64,SUPER_SECRET_IMAGE_BYTES"}
			]},
			{"type":"reasoning","encrypted_content":"ENCRYPTED_CIPHERTEXT_SECRET","summary":[{"type":"summary_text","text":"SECRET_REASONING_SUMMARY"}]},
			{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"secret\":\"TOOL_ARG_SECRET\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"TOOL_RESULT_SECRET"}
		],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],
		"text":{"format":{"type":"json_object"}},
		"reasoning":{"effort":"high"}
	}`
	prep, err := PrepareResponses(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("PrepareResponses failed: %v", err)
	}
	proj := prep.Projection()
	encoded, _ := json.Marshal(proj)
	s := string(encoded)
	for _, secret := range []string{"SUPER_SECRET_IMAGE_BYTES", "ENCRYPTED_CIPHERTEXT_SECRET", "SECRET_REASONING_SUMMARY", "TOOL_ARG_SECRET", "TOOL_RESULT_SECRET"} {
		if strings.Contains(s, secret) {
			t.Fatalf("projection leaked secret %q: %s", secret, s)
		}
	}
	if !strings.Contains(s, "Check this image") || !strings.Contains(s, "Be concise.") {
		t.Fatalf("projection missing safe text: %s", s)
	}
	if !routing.RequiresTools(proj) || !routing.HasImages(proj) || !routing.RequiresStructuredOutput(proj) {
		t.Fatalf("expected tools/images/structured output capability flags set, got tools=%v images=%v struct=%v",
			routing.RequiresTools(proj), routing.HasImages(proj), routing.RequiresStructuredOutput(proj))
	}
	if !proj.AutoEffortBlocked {
		t.Fatalf("expected AutoEffortBlocked when caller sets reasoning.effort")
	}
}

func TestBidirectionalProtocolIsolation(t *testing.T) {
	respTarget := responsesTarget("http://127.0.0.1")
	chatTarget := routing.Target{
		Provider: routing.Provider{ID: "p-chat", Protocol: routing.ProtocolOpenAI},
		Model:    routing.Model{ID: "m-chat", ProviderID: "p-chat", UpstreamName: "gpt-4o", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000}},
	}
	anthTarget := routing.Target{
		Provider: routing.Provider{ID: "p-anth", Protocol: routing.ProtocolAnthropic},
		Model:    routing.Model{ID: "m-anth", ProviderID: "p-anth", UpstreamName: "claude", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 128000}},
	}

	// /v1/chat/completions -> openai_responses
	chatReq := TestRequest()
	if err := Check(respTarget, chatReq); err == nil {
		t.Fatal("expected Chat Check to reject openai_responses target")
	}
	if err := PrepareCheck(chatReq)(respTarget); err == nil {
		t.Fatal("expected Chat PrepareCheck to reject openai_responses target")
	}
	bc := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer bc.Cancel()
	if _, err := encode(bc, respTarget, chatReq); err == nil {
		t.Fatal("expected Chat encode to reject openai_responses target")
	}

	// /v1/messages -> openai_responses
	msgPrep, err := PrepareMessages(json.RawMessage(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("PrepareMessages failed: %v", err)
	}
	if err := msgPrep.Check(respTarget); err == nil {
		t.Fatal("expected Messages Check to reject openai_responses target")
	}

	// /v1/responses -> openai and anthropic
	respPrep, err := PrepareResponses(json.RawMessage(`{"model":"m","input":"hi"}`))
	if err != nil {
		t.Fatalf("PrepareResponses failed: %v", err)
	}
	if err := respPrep.Check(chatTarget); err == nil {
		t.Fatal("expected Responses Check to reject openai chat target")
	}
	if err := respPrep.Check(anthTarget); err == nil {
		t.Fatal("expected Responses Check to reject anthropic target")
	}
	if err := respPrep.Check(respTarget); err != nil {
		t.Fatalf("expected Responses Check to allow openai_responses target, got %v", err)
	}
}

func TestCompleteResponsesNativePassthroughForcesStoreFalse(t *testing.T) {
	var calls atomic.Int32
	var capturedPath string
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		capturedPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","model":"upstream-resp","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":3}}`))
	}))
	defer srv.Close()

	g, err := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
	if err != nil {
		t.Fatalf("New generator failed: %v", err)
	}
	defer g.(*bifrostGenerator).Close()

	prep, err := PrepareResponses(json.RawMessage(`{"model":"public-resp","input":"hello"}`))
	if err != nil {
		t.Fatalf("PrepareResponses failed: %v", err)
	}
	out, err := g.(*bifrostGenerator).CompleteResponses(context.Background(), responsesTarget(srv.URL+"/v1"), prep)
	if err != nil {
		t.Fatalf("CompleteResponses failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}
	if capturedPath != "/v1/responses" {
		t.Fatalf("expected path /v1/responses, got %q", capturedPath)
	}
	if store, ok := capturedBody["store"].(bool); !ok || store {
		t.Fatalf("expected outbound store===false, got %#v", capturedBody["store"])
	}
	if capturedBody["model"] != "upstream-resp" {
		t.Fatalf("expected outbound model upstream-resp, got %#v", capturedBody["model"])
	}
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("unmarshal response failed: %v", err)
	}
	if resp["model"] != "public-resp" {
		t.Fatalf("expected rewritten response model public-resp, got %#v", resp["model"])
	}
}
