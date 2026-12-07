package state

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestAlwaysOnProviderReplacementAndReadback(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "external"
		if managed {
			name = "managed"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			cipher := cipherForTest(t)
			s, err := OpenWithCipher(path, time.Now, cipher)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			fields := map[string]any{"protocol": "openai", "thinking_format": "top_level", "chat_unsigned_thinking": true, "proxy_url": "http://proxy:7890"}
			if managed {
				fields["api_key"] = "thinking-format-test-key"
			}
			want := proxyApply(t, s, proxyCall(1, "create", fields))
			want.ThinkingFormat = "always_on"
			input, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			version := proxySnapshot(t, s).Version
			write := management.Call{CapabilityID: "providers.put", Input: input, ExpectedVersion: &version, IdempotencyKey: "always-on"}
			service := management.New(s, nil)
			first, err := service.Execute(context.Background(), "settings", write)
			if err != nil {
				t.Fatal(err)
			}
			assertReadback := func() {
				t.Helper()
				for _, id := range []string{"providers.get", "providers.list"} {
					input := json.RawMessage(`{}`)
					if id == "providers.get" {
						input = json.RawMessage(`{"id":"p"}`)
					}
					out, err := service.Execute(context.Background(), "settings", management.Call{CapabilityID: id, Input: input})
					if err != nil {
						t.Fatal(err)
					}
					var result struct {
						Resource routing.Provider
						Items    []routing.Provider
					}
					if err := json.Unmarshal(out.Data, &result); err != nil {
						t.Fatal(err)
					}
					got := result.Resource
					if id == "providers.list" {
						if len(result.Items) != 1 {
							t.Fatal("provider list changed")
						}
						got = result.Items[0]
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s lost provider fields: got %+v want %+v", id, got, want)
					}
				}
			}
			assertReadback()
			s.Close()
			s, err = OpenWithCipher(path, time.Now, cipher)
			if err != nil {
				t.Fatal(err)
			}
			service = management.New(s, nil)
			assertReadback()
			replay, err := service.Execute(context.Background(), "settings", write)
			if err != nil || replay.Meta.OperationID != first.Meta.OperationID {
				t.Fatal("restart lost idempotent replacement", err)
			}
			before := proxySnapshot(t, s)
			invalid := want
			invalid.Protocol = routing.ProtocolAnthropic
			input, _ = json.Marshal(invalid)
			_, err = service.Execute(context.Background(), "settings", management.Call{CapabilityID: "providers.put", Input: input, ExpectedVersion: &before.Version, IdempotencyKey: "reject-native"})
			if err == nil || !reflect.DeepEqual(proxySnapshot(t, s), before) {
				t.Fatal("native always-on declaration was accepted or changed configuration")
			}
		})
	}
}
