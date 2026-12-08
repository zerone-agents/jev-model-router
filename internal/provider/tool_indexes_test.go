package provider

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func toolIndexFrame(t *testing.T, calls string) *schemas.BifrostChatResponse {
	t.Helper()
	var response schemas.BifrostChatResponse
	if err := json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"tool_calls":`+calls+`}}]}`), &response); err != nil {
		t.Fatal(err)
	}
	return &response
}

func TestToolIndexes(t *testing.T) {
	tests := []struct {
		name   string
		frames []string
		want   [][]uint16
	}{
		{"parallel missing indexes", []string{
			`[{"id":"first","function":{"name":"WebSearch","arguments":"{\"q\":\"a\"}"},"extra_content":{"google":{"thought_signature":"opaque"}}}]`,
			`[{"id":"second","function":{"name":"WebSearch","arguments":"{\"q\":\"b\"}"}}]`,
		}, [][]uint16{{0}, {1}}},
		{"explicit indexes preserved", []string{
			`[{"index":4,"id":"first"},{"index":2,"id":"second"}]`,
			`[{"index":2,"function":{"arguments":"fragment"}}]`,
		}, [][]uint16{{4, 2}, {2}}},
		{"reserve explicit indexes before assigning", []string{
			`[{"id":"first"},{"index":0,"id":"second"}]`,
		}, [][]uint16{{1, 0}}},
		{"ID follows its original call", []string{
			`[{"id":"first"},{"id":"second"}]`,
			`[{"id":"second","function":{"arguments":"fragment"}}]`,
			`[{"id":"first","extra_content":{"google":{"thought_signature":"opaque"}}}]`,
		}, [][]uint16{{0, 1}, {1}, {0}}},
		{"unique unidentified continuation", []string{
			`[{"id":"first"}]`,
			`[{"function":{"arguments":"fragment"}}]`,
		}, [][]uint16{{0}, {0}}},
		{"late ID on explicit index", []string{
			`[{"index":3,"function":{"name":"Web"}}]`,
			`[{"index":3,"id":"first","function":{"name":"Search"}}]`,
			`[{"id":"first","function":{"arguments":"{}"}}]`,
		}, [][]uint16{{3}, {3}, {3}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var state toolCallIndexes
			for i, raw := range tc.frames {
				response := toolIndexFrame(t, raw)
				before, _ := json.Marshal(response)
				if err := state.normalize(response); err != nil {
					t.Fatal(err)
				}
				var indexes []uint16
				for _, call := range response.Choices[0].Delta.ToolCalls {
					indexes = append(indexes, call.Index)
				}
				if !reflect.DeepEqual(indexes, tc.want[i]) {
					t.Fatalf("frame %d indexes %v, want %v", i, indexes, tc.want[i])
				}
				var original schemas.BifrostChatResponse
				_ = json.Unmarshal(before, &original)
				for j := range original.Choices[0].Delta.ToolCalls {
					original.Choices[0].Delta.ToolCalls[j].Index = indexes[j]
				}
				want, _ := json.Marshal(original)
				got, _ := json.Marshal(response)
				if string(want) != string(got) {
					t.Fatal("normalization changed fields other than tool index")
				}
			}
		})
	}
}

func TestToolIndexesRejectAmbiguousIdentity(t *testing.T) {
	for _, frames := range [][]string{
		{`[{"id":"first"},{"id":"second"}]`, `[{"function":{"arguments":"private-fragment"}}]`},
		{`[{"function":{"name":"lookup"}}]`},
		{`[{"index":0,"id":"first"}]`, `[{"index":0,"id":"second"}]`},
		{`[{"index":0,"id":"first"}]`, `[{"index":1,"id":"first"}]`},
		{`[{"index":0}]`, `[{"id":"unknown"}]`},
	} {
		var state toolCallIndexes
		var failed bool
		for _, raw := range frames {
			if err := state.normalize(toolIndexFrame(t, raw)); err != nil {
				if err.Error() != "upstream_error: ambiguous upstream tool call identity" {
					t.Fatalf("unexpected or unsanitized error: %v", err)
				}
				failed = true
				break
			}
		}
		if !failed {
			t.Fatal("ambiguous tool identity was accepted")
		}
	}
}

func TestToolIndexesChoicesAndLimits(t *testing.T) {
	t.Run("choices remain independent", func(t *testing.T) {
		var state toolCallIndexes
		response := toolIndexFrame(t, `[{"id":"same"}]`)
		other := toolIndexFrame(t, `[{"id":"same"}]`)
		other.Choices[0].Index = 1
		response.Choices = append(response.Choices, other.Choices...)
		if err := state.normalize(response); err != nil {
			t.Fatal(err)
		}
		for _, choice := range response.Choices {
			if choice.Delta.ToolCalls[0].Index != 0 {
				t.Fatal("one choice consumed another choice's tool index")
			}
		}
		if err := state.normalize(toolIndexFrame(t, `[{"index":0,"id":"different"}]`)); err == nil {
			t.Fatal("later explicit index reassigned an already emitted call")
		}
	})
	t.Run("bounded calls across choices", func(t *testing.T) {
		var state toolCallIndexes
		response := toolIndexFrame(t, `[]`)
		for i := 0; i < maxStreamToolCalls; i++ {
			response.Choices[0].Delta.ToolCalls = append(response.Choices[0].Delta.ToolCalls,
				schemas.ChatAssistantMessageToolCall{Index: uint16(i), IndexPresent: true})
		}
		if err := state.normalize(response); err != nil {
			t.Fatal(err)
		}
		overflow := toolIndexFrame(t, `[{"index":0,"id":"extra"}]`)
		overflow.Choices[0].Index = 1
		if err := state.normalize(overflow); err == nil {
			t.Fatal("new choice bypassed the stream call limit")
		}
	})
	t.Run("bounded retained ID bytes", func(t *testing.T) {
		var state toolCallIndexes
		response := toolIndexFrame(t, `[{"index":0,"id":"first"}]`)
		response.Choices[0].Delta.ToolCalls[0].ID = schemas.Ptr(strings.Repeat("a", maxStreamToolIDBytes))
		if err := state.normalize(response); err != nil {
			t.Fatal(err)
		}
		if err := state.normalize(toolIndexFrame(t, `[{"index":1,"id":"extra"}]`)); err == nil {
			t.Fatal("retained tool IDs exceeded the stream byte limit")
		}
	})
}
