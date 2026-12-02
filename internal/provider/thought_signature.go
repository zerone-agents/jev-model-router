package provider

import (
	"encoding/json"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Validate before a typed projection or protocol converter can discard opaque
// continuation state. The response uses the same extension contract as history.
func checkThoughtSignatures(in *schemas.BifrostChatResponse, messagesConversion bool) error {
	check := func(extra json.RawMessage, role string, delta bool) error {
		if len(extra) == 0 {
			return nil
		}
		if messagesConversion {
			return routing.Fail("upstream_error", "upstream extra_content cannot be represented by the Messages converter; use Chat Completions")
		}
		if role != "assistant" && (!delta || role != "") {
			return routing.Fail("upstream_error", "upstream signed Chat metadata requires assistant role")
		}
		if contracts.Validate("chat.extra_content", extra) != nil {
			return routing.Fail("upstream_error", "upstream extra_content is outside the supported Chat signature schema")
		}
		return nil
	}
	for _, choice := range in.Choices {
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil && choice.Message.ChatAssistantMessage != nil {
			if err := check(choice.Message.ExtraContent, string(choice.Message.Role), false); err != nil {
				return err
			}
			for _, call := range choice.Message.ToolCalls {
				if err := check(call.ExtraContent, string(choice.Message.Role), false); err != nil {
					return err
				}
			}
		}
		if choice.ChatStreamResponseChoice != nil && choice.Delta != nil {
			role := ""
			if choice.Delta.Role != nil {
				role = *choice.Delta.Role
			}
			if err := check(choice.Delta.ExtraContent, role, true); err != nil {
				return err
			}
			for _, call := range choice.Delta.ToolCalls {
				if err := check(call.ExtraContent, role, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
