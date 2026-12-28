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
	"github.com/zerone-agents/jev-model-router/internal/health"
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

	// PR-2 enables Chat -> openai_responses and Responses -> openai.
	chatReq := TestRequest()
	if err := Check(respTarget, chatReq); err != nil {
		t.Fatalf("expected Chat Check to allow valid request to openai_responses target in PR-2, got %v", err)
	}
	if err := PrepareCheck(chatReq)(respTarget); err != nil {
		t.Fatalf("expected Chat PrepareCheck to allow valid request to openai_responses target in PR-2, got %v", err)
	}
	// encode() is only used for Chat/Anthropic wire encoding; openai_responses uses stream/completeChatViaResponses.
	bc := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer bc.Cancel()
	if _, err := encode(bc, respTarget, chatReq); err == nil {
		t.Fatal("expected Chat encode to reject openai_responses target")
	}

	// /v1/messages -> openai_responses enabled in P2 PR-2.
	msgPrep, err := PrepareMessages(json.RawMessage(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("PrepareMessages failed: %v", err)
	}
	if err := msgPrep.Check(respTarget); err != nil {
		t.Fatalf("expected Messages Check to allow valid request to openai_responses target in P2 PR-2, got %v", err)
	}

	// /v1/responses -> openai enabled in P1 PR-2; anthropic enabled in P2 PR-1.
	respPrep, err := PrepareResponses(json.RawMessage(`{"model":"m","input":"hi"}`))
	if err != nil {
		t.Fatalf("PrepareResponses failed: %v", err)
	}
	if err := respPrep.Check(chatTarget); err != nil {
		t.Fatalf("expected Responses Check to allow valid request to openai chat target in PR-2, got %v", err)
	}
	if err := respPrep.Check(anthTarget); err != nil {
		t.Fatalf("expected Responses Check to allow valid request to anthropic target in P2 PR-1, got %v", err)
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

func TestStreamResponsesCleanEOFAndSanitization(t *testing.T) {
	t.Run("trailing corrupt frame after response.completed fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"model\":\"upstream-resp\"}}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_1\",\"model\":\"upstream-resp\",\"status\":\"completed\"}}\n\n" +
				"event: trailing\ndata: {corrupt"))
		}))
		defer srv.Close()

		g, err := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		if err != nil {
			t.Fatalf("New generator failed: %v", err)
		}
		defer g.(*bifrostGenerator).Close()

		prep, _ := PrepareResponses(json.RawMessage(`{"model":"public-resp","input":"hi","stream":true}`))
		st, err := g.(*bifrostGenerator).StreamResponses(context.Background(), responsesTarget(srv.URL+"/v1"), prep)
		if err != nil {
			t.Fatalf("StreamResponses failed: %v", err)
		}
		defer st.Close()

		var sawErr bool
		var sawCompleted bool
		for {
			ev, err := st.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				sawErr = true
				break
			}
			if ev.Type == "response.completed" {
				sawCompleted = true
			}
		}
		if !sawErr || sawCompleted {
			t.Fatalf("expected error and no emitted response.completed on trailing corrupt frame, got sawErr=%v sawCompleted=%v", sawErr, sawCompleted)
		}
	})

	t.Run("mid-stream failed and error events redact secrets", func(t *testing.T) {
		const secret = "sk-secret-provider-key-999"
		for _, tc := range []struct {
			name string
			sse  string
		}{
			{
				name: "response.failed nested error",
				sse: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"delta\":\"hi\"}\n\n" +
					"event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_f\",\"model\":\"upstream-resp\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"leak " + secret + "\"}}}\n\n",
			},
			{
				name: "top-level error event",
				sse: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"delta\":\"hi\"}\n\n" +
					"event: error\ndata: {\"type\":\"error\",\"sequence_number\":1,\"error\":{\"code\":\"server_error\",\"message\":\"leak " + secret + "\"}}\n\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(tc.sse))
				}))
				defer srv.Close()

				g, err := New(func(string) ([]byte, error) { return []byte(secret), nil })
				if err != nil {
					t.Fatalf("New generator failed: %v", err)
				}
				defer g.(*bifrostGenerator).Close()

				prep, _ := PrepareResponses(json.RawMessage(`{"model":"public-resp","input":"hi","stream":true}`))
				st, err := g.(*bifrostGenerator).StreamResponses(context.Background(), responsesTarget(srv.URL+"/v1"), prep)
				if err != nil {
					t.Fatalf("StreamResponses failed: %v", err)
				}
				defer st.Close()

				var sawFailed bool
				for {
					ev, err := st.Next(context.Background())
					if err == io.EOF {
						break
					}
					if err != nil {
						if strings.Contains(err.Error(), secret) {
							t.Fatalf("stream error leaked secret: %v", err)
						}
						break
					}
					if strings.Contains(string(ev.Data), secret) {
						t.Fatalf("SSE event leaked secret: %s", string(ev.Data))
					}
					if ev.Type == "response.completed" {
						t.Fatalf("must not emit response.completed on failed stream")
					}
					if ev.Failed {
						sawFailed = true
						if ev.Err == nil {
							t.Fatalf("expected sanitized Err attached to failed event")
						}
					}
				}
				if !sawFailed {
					t.Fatalf("expected failed event")
				}
			})
		}
	})
}

func TestCompleteResponsesRejectsHTTP200StatusFailedBeforeHealth(t *testing.T) {
	const secret = "sk-secret-provider-key-999"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resp_bad","object":"response","model":"upstream-resp","status":"failed","error":{"code":"server_error","message":"boom ` + secret + `"}}`))
	}))
	defer srv.Close()

	g, err := New(func(string) ([]byte, error) { return []byte(secret), nil })
	if err != nil {
		t.Fatalf("New generator failed: %v", err)
	}
	bg := g.(*bifrostGenerator)
	defer bg.Close()

	var key [32]byte
	key[0] = 1
	hs := health.New(&observationStore{}, health.DefaultPolicy(), nil)
	bg.SetHealth(hs)

	tg, err := bg.Preparer(key)(context.Background(), responsesTarget(srv.URL+"/v1"))
	if err != nil {
		t.Fatalf("Preparer failed: %v", err)
	}
	defer tg.Prepared.Close()

	_, err = bg.CompleteResponses(context.Background(), tg, TestResponsesRequest(16))
	if err == nil {
		t.Fatal("expected HTTP 200 status:failed to return an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked secret: %v", err)
	}
	state, _ := hs.Get(tg.HealthIdentity())
	if state.State == health.Healthy {
		t.Fatalf("HTTP 200 status:failed must NOT mark target healthy, got %+v", state)
	}
}

func TestCompleteResponsesStrictShapeAndStatusValidation(t *testing.T) {
	rejectCases := []struct {
		name string
		body string
	}{
		{"empty object", `{}`},
		{"chat completion payload", `{"id":"chatcmpl-1","object":"chat.completion","model":"upstream-resp","choices":[]}`},
		{"status cancelled", `{"id":"resp_c","object":"response","model":"upstream-resp","status":"cancelled","output":[]}`},
		{"status in_progress", `{"id":"resp_p","object":"response","model":"upstream-resp","status":"in_progress","output":[]}`},
		{"status queued", `{"id":"resp_q","object":"response","model":"upstream-resp","status":"queued","output":[]}`},
		{"missing status", `{"id":"resp_m","object":"response","model":"upstream-resp","output":[]}`},
		{"missing output array", `{"id":"resp_o","object":"response","model":"upstream-resp","status":"completed"}`},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			g, err := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
			if err != nil {
				t.Fatalf("New generator failed: %v", err)
			}
			bg := g.(*bifrostGenerator)
			defer bg.Close()

			var key [32]byte
			key[0] = 2
			hs := health.New(&observationStore{}, health.DefaultPolicy(), nil)
			bg.SetHealth(hs)

			tg, err := bg.Preparer(key)(context.Background(), responsesTarget(srv.URL+"/v1"))
			if err != nil {
				t.Fatalf("Preparer failed: %v", err)
			}
			defer tg.Prepared.Close()

			if _, err = bg.CompleteResponses(context.Background(), tg, TestResponsesRequest(16)); err == nil {
				t.Fatalf("expected %s to fail validation", tc.name)
			}
			state, _ := hs.Get(tg.HealthIdentity())
			if state.State == health.Healthy {
				t.Fatalf("%s must NOT mark target healthy, got %+v", tc.name, state)
			}
		})
	}

	t.Run("valid status incomplete passes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_inc","object":"response","model":"upstream-resp","status":"incomplete","output":[],"incomplete_details":{"reason":"max_output_tokens"}}`))
		}))
		defer srv.Close()

		g, err := New(func(string) ([]byte, error) { return []byte("test-key"), nil })
		if err != nil {
			t.Fatalf("New generator failed: %v", err)
		}
		defer g.(*bifrostGenerator).Close()

		out, err := g.(*bifrostGenerator).CompleteResponses(context.Background(), responsesTarget(srv.URL+"/v1"), TestResponsesRequest(16))
		if err != nil {
			t.Fatalf("expected valid status:incomplete to pass, got %v", err)
		}
		if !strings.Contains(string(out), `"status":"incomplete"`) || !strings.Contains(string(out), `"model":"public-resp"`) {
			t.Fatalf("unexpected incomplete response: %s", string(out))
		}
	})
}
