package inference

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestExactOverflowNeverGenerates(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		snap := routing.Snapshot{Providers: []routing.Provider{{ID: "p"}}, Models: []routing.Model{{ID: "a", ProviderID: "p", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 256000}}}}
		if mixed {
			snap.Models = append(snap.Models, routing.Model{ID: "b", ProviderID: "p", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 512000}})
		}
		svc := Service{Store: usageStore{snapshot: snap}, Planner: &routing.Planner{}}
		req := svc.Begin(context.Background(), "exact-overflow")
		r := routing.Request{Model: "auto", Messages: []routing.Message{{Role: "user", Content: json.RawMessage(`"hello"`)}}}
		err := req.Execute(r, func(routing.Target) error { return nil }, func(target routing.Target) (routing.ContextEstimate, bool, error) {
			if target.Model.ID == "a" {
				return routing.ContextEstimate{InputTokens: 260000, TotalTokens: 260000}, true, nil
			}
			return routing.ContextEstimate{InputTokens: 600000, TotalTokens: 600000}, false, nil
		}, "hello", func(context.Context, routing.Plan, int) AttemptResult {
			t.Fatal("exact overflow invoked generation")
			return AttemptResult{}
		})
		req.Finish(err)
		if err == nil {
			t.Fatal("exact overflow accepted")
		}
	}
}
