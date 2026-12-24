package routing

import (
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"strings"
	"testing"
)

func TestRevalidateToolTurn(t *testing.T) {
	for _, which := range []string{"hit", "single", "config_changed", "capacity", "privacy_restricted", "isolated", "capability", "effort_changed", "target_changed", "ambiguous", "signed", "signed_retry", "signed_conflict", "changed_during_check", "cleared"} {
		t.Run(which, func(t *testing.T) {
			s, _ := planFixture()
			for i := range s.Models {
				s.Models[i].Capabilities.Tools = true
			}
			s.Models[1].Location = "local"
			cache := reuse.New(reuse.DefaultConfig())
			signature := ""
			if strings.HasPrefix(which, "signed") {
				signature = `"extra_content":{"google":{"thought_signature":"opaque"}},`
			}
			prefix := `{"role":"user","content":"read"}`
			assistant := `{"role":"assistant",` + signature + `"tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{}"}}]}`
			publish := func(model string, version int64) {
				turn := cache.Begin(false)
				turn.Input([]byte(`{"messages":[`+prefix+`]}`), true, false)
				turn.Observe([]byte(`{"choices":[{"message":` + assistant + `,"finish_reason":"tool_calls"}]}`))
				turn.Complete(reuse.Decision{Model: model, Target: model, Version: version})
			}
			publish("a", s.Version)
			raw := []byte(`{"model":"auto","messages":[` + prefix + `,` + assistant + `,{"role":"tool","tool_call_id":"a","content":"ok"}]}`)
			var req Request
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatal(err)
			}
			turn := cache.Begin(false)
			turn.Input(raw, true, false)
			opts := PlanOptions{Turn: turn}
			var records []health.Record
			calls := 0
			p := counterPlanner(&calls)
			switch which {
			case "single":
				s.Models[1].Enabled = false
			case "config_changed":
				s.Version++
			case "capacity":
				p.Estimate = func(m Model, _ Request) (int64, bool, error) {
					if m.ID == "a" {
						return 11000, true, nil
					}
					return 1, true, nil
				}
			case "privacy_restricted":
				opts.LocalOnly = true
				opts.PrivacyChecked = true
				s.Privacy.Enabled = true
			case "isolated":
				records = []health.Record{{ID: "a", View: health.View{State: health.Isolated}}}
			case "capability":
				s.Models[0].Capabilities.Tools = false
			case "effort_changed":
				s.Models[0].Capabilities.Reasoning = []ReasoningCombination{{Effort: "low"}}
				s.Models[1].Enabled = false
			case "ambiguous", "signed_conflict":
				s.Version++
				publish("b", s.Version)
				s.Models[0].Enabled = false
				s.Models = append(s.Models, s.Models[1])
				s.Models[2].ID = "c"
			case "signed":
				s.Version++
				s.Models[0].Enabled = false
			case "changed_during_check", "cleared":
				paused, resume := make(chan struct{}), make(chan struct{})
				go func() {
					<-paused
					if which == "cleared" {
						cache.Clear()
					} else {
						publish("b", s.Version+1)
					}
					close(resume)
				}()
				p.Check = func(t Target, _ Request) error {
					if t.Model.ID == "a" {
						close(paused)
						<-resume
					}
					return nil
				}
			}
			p.Health = &HealthGate{Service: health.New(healthMemory{records}, health.DefaultPolicy(), nil), Prepare: func(_ context.Context, t Target) (Target, error) {
				id := t.Model.ID
				if which == "target_changed" {
					id += "2"
				}
				t.Prepared = testCredential(id)
				return t, nil
			}}
			run := func() (Plan, error) { return p.PlanWithOptions(context.Background(), s, req, nil, nil, opts) }
			plan, err := run()
			if which == "signed_retry" {
				if err != nil || plan.Path != "tool_continuation_reuse" {
					t.Fatal(err, plan)
				}
				opts.Retry = &RetryContext{ModelID: "a"}
				opts.ExcludedModelIDs = []string{"a"}
				plan, err = run()
			}
			if strings.HasPrefix(which, "signed") {
				if err == nil || calls != 0 {
					t.Fatal("signed migration", plan, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r := plan.Reuse
			switch which {
			case "hit", "single":
				if r.Status != "hit" || r.Saved != (which == "hit") || calls != 0 {
					t.Fatal(r, calls)
				}
			case "ambiguous", "changed_during_check":
				if r.Reason != "ambiguous" || calls != 1 {
					t.Fatal(r, calls)
				}
			case "cleared":
				if r.Status != "miss" || calls != 1 {
					t.Fatal(r, calls)
				}
			default:
				if r.Status != "invalidated" || r.Reason != which || plan.Path == "tool_continuation_reuse" {
					t.Fatal(r, plan)
				}
			}
		})
	}
}
