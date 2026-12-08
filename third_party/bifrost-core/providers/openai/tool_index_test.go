package openai

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
)

func TestToolCallIndexPresence(t *testing.T) {
	for decoderName, decode := range map[string]func([]byte, any) error{"json": json.Unmarshal, "sonic": sonic.Unmarshal} {
		t.Run(decoderName, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				body    string
				present bool
				index   uint16
			}{
				{"omitted", `{"id":"a","function":{"name":"lookup","arguments":"{}"}}`, false, 0},
				{"zero", `{"index":0,"id":"a","function":{"arguments":"{}"}}`, true, 0},
				{"nonzero", `{"index":7,"function":{"arguments":"{}"}}`, true, 7},
				{"maximum", `{"index":65535,"function":{"arguments":"{}"}}`, true, 65535},
				{"null", `{"index":null,"function":{"arguments":"{}"}}`, true, 0},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var call schemas.ChatAssistantMessageToolCall
					if err := decode([]byte(tc.body), &call); err != nil {
						t.Fatal(err)
					}
					if call.IndexPresent != tc.present || call.Index != tc.index {
						t.Fatalf("index=%d present=%t, want index=%d present=%t", call.Index, call.IndexPresent, tc.index, tc.present)
					}
					wire, err := json.Marshal(call)
					if err != nil {
						t.Fatal(err)
					}
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(wire, &fields); err != nil {
						t.Fatal(err)
					}
					for key := range fields {
						if key != "index" && key != "id" && key != "type" && key != "function" && key != "extra_content" {
							t.Fatalf("internal index metadata leaked as %q", key)
						}
					}
				})
			}
			for _, index := range []string{`-1`, `65536`, `0.5`, `"0"`, `{}`} {
				var call schemas.ChatAssistantMessageToolCall
				if err := decode([]byte(`{"index":`+index+`}`), &call); err == nil {
					t.Fatalf("accepted invalid index %s", index)
				}
			}
			var reused schemas.ChatAssistantMessageToolCall
			if err := decode([]byte(`{"index":5,"id":"old","function":{"name":"lookup","arguments":"{}"},"extra_content":`+testExtraContent+`}`), &reused); err != nil {
				t.Fatal(err)
			}
			if err := decode([]byte(`{"function":{"arguments":"fragment"}}`), &reused); err != nil {
				t.Fatal(err)
			}
			if reused.IndexPresent || reused.Index != 0 || reused.ID != nil || reused.Function.Name != nil || len(reused.ExtraContent) != 0 || reused.Function.Arguments != "fragment" {
				t.Fatal("reused tool decode retained prior index or call metadata")
			}
		})
	}
}

func TestToolCallIndexPresenceStream(t *testing.T) {
	calls := []string{
		`{"id":"a","type":"function","function":{"name":"lookup","arguments":"{\"q\":"},"extra_content":` + testExtraContent + `}`,
		`{"id":"b","type":"function","function":{"name":"lookup","arguments":"{}"}}`,
		`{"id":"a","function":{"arguments":"\"a\"}"}}`,
		`{"index":5,"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}`,
		`{"index":5,"function":{"arguments":""},"extra_content":` + testExtraContent + `}`,
		`{"index":0,"function":{"arguments":"fragment"}}`,
	}
	var body strings.Builder
	for _, call := range calls {
		body.WriteString("data: {\"id\":\"c\",\"model\":\"upstream\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[" + call + "]}}]}\n\n")
	}
	body.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	provider := extraContentProvider(t, "text/event-stream", body.String())
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(5*time.Second))
	defer ctx.Cancel()
	hook := func(_ *schemas.BifrostContext, response *schemas.BifrostResponse, failure *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return response, failure
	}
	stream, failure := provider.ChatCompletionStream(ctx, hook, func(context.Context) {}, schemas.Key{}, extraContentRequest())
	if failure != nil {
		t.Fatalf("request failed: %v", failure)
	}
	var got []schemas.ChatAssistantMessageToolCall
	for frame := range stream {
		if frame.BifrostError != nil {
			t.Fatalf("stream failed: %v", frame.BifrostError)
		}
		if frame.BifrostChatResponse == nil {
			continue
		}
		for _, choice := range frame.BifrostChatResponse.Choices {
			if choice.ChatStreamResponseChoice != nil && choice.Delta != nil {
				got = append(got, choice.Delta.ToolCalls...)
			}
		}
	}
	if len(got) != len(calls) {
		t.Fatalf("received %d tool fragments, want %d", len(got), len(calls))
	}
	wantPresence := []bool{false, false, false, true, true, true}
	wantIndex := []uint16{0, 0, 0, 5, 5, 0}
	for i, call := range got {
		if call.IndexPresent != wantPresence[i] || call.Index != wantIndex[i] {
			t.Fatalf("fragment %d: index=%d present=%t", i, call.Index, call.IndexPresent)
		}
	}
	assertExtraContent(t, got[0], "extra_content")
	assertExtraContent(t, got[4], "extra_content")
	if len(got[1].ExtraContent) != 0 || got[2].ID == nil || *got[2].ID != "a" || got[2].Function.Name != nil || got[4].ID != nil {
		t.Fatal("stream changed independent call metadata or fragment shape")
	}
}
