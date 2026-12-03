package provider

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestThoughtSignatureResponseRole(t *testing.T) {
	for _, field := range []string{"message", "delta"} {
		for _, role := range []string{"assistant", "user", "system", "tool", ""} {
			for _, carrier := range []string{"message", "tool"} {
				t.Run(field+"/"+role+"/"+carrier, func(t *testing.T) {
					message := map[string]any{"role": role, "content": "answer"}
					extra := map[string]any{"google": map[string]string{"thought_signature": "opaque"}}
					if carrier == "message" {
						message["extra_content"] = extra
					} else {
						message["tool_calls"] = []any{map[string]any{"id": "call", "type": "function", "function": map[string]string{"name": "lookup", "arguments": "{}"}, "extra_content": extra}}
					}
					if role == "" {
						delete(message, "role")
					}
					body, _ := json.Marshal(message)
					var response schemas.BifrostChatResponse
					if err := json.Unmarshal([]byte(fmt.Sprintf(`{"choices":[{"index":0,%q:%s}]}`, field, body)), &response); err != nil {
						t.Fatal(err)
					}
					_, err := completion(&response)
					valid := role == "assistant" || (field == "delta" && role == "")
					if (err == nil) != valid {
						t.Fatalf("signed response role accepted=%t, want %t: %v", err == nil, valid, err)
					}
				})
			}
		}
	}
}
