package provider

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Tool identity is local to a choice in one stream. Keep state bounded even
// when an upstream emits arbitrarily many choices or unusually large IDs.
const maxStreamToolCalls = 1 << 16
const maxStreamToolIDBytes = 16 << 20

type toolCallIndexes struct {
	choices map[int]*choiceToolIndexes
	calls   int
	idBytes int
}

type choiceToolIndexes struct {
	byID         map[string]uint16
	byIndex      map[uint16]string
	next         int
	unidentified int
}

func (s *toolCallIndexes) normalize(response *schemas.BifrostChatResponse) error {
	// Reserve explicit indexes throughout the frame before assigning missing
	// ones. Otherwise an earlier index-less call could occupy a later valid index.
	for _, choice := range response.Choices {
		if choice.ChatStreamResponseChoice == nil || choice.Delta == nil || len(choice.Delta.ToolCalls) == 0 {
			continue
		}
		state := s.choice(choice.Index)
		for _, call := range choice.Delta.ToolCalls {
			if call.IndexPresent {
				if err := s.bind(state, call.Index, toolID(call)); err != nil {
					return err
				}
			}
		}
	}
	for _, choice := range response.Choices {
		if choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
			continue
		}
		for i := range choice.Delta.ToolCalls {
			call := &choice.Delta.ToolCalls[i]
			if call.IndexPresent {
				continue
			}
			state := s.choices[choice.Index]
			id := toolID(*call)
			if index, known := state.byID[id]; id != "" && known {
				call.Index = index
				continue
			}
			if id == "" {
				// No ID and no index is safe only when there is exactly one
				// existing call. A name is not an identity: parallel calls can
				// legitimately invoke the same function.
				if len(state.byIndex) != 1 {
					return ambiguousToolIdentity()
				}
				for index := range state.byIndex {
					call.Index = index
				}
				continue
			}
			if state.unidentified != 0 {
				// The new ID could belong to an earlier anonymous call.
				// It needs an explicit index to establish that association.
				return ambiguousToolIdentity()
			}
			for state.next < maxStreamToolCalls {
				if _, used := state.byIndex[uint16(state.next)]; !used {
					break
				}
				state.next++
			}
			if state.next == maxStreamToolCalls {
				return toolIdentityLimit()
			}
			index := uint16(state.next)
			if err := s.bind(state, index, id); err != nil {
				return err
			}
			state.next++
			call.Index = index
		}
	}
	return nil
}

func (s *toolCallIndexes) choice(index int) *choiceToolIndexes {
	if s.choices == nil {
		s.choices = make(map[int]*choiceToolIndexes)
	}
	if s.choices[index] == nil {
		s.choices[index] = &choiceToolIndexes{byID: make(map[string]uint16), byIndex: make(map[uint16]string)}
	}
	return s.choices[index]
}

func (s *toolCallIndexes) bind(state *choiceToolIndexes, index uint16, id string) error {
	previousID, occupied := state.byIndex[index]
	if occupied && previousID != "" && id != "" && previousID != id {
		return ambiguousToolIdentity()
	}
	if previousIndex, known := state.byID[id]; id != "" && known && previousIndex != index {
		return ambiguousToolIdentity()
	}
	if !occupied {
		if s.calls >= maxStreamToolCalls {
			return toolIdentityLimit()
		}
		s.calls++
		state.byIndex[index] = ""
		state.unidentified++
	}
	if id != "" && previousID == "" {
		if len(id) > maxStreamToolIDBytes-s.idBytes {
			return toolIdentityLimit()
		}
		s.idBytes += len(id)
		state.unidentified--
		state.byIndex[index] = id
		state.byID[id] = index
	}
	return nil
}

func toolID(call schemas.ChatAssistantMessageToolCall) string {
	if call.ID == nil {
		return ""
	}
	return *call.ID
}

func ambiguousToolIdentity() error {
	return routing.TemporaryUpstream(routing.Fail("upstream_error", "ambiguous upstream tool call identity"))
}

func toolIdentityLimit() error {
	return routing.TemporaryUpstream(routing.Fail("upstream_error", "upstream tool identity limit exceeded"))
}
