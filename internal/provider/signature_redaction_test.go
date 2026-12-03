package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func redactionExtra(value string) *routing.GoogleExtraContent {
	return &routing.GoogleExtraContent{Google: routing.GoogleThoughtContent{ThoughtSignature: value}}
}

func signatureHistory(message, tool string) routing.Request {
	r := TestRequest()
	r.Messages = []routing.Message{
		{Role: "assistant", Content: json.RawMessage(`"prior"`), ExtraContent: redactionExtra(message)},
		{Role: "assistant", ToolCalls: []routing.ToolCall{{ID: "call1", Type: "function", Function: routing.CallFunction{Name: "lookup", Arguments: `{}`}, ExtraContent: redactionExtra(tool)}}},
		{Role: "tool", ToolCallID: "call1", Content: json.RawMessage(`"result"`)},
		{Role: "user", Content: json.RawMessage(`"continue"`)},
	}
	return r
}

func assertSignatureDiagnostics(t *testing.T, err error, signatures ...string) *routing.UpstreamError {
	t.Helper()
	var upstream *routing.UpstreamError
	if !errors.As(err, &upstream) || upstream.Details == nil {
		t.Fatalf("missing upstream details: %v", err)
	}
	for _, value := range []any{upstream, routing.Diagnose(err)} {
		body, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		for _, signature := range signatures {
			if strings.Contains(string(body), signature) || strings.Contains(string(body), base64.StdEncoding.EncodeToString([]byte(signature))) {
				t.Fatalf("signature leaked in diagnostics: %s", body)
			}
		}
	}
	return upstream
}

func TestSignatureDiagnosticsHistoryEcho(t *testing.T) {
	message, tool := "opaqueContinuationToken", "opaqueToolContinuationToken"
	for _, mode := range []string{"json", "stream-http-error", "stream-event-error"} {
		t.Run(mode, func(t *testing.T) {
			errorBody, _ := json.Marshal(map[string]any{"error": map[string]any{
				"message": "Invalid value " + message + " and " + tool + " at assistant history; key",
				"type":    message, "code": tool, "param": message,
				"encoded": base64.StdEncoding.EncodeToString([]byte(tool)),
			}, "request_id": message})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Request-ID", tool)
				if mode == "stream-event-error" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", errorBody)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				_, _ = w.Write(errorBody)
			}))
			defer server.Close()
			g := generator(t)
			request := signatureHistory(message, tool)
			before, _ := json.Marshal(request)
			var err error
			if mode == "json" {
				_, err = g.Complete(context.Background(), target(server.URL), request)
			} else {
				request.Stream = true
				var stream routing.EventStream
				stream, err = g.Stream(context.Background(), target(server.URL), request)
				if err == nil {
					defer stream.Close()
					_, err = stream.Next(context.Background())
				}
			}
			upstream := assertSignatureDiagnostics(t, err, message, tool)
			if upstream.Details.RequestID != "" || upstream.ReportedCode != "" {
				t.Fatalf("echoed identifier retained: %+v", upstream)
			}
			encoded, _ := json.Marshal(upstream.Details)
			if !strings.Contains(string(encoded), "Invalid value") || strings.Contains(string(encoded), "; key") {
				t.Fatalf("ordinary prose or credential redaction changed: %s", encoded)
			}
			request.Stream = false
			after, _ := json.Marshal(request)
			if string(before) != string(after) {
				t.Fatal("signature collection changed the original request")
			}
		})
	}
}

func TestSignatureDiagnosticsObservedStreamEcho(t *testing.T) {
	message, tool := "newMessageOpaqueToken", "newToolOpaqueToken"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"extra_content\":{\"google\":{\"thought_signature\":%q}}}}]}\n\n", message)
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"},\"extra_content\":{\"google\":{\"thought_signature\":%q}}}]}}]}\n\n", tool)
		fmt.Fprintf(w, "data: {\"error\":{\"message\":\"Invalid value %s or %s\",\"code\":%q}}\n\n", message, tool, tool)
	}))
	defer server.Close()
	r := TestRequest()
	r.Stream = true
	stream, err := generator(t).Stream(context.Background(), target(server.URL), r)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var received []string
	for {
		var event routing.Event
		event, err = stream.Next(context.Background())
		if err != nil {
			break
		}
		for _, choice := range event.Choices {
			if choice.Delta == nil {
				continue
			}
			if extra := choice.Delta.ExtraContent; extra != nil {
				received = append(received, extra.Google.ThoughtSignature)
			}
			for _, call := range choice.Delta.ToolCalls {
				if call.ExtraContent != nil {
					received = append(received, call.ExtraContent.Google.ThoughtSignature)
				}
			}
		}
	}
	assertSignatureDiagnostics(t, err, message, tool)
	if len(received) != 2 || received[0] != message || received[1] != tool {
		t.Fatalf("response signatures changed: %q", received)
	}
}

func TestSignatureDiagnosticsLimits(t *testing.T) {
	for _, kind := range []string{"count", "bytes"} {
		t.Run(kind, func(t *testing.T) {
			r := TestRequest()
			if kind == "count" {
				for i := 0; i <= signatureRedactionCountLimit; i++ {
					r.Messages = append(r.Messages, routing.Message{ExtraContent: redactionExtra(fmt.Sprintf("opaque%03d", i))})
				}
			} else {
				r.Messages[0].ExtraContent = redactionExtra(strings.Repeat("x", signatureRedactionBytesLimit+1))
			}
			ctx := withSignatureRedaction(context.Background(), r)
			details := sanitizeProviderUpstream(ctx, `{"error":{"message":"untracked opaque064"}}`)
			addUpstreamRequestID(ctx, details, map[string]string{"x-request-id": "opaque064"})
			if !details.Truncated || details.RequestID != "" || strings.Contains(fmt.Sprint(details.Body), "opaque064") {
				t.Fatalf("overflow did not fail closed: %+v", details)
			}
			if secrets, overflow := upstreamRedactionSecrets(ctx); !overflow || len(secrets) != 0 {
				t.Fatal("overflow retained an incomplete redaction set")
			}
		})
	}
	// A duplicate does not consume the byte budget twice; both boundaries fit.
	r := TestRequest()
	r.Messages[0].ExtraContent = redactionExtra(strings.Repeat("x", signatureRedactionBytesLimit))
	r.Messages = append(r.Messages, r.Messages[0])
	if secrets, overflow := upstreamRedactionSecrets(withSignatureRedaction(context.Background(), r)); overflow || len(secrets) != 2 {
		t.Fatal("inclusive byte boundary or duplicate tracking failed")
	}
}

func TestSignatureDiagnosticsOverlappingValues(t *testing.T) {
	r := signatureHistory("credentialOpaqueSuffix", "OpaqueSuffix")
	ctx := withSignatureRedaction(context.WithValue(context.Background(), upstreamSecretKey{}, "credential"), r)
	details := sanitizeProviderUpstream(ctx, `{"error":{"message":"credentialOpaqueSuffix"}}`)
	envelope := details.Body.(map[string]any)
	if envelope["error"].(map[string]any)["message"] != "[REDACTED]" {
		t.Fatalf("partial redaction retained an opaque suffix: %+v", details)
	}
}

func TestSignatureDiagnosticsReaderPreservesFramesAndFailsClosed(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	defer ctx.Cancel()
	state := &signatureRedaction{}
	ctx.SetValue(signatureRedactionKey{}, state)
	var body strings.Builder
	var frames []string
	for i := 0; i <= signatureRedactionCountLimit; i++ {
		frames = append(frames, fmt.Sprintf(`{"choices":[{"delta":{"extra_content":{"google":{"thought_signature":"newOpaque%03d"}}}}]}`, i))
	}
	frames = append(frames, `{"error":{"message":"Invalid value newOpaque064","type":"rate_limit_error"}}`)
	for _, frame := range frames {
		fmt.Fprintf(&body, "data: %s\n\n", frame)
	}
	captured := &capturedError{}
	reader := &errorDataReader{SSEDataReader: providerUtils.GetSSEDataReader(nil, strings.NewReader(body.String())), state: captured, ctx: ctx, signatures: state}
	for i, want := range frames {
		got, err := reader.ReadDataLine()
		if err != nil || string(got) != want {
			t.Fatalf("frame %d changed: %s, %v", i, got, err)
		}
	}
	if _, err := reader.ReadDataLine(); err != io.EOF {
		t.Fatalf("terminal changed: %v", err)
	}
	upstream := assertSignatureDiagnostics(t, captured.err, "newOpaque064")
	if !upstream.Details.Truncated || upstream.ReportedCode != "" {
		t.Fatalf("stream overflow not fail closed: %+v", upstream)
	}
}
