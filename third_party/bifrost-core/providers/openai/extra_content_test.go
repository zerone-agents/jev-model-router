package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const testExtraContent = `{"google":{"thought_signature":"opaque+/=signature"},"future":{"revision":9007199254740993}}`

func assertExtraContent(t *testing.T, value any, path ...string) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range path {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatal(err)
		}
		body = fields[key]
	}
	var got, want map[string]json.RawMessage
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("missing or invalid extra content: %q: %v", body, err)
	}
	if err := json.Unmarshal([]byte(testExtraContent), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata changed: got %s, want %s", body, testExtraContent)
	}
}

func TestMessageExtraContentRoundTrip(t *testing.T) {
	for _, content := range []string{`"answer"`, `null`} {
		t.Run(content, func(t *testing.T) {
			body := []byte(`{"role":"assistant","content":` + content + `,"extra_content":` + testExtraContent + `}`)
			// The response decoder must retain metadata even when it is the only
			// populated assistant field (no tools, reasoning, or visible text).
			var message schemas.ChatMessage
			if err := json.Unmarshal(body, &message); err != nil {
				t.Fatal(err)
			}
			assertExtraContent(t, message, "extra_content")

			var replay OpenAIMessage
			if err := json.Unmarshal(body, &replay); err != nil {
				t.Fatal(err)
			}
			converted := ConvertOpenAIMessagesToBifrostMessages([]OpenAIMessage{replay})
			assertExtraContent(t, converted[0], "extra_content")
			wire := ConvertBifrostMessagesToOpenAIMessages(converted)
			assertExtraContent(t, wire[0], "extra_content")
			assertExtraContent(t, replay, "extra_content")
		})
	}
	var ordinary schemas.ChatMessage
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":"plain"}`), &ordinary); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(ordinary)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	if _, ok := fields["extra_content"]; ok {
		t.Fatal("ordinary response acquired metadata")
	}
}

func extraContentProvider(t *testing.T, contentType, body string) *OpenAIProvider {
	t.Helper()
	// Exercise real request/response decoding without binding a network port.
	client := &fasthttp.Client{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	client.Dial = func(string) (net.Conn, error) {
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			_ = remote.SetDeadline(time.Now().Add(5 * time.Second))
			request, err := http.ReadRequest(bufio.NewReader(remote))
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, request.Body)
			_ = request.Body.Close()
			_, _ = fmt.Fprintf(remote, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", contentType, len(body), body)
		}()
		return local, nil
	}
	t.Cleanup(client.CloseIdleConnections)
	return &OpenAIProvider{client: client, streamingClient: client, networkConfig: schemas.NetworkConfig{BaseURL: "http://upstream.invalid"}, logger: extraContentLogger{}}
}

func extraContentRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "upstream", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}}}, Params: &schemas.ChatParameters{}}
}

func TestMessageExtraContentJSONResponse(t *testing.T) {
	body := `{"id":"c","object":"chat.completion","model":"upstream","choices":[{"index":0,"message":{"role":"assistant","content":"answer","extra_content":` + testExtraContent + `},"finish_reason":"stop"}]}`
	provider := extraContentProvider(t, "application/json", body)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(5*time.Second))
	defer ctx.Cancel()
	response, failure := provider.ChatCompletion(ctx, schemas.Key{}, extraContentRequest())
	if failure != nil {
		t.Fatalf("request failed: %v", failure)
	}
	assertExtraContent(t, response.Choices[0].Message, "extra_content")
}

func TestMessageExtraContentOnlyStreamFrames(t *testing.T) {
	body := ""
	for _, delta := range []string{
		`{"role":"assistant"}`,
		`{"content":"answer"}`,
		`{"content":"","extra_content":` + testExtraContent + `}`,
		`{"extra_content":` + testExtraContent + `}`,
	} {
		body += "data: {\"id\":\"c\",\"model\":\"upstream\",\"choices\":[{\"index\":0,\"delta\":" + delta + "}]}\n\n"
	}
	body += "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	provider := extraContentProvider(t, "text/event-stream", body)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(5*time.Second))
	defer ctx.Cancel()
	hook := func(_ *schemas.BifrostContext, response *schemas.BifrostResponse, failure *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return response, failure
	}
	stream, failure := provider.ChatCompletionStream(ctx, hook, func(context.Context) {}, schemas.Key{}, extraContentRequest())
	if failure != nil {
		t.Fatalf("request failed: %v", failure)
	}
	var metadataFrames int
	var terminal bool
	for frame := range stream {
		if frame.BifrostError != nil {
			t.Fatalf("stream failed: %v", frame.BifrostError)
		}
		if frame.BifrostChatResponse == nil {
			continue
		}
		for _, choice := range frame.BifrostChatResponse.Choices {
			terminal = terminal || choice.FinishReason != nil
			if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && len(choice.Delta.ExtraContent) > 0 {
				assertExtraContent(t, choice.Delta, "extra_content")
				metadataFrames++
			}
		}
	}
	if metadataFrames != 2 || !terminal {
		t.Fatalf("stream lost metadata or terminal: metadata frames=%d terminal=%v", metadataFrames, terminal)
	}
}

type extraContentLogger struct{}

func (extraContentLogger) Debug(string, ...any)                   {}
func (extraContentLogger) Info(string, ...any)                    {}
func (extraContentLogger) Warn(string, ...any)                    {}
func (extraContentLogger) Error(string, ...any)                   {}
func (extraContentLogger) Fatal(string, ...any)                   {}
func (extraContentLogger) SetLevel(schemas.LogLevel)              {}
func (extraContentLogger) SetOutputType(schemas.LoggerOutputType) {}
func (extraContentLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}
