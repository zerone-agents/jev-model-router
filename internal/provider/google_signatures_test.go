package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const googleTestSignature = `opaque+/= signature\nnot-decoded`

func googleTestExtra() json.RawMessage {
	b, _ := json.Marshal(map[string]any{"google": map[string]string{"thought_signature": googleTestSignature}})
	return b
}

func googleTestJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func googleTestFields(t *testing.T, value any) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(googleTestJSON(t, value), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func googleTestAssertExtra(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var got, want any
	_ = json.Unmarshal(raw, &got)
	_ = json.Unmarshal(googleTestExtra(), &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Google signature changed: got %s want %s", raw, googleTestExtra())
	}
}

func googleTestCall(id, arguments string, signed bool) map[string]any {
	call := map[string]any{"id": id, "type": "function", "function": map[string]string{"name": "lookup", "arguments": arguments}}
	if signed {
		call["extra_content"] = googleTestExtra()
	}
	return call
}

func googleTestRequest(t *testing.T, messages []any, streaming bool) routing.Request {
	t.Helper()
	return req(t, string(googleTestJSON(t, map[string]any{
		"model": "fast", "messages": messages, "stream": streaming, "reasoning_effort": "high",
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]string{"type": "string"}}}}}},
	})))
}

// Use the emitted assistant message as the next request's history, so this
// catches both response loss and request/schema or final-wire conversion loss.
func TestGoogleSignaturesJSONRoundTrip(t *testing.T) {
	for _, kind := range []string{"text", "metadata_only", "null_content", "parallel_tools"} {
		t.Run(kind, func(t *testing.T) {
			assistant := map[string]any{"role": "assistant", "content": "answer", "extra_content": googleTestExtra()}
			finish := "stop"
			switch kind {
			case "metadata_only":
				delete(assistant, "content")
			case "null_content":
				assistant["content"] = nil
			}
			if kind == "parallel_tools" {
				delete(assistant, "extra_content")
				assistant["content"] = nil
				assistant["tool_calls"] = []any{googleTestCall("a", `{"q":"one"}`, true), googleTestCall("b", `{"q":"two"}`, false)}
				finish = "tool_calls"
			}
			var calls atomic.Int32
			wire := make(chan map[string]json.RawMessage, 2)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				wire <- body
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "signed", "choices": []any{map[string]any{"index": 0, "message": assistant, "finish_reason": finish}}})
				} else {
					fmt.Fprint(w, success)
				}
			}))
			defer s.Close()
			g := generator(t)
			messages := []any{map[string]string{"role": "user", "content": "look up both"}}
			out, err := g.Complete(context.Background(), reasoningTarget(s.URL), googleTestRequest(t, messages, false))
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Choices) != 1 || out.Choices[0].Message == nil {
				t.Fatalf("missing assistant message: %+v", out)
			}
			message := googleTestFields(t, out.Choices[0].Message)
			if kind != "parallel_tools" {
				googleTestAssertExtra(t, message["extra_content"])
			} else {
				var toolCalls []map[string]json.RawMessage
				_ = json.Unmarshal(message["tool_calls"], &toolCalls)
				if len(toolCalls) != 2 {
					t.Fatalf("parallel tool calls changed: %s", message["tool_calls"])
				}
				googleTestAssertExtra(t, toolCalls[0]["extra_content"])
				if toolCalls[1]["extra_content"] != nil || toolCalls[0]["index"] != nil || toolCalls[1]["index"] != nil {
					t.Fatal("signature or stream index copied to another historical call")
				}
			}
			messages = append(messages, message)
			if kind != "parallel_tools" {
				messages = append(messages, map[string]string{"role": "user", "content": "continue"})
			} else {
				messages = append(messages, map[string]string{"role": "tool", "tool_call_id": "a", "content": "one"}, map[string]string{"role": "tool", "tool_call_id": "b", "content": "two"})
			}
			if _, err = g.Complete(context.Background(), reasoningTarget(s.URL), googleTestRequest(t, messages, false)); err != nil {
				t.Fatal("signed continuation failed:", err)
			}
			<-wire
			second := <-wire
			var history []map[string]json.RawMessage
			_ = json.Unmarshal(second["messages"], &history)
			if len(history) != len(messages) || string(second["reasoning_effort"]) != `"high"` {
				t.Fatalf("history/effort changed: %s", second)
			}
			var before, after any
			_ = json.Unmarshal(googleTestJSON(t, assistant), &before)
			_ = json.Unmarshal(googleTestJSON(t, history[1]), &after)
			// Null content and the SDK's history index are equivalent carriers.
			if kind == "parallel_tools" || kind == "null_content" {
				delete(before.(map[string]any), "content")
				delete(after.(map[string]any), "content")
			}
			if kind == "parallel_tools" {
				for _, call := range after.(map[string]any)["tool_calls"].([]any) {
					delete(call.(map[string]any), "index")
				}
			}
			if !reflect.DeepEqual(before, after) || calls.Load() != 2 {
				t.Fatalf("signed history altered on actual upstream wire: %s", history[1])
			}
		})
	}
}

func TestGoogleSignaturesStreamRoundTrip(t *testing.T) {
	// The signature arrives separately from both the ID and argument fragments;
	// the second parallel tool must not inherit the first one's signature.
	deltas := []string{
		`{"role":"assistant","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}},{"index":1,"id":"b","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`,
		`{"tool_calls":[{"index":0,"function":{"arguments":"\"one\"}"}}]}`,
		`{"tool_calls":[{"index":0,"extra_content":` + string(googleTestExtra()) + `}]}`,
		`{"content":"","extra_content":` + string(googleTestExtra()) + `}`,
	}
	var calls atomic.Int32
	wire := make(chan map[string]json.RawMessage, 2)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		wire <- body
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			for _, delta := range deltas {
				fmt.Fprintf(w, "data: {\"id\":\"signed\",\"choices\":[{\"index\":0,\"delta\":%s}]}\n\n", delta)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer s.Close()
	g := generator(t)
	messages := []any{map[string]string{"role": "user", "content": "lookup both"}}
	stream, err := g.Stream(context.Background(), reasoningTarget(s.URL), googleTestRequest(t, messages, true))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	assembled := map[int]map[string]any{}
	var messageExtra json.RawMessage
	finished, toolSignatureFrames, messageSignatureFrames := false, 0, 0
	for {
		event, err := stream.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, choice := range event.Choices {
			if choice.FinishReason != nil && *choice.FinishReason == "tool_calls" {
				finished = true
			}
			if choice.Delta == nil {
				continue
			}
			delta := googleTestFields(t, choice.Delta)
			if extra := delta["extra_content"]; extra != nil {
				googleTestAssertExtra(t, extra)
				messageExtra = extra
				messageSignatureFrames++
			}
			var fragments []map[string]json.RawMessage
			_ = json.Unmarshal(delta["tool_calls"], &fragments)
			for _, fragment := range fragments {
				var index int
				if err := json.Unmarshal(fragment["index"], &index); err != nil {
					t.Fatal("stream tool index missing:", err)
				}
				call := assembled[index]
				if call == nil {
					call = map[string]any{"function": map[string]string{}}
					assembled[index] = call
				}
				for _, key := range []string{"id", "type"} {
					if fragment[key] != nil {
						call[key] = fragment[key]
					}
				}
				var function map[string]string
				_ = json.Unmarshal(fragment["function"], &function)
				stored := call["function"].(map[string]string)
				if function["name"] != "" {
					stored["name"] = function["name"]
				}
				stored["arguments"] += function["arguments"]
				if extra := fragment["extra_content"]; extra != nil {
					googleTestAssertExtra(t, extra)
					if index != 0 || function["arguments"] != "" {
						t.Fatal("signature moved to another call or frame")
					}
					call["extra_content"] = extra
					toolSignatureFrames++
				}
			}
		}
	}
	if !finished || toolSignatureFrames != 1 || messageSignatureFrames != 1 || len(assembled) != 2 {
		t.Fatalf("finished=%t tool signature frames=%d message signature frames=%d calls=%d", finished, toolSignatureFrames, messageSignatureFrames, len(assembled))
	}
	if assembled[0]["function"].(map[string]string)["arguments"] != `{"q":"one"}` || assembled[1]["extra_content"] != nil {
		t.Fatal("parallel fragments altered")
	}
	message := map[string]any{"role": "assistant", "content": "", "extra_content": messageExtra, "tool_calls": []any{assembled[0], assembled[1]}}
	messages = append(messages, message, map[string]string{"role": "tool", "tool_call_id": "a", "content": "one"}, map[string]string{"role": "tool", "tool_call_id": "b", "content": "two"})
	secondStream, err := g.Stream(context.Background(), reasoningTarget(s.URL), googleTestRequest(t, messages, true))
	if err != nil {
		t.Fatal("signed stream continuation failed:", err)
	}
	defer secondStream.Close()
	secondFinished := false
	for {
		event, err := secondStream.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, choice := range event.Choices {
			secondFinished = secondFinished || (choice.FinishReason != nil && *choice.FinishReason == "stop")
		}
	}
	<-wire
	second := <-wire
	var history []map[string]json.RawMessage
	_ = json.Unmarshal(second["messages"], &history)
	if !secondFinished || len(history) != 4 || calls.Load() != 2 || string(second["reasoning_effort"]) != `"high"` {
		t.Fatalf("second turn incomplete: %s", second)
	}
	googleTestAssertExtra(t, history[1]["extra_content"])
	var toolCalls []map[string]json.RawMessage
	_ = json.Unmarshal(history[1]["tool_calls"], &toolCalls)
	googleTestAssertExtra(t, toolCalls[0]["extra_content"])
	if toolCalls[1]["extra_content"] != nil {
		t.Fatal("unsigned parallel call acquired a signature")
	}
}

func TestGoogleSignaturesRejectNativeTranslation(t *testing.T) {
	for _, kind := range []string{"message", "tool"} {
		t.Run(kind, func(t *testing.T) {
			message := map[string]any{"role": "assistant", "content": "answer"}
			messages := []any{message}
			if kind == "message" {
				message["extra_content"] = googleTestExtra()
			} else {
				message["tool_calls"] = []any{googleTestCall("a", `{}`, true)}
				messages = append(messages, map[string]string{"role": "tool", "tool_call_id": "a", "content": "result"})
			}
			r := googleTestRequest(t, messages, false)
			if err := Check(reasoningTarget("https://example.invalid"), r); err != nil {
				t.Fatal("Chat history unexpectedly rejected:", err)
			}
			target := nativeTarget("https://example.invalid")
			for _, err := range []error{Check(target, r), PrepareCheck(r)(target)} {
				var known *routing.Error
				if !errors.As(err, &known) || known.Code != "unsupported_request" || !strings.Contains(err.Error(), "extra_content") || strings.Contains(err.Error(), googleTestSignature) {
					t.Fatalf("native translation must reject opaque Google signatures safely: %v", err)
				}
			}
		})
	}
}

func TestGoogleSignaturesMessagesResponseRejectsLoss(t *testing.T) {
	for _, kind := range []string{"message", "tool"} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", kind, streaming), func(t *testing.T) {
				message := map[string]any{"role": "assistant", "content": "answer", "extra_content": googleTestExtra()}
				finish := "stop"
				if kind == "tool" {
					delete(message, "extra_content")
					message["tool_calls"] = []any{googleTestCall("a", `{}`, true)}
					finish = "tool_calls"
				}
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						if kind == "tool" {
							message["tool_calls"].([]any)[0].(map[string]any)["index"] = 0
						}
						frame := map[string]any{"id": "signed", "choices": []any{map[string]any{"index": 0, "delta": message, "finish_reason": finish}}}
						b, _ := json.Marshal(frame)
						fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
					} else {
						_ = json.NewEncoder(w).Encode(map[string]any{"id": "signed", "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}})
					}
				}))
				defer s.Close()
				body := fmt.Sprintf(`{"model":"fast","max_tokens":1024,"stream":%t,"messages":[{"role":"user","content":"lookup"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`, streaming)
				p, err := PrepareMessages(json.RawMessage(body))
				if err != nil {
					t.Fatal(err)
				}
				g := generator(t).(*bifrostGenerator)
				if streaming {
					var stream MessageStream
					stream, err = g.StreamMessages(context.Background(), target(s.URL), p)
					if err == nil {
						defer stream.Close()
						for err == nil {
							_, err = stream.Next(context.Background())
						}
					}
				} else {
					_, err = g.CompleteMessages(context.Background(), target(s.URL), p)
				}
				var known *routing.Error
				if !errors.As(err, &known) || known.Code != "upstream_error" || !strings.Contains(err.Error(), "extra_content") || strings.Contains(err.Error(), googleTestSignature) {
					t.Fatalf("Messages conversion silently lost Google signature: %v", err)
				}
			})
		}
	}
}

func TestGoogleSignaturesRejectMalformedUpstreamMetadata(t *testing.T) {
	for _, extra := range []string{
		`null`,
		`{}`,
		`{"google":{"thought_signature":17}}`,
		`{"google":{"thought_signature":"DO_NOT_ECHO","other":"DO_NOT_ECHO"}}`,
		`{"vendor":{"thought_signature":"DO_NOT_ECHO"}}`,
	} {
		for _, kind := range []string{"message", "tool"} {
			for _, streaming := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", extra, kind, streaming), func(t *testing.T) {
					message := map[string]any{"role": "assistant", "content": "answer", "extra_content": json.RawMessage(extra)}
					finish := "stop"
					if kind == "tool" {
						delete(message, "extra_content")
						call := googleTestCall("a", `{}`, false)
						call["extra_content"] = json.RawMessage(extra)
						if streaming {
							call["index"] = 0
						}
						message["tool_calls"] = []any{call}
						finish = "tool_calls"
					}
					s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						field := "message"
						if streaming {
							field = "delta"
							w.Header().Set("Content-Type", "text/event-stream")
						}
						b, _ := json.Marshal(map[string]any{"id": "signed", "choices": []any{map[string]any{"index": 0, field: message, "finish_reason": finish}}})
						if streaming {
							fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
						} else {
							_, _ = w.Write(b)
						}
					}))
					defer s.Close()
					g := generator(t)
					r := googleTestRequest(t, []any{map[string]string{"role": "user", "content": "lookup"}}, streaming)
					var err error
					if streaming {
						var stream routing.EventStream
						stream, err = g.Stream(context.Background(), reasoningTarget(s.URL), r)
						if err == nil {
							defer stream.Close()
							for err == nil {
								_, err = stream.Next(context.Background())
							}
						}
					} else {
						_, err = g.Complete(context.Background(), reasoningTarget(s.URL), r)
					}
					var known *routing.Error
					if !errors.As(err, &known) || known.Code != "upstream_error" || !strings.Contains(err.Error(), "extra_content") || strings.Contains(err.Error(), "DO_NOT_ECHO") {
						t.Fatalf("malformed metadata accepted, discarded or echoed: %v", err)
					}
				})
			}
		}
	}
}
