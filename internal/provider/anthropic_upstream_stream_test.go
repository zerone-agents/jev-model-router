package provider

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func nativeFrame(typ, body string) string { return "event: " + typ + "\ndata: " + body + "\n\n" }
func nativeStart() string {
	return nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":10,"cache_read_input_tokens":20,"cache_creation_input_tokens":30,"output_tokens":0}}}`)
}
func nativeText() string {
	return nativeFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) + nativeFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`) + nativeFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)
}
func nativeEnd() string {
	return nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}`) + nativeFrame("message_stop", `{"type":"message_stop"}`)
}
func collectNative(t *testing.T, body string) ([]routing.Event, error) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, body)
	}))
	defer s.Close()
	r := TestRequest()
	r.Stream = true
	stream, e := generator(t).Stream(context.Background(), nativeTarget(s.URL), r)
	if e != nil {
		return nil, e
	}
	defer stream.Close()
	var events []routing.Event
	for {
		v, e := stream.Next(context.Background())
		if e == io.EOF {
			return events, nil
		}
		if e != nil {
			return events, e
		}
		events = append(events, v)
	}
}
func TestAnthropicUpstreamReaderBoundary(t *testing.T) {
	valid := nativeStart() + nativeText() + nativeEnd()
	for name, body := range map[string]string{
		"malformed_then_stop": nativeStart() + nativeFrame("content_block_delta", `{bad`) + nativeText() + nativeEnd(),
		"error_after_stop":    valid + nativeFrame("error", `{"type":"error","error":{"type":"overloaded_error","message":"private"}}`),
		"unknown":             nativeStart() + nativeFrame("future", `{"type":"future"}`) + nativeText() + nativeEnd(),
		"mismatch":            nativeStart() + nativeFrame("ping", `{"type":"message_stop"}`) + nativeText() + nativeEnd(),
		"partial":             valid + "data: {",
		"no_stop":             nativeStart() + nativeText(),
		"empty_event":         nativeStart() + "event: ping\n\n" + nativeText() + nativeEnd(),
		"oversize":            nativeStart() + nativeFrame("ping", `{"type":"ping","ignored":"`+strings.Repeat("x", 1024*1024)+`"}`) + nativeText() + nativeEnd(),
	} {
		t.Run(name, func(t *testing.T) {
			events, e := collectNative(t, body)
			if e == nil {
				t.Fatal("invalid stream succeeded")
			}
			for _, v := range events {
				for _, c := range v.Choices {
					if c.FinishReason != nil {
						t.Fatal("failure had successful terminal")
					}
				}
			}
		})
	}
}
func TestAnthropicUpstreamStreamUsageAndCancel(t *testing.T) {
	events, e := collectNative(t, nativeStart()+nativeText()+nativeEnd()+": trailing comment\n\n")
	if e != nil {
		t.Fatal(e)
	}
	finish := 0
	text := ""
	var usage *routing.Usage
	for _, v := range events {
		if v.Usage != nil {
			usage = v.Usage
		}
		for _, c := range v.Choices {
			if c.FinishReason != nil {
				finish++
			}
			if c.Delta != nil {
				text += strings.Trim(string(c.Delta.Content), `"`)
			}
		}
	}
	if finish != 1 || text != "hello" || usage == nil || usage.InputTokens != 60 || usage.OutputTokens != 7 {
		t.Fatalf("finish %d text %q usage %+v", finish, text, usage)
	}
}

func TestAnthropicUpstreamStreamIntegrity(t *testing.T) {
	tool := nativeFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c1","name":"lookup","input":{}}}`) + nativeFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`) + nativeFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}`) + nativeFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)
	toolEnd := strings.Replace(nativeEnd(), "end_turn", "tool_use", 1)
	thinking := nativeFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`) + nativeFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reason"}}`) + nativeFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`) + nativeFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"tool", tool + toolEnd, true},
		{"parallel", tool + strings.ReplaceAll(strings.ReplaceAll(tool, `"index":0`, `"index":1`), "c1", "c2") + toolEnd, true},
		{"thinking_text", thinking + strings.ReplaceAll(nativeText(), `"index":0`, `"index":1`) + nativeEnd(), true},
		{"text_thinking", nativeText() + strings.ReplaceAll(thinking, `"index":0`, `"index":1`) + nativeEnd(), true},
		{"duplicate_id", tool + strings.ReplaceAll(tool, `"index":0`, `"index":1`) + toolEnd, false},
		{"bad_index", strings.ReplaceAll(nativeText(), `"index":0`, `"index":1`) + nativeEnd(), false},
		{"broken_args", strings.Replace(tool, `\"x\"}`, `\"x\"`, 1) + toolEnd, false},
		{"thinking_tool", thinking + strings.ReplaceAll(tool, `"index":0`, `"index":1`) + toolEnd, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, e := collectNative(t, nativeStart()+tc.body)
			if (e == nil) != tc.ok {
				t.Fatalf("ok=%v error=%v", tc.ok, e)
			}
			if !tc.ok {
				for _, v := range events {
					for _, c := range v.Choices {
						if c.FinishReason != nil {
							t.Fatal("early terminal")
						}
					}
				}
			}
		})
	}
}
func TestAnthropicUpstreamCancelAfterStop(t *testing.T) {
	for _, afterStop := range []bool{false, true} {
		t.Run(fmt.Sprint(afterStop), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, nativeStart()+nativeText())
				if afterStop {
					fmt.Fprint(w, nativeEnd())
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			g := generator(t).(*bifrostGenerator)
			r := TestRequest()
			r.Stream = true
			stream, e := g.Stream(ctx, nativeTarget(s.URL), r)
			if e != nil {
				t.Fatal(e)
			}
			defer stream.Close()
			for {
				event, err := stream.Next(ctx)
				for _, c := range event.Choices {
					if c.FinishReason != nil {
						t.Fatal("timeout succeeded")
					}
				}
				if err != nil {
					if err == io.EOF {
						t.Fatal("timeout became EOF")
					}
					break
				}
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			for _, c := range g.clients {
				if c.active != 0 {
					t.Fatal("connection lease retained")
				}
			}
		})
	}
}

func TestAnthropicUpstreamReaderIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	bc := schemas.NewBifrostContext(context.Background(), time.Time{})
	defer bc.Cancel()
	timed, stop := providerUtils.NewIdleTimeoutReader(pr, pr, 30*time.Millisecond, bc)
	defer stop()
	reader := newAnthropicUpstreamReader(timed, &anthropicUpstreamValidation{})
	go func() { io.WriteString(pw, nativeStart()+nativeText()+nativeEnd()) }()
	for {
		_, _, e := reader.ReadEvent()
		if e != nil {
			var up *routing.UpstreamError
			if !errors.As(e, &up) || up.Status != 504 {
				t.Fatalf("idle error %v", e)
			}
			break
		}
	}
}

func TestAnthropicUpstreamCompressedStream(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprint(corrupt), func(t *testing.T) {
			var compressed bytes.Buffer
			zip := gzip.NewWriter(&compressed)
			fmt.Fprint(zip, nativeStart()+nativeText()+nativeEnd())
			if err := zip.Close(); err != nil {
				t.Fatal(err)
			}
			body := compressed.Bytes()
			if corrupt {
				body[len(body)-1] ^= 1
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Encoding", "gzip")
				w.Write(body)
			}))
			defer server.Close()
			r := TestRequest()
			r.Stream = true
			stream, err := generator(t).Stream(context.Background(), nativeTarget(server.URL), r)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			terminals := 0
			for {
				event, err := stream.Next(context.Background())
				for _, c := range event.Choices {
					if c.FinishReason != nil {
						terminals++
					}
				}
				if err == nil {
					continue
				}
				if corrupt {
					if err == io.EOF || terminals != 0 {
						t.Fatal("corrupt gzip accepted")
					}
				} else if err != io.EOF || terminals != 1 {
					t.Fatalf("terminals=%d error=%v", terminals, err)
				}
				break
			}
		})
	}
}

func TestNativeConflictingInputCannotTrainChat(t *testing.T) {
	for _, field := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		end := strings.Replace(nativeEnd(), `"output_tokens":7`, `"output_tokens":7,"`+field+`":2222`, 1)
		events, err := collectNative(t, nativeStart()+nativeText()+end)
		if err != nil || len(events) == 0 {
			t.Fatal(err)
		}
		u := events[len(events)-1].Usage
		if u == nil || !u.Unverified || u.InputTokens < 2222 {
			t.Fatal(field, u)
		}
	}
}

func TestNativeDuplicateUsageKeysCannotTrainChatSSE(t *testing.T) {
	validStart := nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":1111,"output_tokens":0,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0}}}}`)
	validEnd := nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`) + nativeFrame("message_stop", `{"type":"message_stop"}`)
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "message_start_dup_input",
			body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":9999,"input_tokens":1111,"output_tokens":0,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0}}}}`) + nativeText() + validEnd,
		},
		{
			name: "message_start_dup_cache_creation",
			body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":1111,"output_tokens":0,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":9999,"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0}}}}`) + nativeText() + validEnd,
		},
		{
			name: "message_start_dup_usage_obj",
			body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":9999,"output_tokens":0},"usage":{"input_tokens":1111,"output_tokens":0,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0}}}}`) + nativeText() + validEnd,
		},
		{
			name: "message_delta_dup_input",
			body: validStart + nativeText() + nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":9999,"input_tokens":1111,"output_tokens":1}}`) + nativeFrame("message_stop", `{"type":"message_stop"}`),
		},
		{
			name: "message_delta_dup_usage_then_null",
			body: validStart + nativeText() + nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":9999,"output_tokens":1},"usage":null}`) + nativeFrame("message_stop", `{"type":"message_stop"}`),
		},
		{
			name: "message_delta_dup_stop_reason",
			body: validStart + nativeText() + nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`) + nativeFrame("message_stop", `{"type":"message_stop"}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, err := collectNative(t, tc.body)
			if err != nil || len(events) == 0 {
				t.Fatalf("normal stream passthrough failed: %v", err)
			}
			u := events[len(events)-1].Usage
			if u == nil || u.InputTokens != 4111 || !u.Unverified {
				t.Fatalf("usage=%+v want InputTokens=4111 Unverified=true", u)
			}
		})
	}
}

func TestNativeBigModelZeroStartUsage(t *testing.T) {
	t.Run("positive", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			body   string
			input  int64
			output int64
		}{
			{
				name: "bigmodel_direct_capture_shape",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19,"cache_read_input_tokens":0,"server_tool_use":{"web_search_requests":0},"service_tier":"standard"}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				input:  931,
				output: 19,
			},
			{
				name: "intermediate_output_only_delta_then_input",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":5}}`) +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19,"cache_read_input_tokens":0}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				input:  931,
				output: 19,
			},
			{
				name: "zero_cache_fields_in_start",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":7,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				input:  931,
				output: 7,
			},
			{
				name: "100pct_cache_hit_omitted_input",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"cache_read_input_tokens":1000,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				input:  1000,
				output: 19,
			},
			{
				name: "cache_read_zero_omitted_input",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"cache_read_input_tokens":0,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				input:  0,
				output: 19,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				events, err := collectNative(t, tc.body)
				if err != nil || len(events) == 0 {
					t.Fatalf("stream failed: %v", err)
				}
				u := events[len(events)-1].Usage
				if u == nil || u.Unverified || u.InputTokens != tc.input || u.OutputTokens != tc.output || u.TotalTokens != tc.input+tc.output {
					t.Fatalf("usage=%+v want Input=%d Output=%d Unverified=false", u, tc.input, tc.output)
				}
			})
		}
	})

	t.Run("negative", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			body     string
			wantErr  bool
			wantZero bool
		}{
			{
				name: "start_100pct_cache_hit_conflict",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":1000}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "start_nonzero_output_conflict",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":5}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "start_nonzero_cache_creation_conflict",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":10}}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "two_deltas_conflict_931_then_0",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":931,"output_tokens":10}}`) +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":0,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "two_deltas_conflict_0_then_931",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":0,"output_tokens":10}}`) +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "second_message_start_rejected",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":931,"output_tokens":10}}`) +
					nativeFrame("message_start", `{"type":"message_start","message":{"id":"m2","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				wantErr: true,
			},
			{
				name: "start_zero_with_duplicate_key",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":999,"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "delta_with_duplicate_key",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":999,"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "only_zero_input_in_entire_stream",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
				wantZero: true,
			},
			{
				name: "cache_creation_null_keeps_200_unverified",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":19,"cache_creation":null}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "cache_creation_empty_keeps_200_unverified",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":19,"cache_creation":{}}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "two_deltas_conflict_931_then_932",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":931,"output_tokens":10}}`) +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":932,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "start_unknown_field_service_tier_conflict",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0,"service_tier":"standard"}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "start_zero_top_level_usage_present",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}},"usage":{"input_tokens":0,"output_tokens":0}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "start_zero_top_level_empty_usage_object",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}},"usage":{}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "start_zero_case_folded_top_level_usage",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}},"USAGE":{"input_tokens":500}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
			{
				name: "delta_null_input_tokens_conflict",
				body: nativeFrame("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"glm-5.3-flash","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					nativeText() +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":null,"output_tokens":5}}`) +
					nativeFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":931,"output_tokens":19}}`) +
					nativeFrame("message_stop", `{"type":"message_stop"}`),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				events, err := collectNative(t, tc.body)
				if tc.wantErr {
					if err == nil {
						t.Fatal("expected stream error for second message_start")
					}
					return
				}
				if err != nil || len(events) == 0 {
					t.Fatalf("unexpected stream error: %v", err)
				}
				u := events[len(events)-1].Usage
				if tc.wantZero {
					if u == nil || u.InputTokens != 0 {
						t.Fatalf("expected InputTokens=0, got %+v", u)
					}
					return
				}
				if u == nil || !u.Unverified {
					t.Fatalf("usage=%+v want Unverified=true", u)
				}
			})
		}
	})
}
