package routing

import (
	"context"
	"encoding/json"
	"testing"
)

func TestStoreFieldCompatibility(t *testing.T) {
	for _, raw := range []string{
		`{"model":"auto","messages":[{"role":"user","content":"hi"}],"store":false}`,
		`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`,
	} {
		var r Request
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		if err := ValidateRequest(r); err != nil {
			t.Fatalf("store:false rejected: %v", err)
		}
	}
	var r Request
	_ = json.Unmarshal([]byte(`{"model":"auto","messages":[{"role":"user","content":"hi"}],"store":true}`), &r)
	if err := ValidateRequest(r); err == nil {
		t.Fatal("store:true accepted")
	} else if SafeErrorField(err) != "store" {
		t.Fatalf("error field = %q, want store", SafeErrorField(err))
	}
	// Unknown fields remain strict.
	_ = json.Unmarshal([]byte(`{"model":"auto","messages":[{"role":"user","content":"hi"}],"stores":false}`), &r)
	if err := ValidateRequest(r); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestAutoEffortCeilingForPiDefault(t *testing.T) {
	s, _ := planFixture()
	s.Models[0].Capabilities.Reasoning = []ReasoningCombination{{Effort: "low"}, {Effort: "medium"}, {Effort: "high"}}
	var r Request
	if err := json.Unmarshal([]byte(`{"model":"auto","messages":[{"role":"user","content":"hi"}],"store":false,"reasoning_effort":"medium"}`), &r); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRequest(r); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p := Planner{Decider: chooseFunc(func(_ context.Context, _ DecisionConfig, in DecisionInput) (Decision, error) {
		calls++
		if _, ok := in.Request.Options["reasoning_effort"]; ok {
			t.Error("caller ceiling leaked into decider request")
		}
		return Decision{ModelID: "a", Effort: "high"}, nil
	})}
	plan, err := p.Plan(context.Background(), s, r)
	if err != nil || plan.EffectiveEffort != "medium" {
		t.Fatalf("ceiling medium: effort=%q err=%v", plan.EffectiveEffort, err)
	}
	// Lower automatic choice is retained (ceiling, not fixed manual effort).
	p.Decider = chooseFunc(func(_ context.Context, _ DecisionConfig, _ DecisionInput) (Decision, error) {
		return Decision{ModelID: "a", Effort: "low"}, nil
	})
	plan, err = p.Plan(context.Background(), s, r)
	if err != nil || plan.EffectiveEffort != "low" {
		t.Fatalf("lower choice retained: effort=%q err=%v", plan.EffectiveEffort, err)
	}
	if calls != 1 {
		t.Fatalf("decider calls = %d", calls)
	}

	// A selected model without declared effort levels must not inherit the ceiling.
	s.Models = s.Models[:1]
	s.Models[0].Capabilities.Reasoning = nil
	p.Decider = nil
	plan, err = p.Plan(context.Background(), s, r)
	if err != nil || plan.EffectiveEffort != "" {
		t.Fatalf("unconfigured model: effort=%q err=%v", plan.EffectiveEffort, err)
	}
	out := WithEffectiveEffort(r, plan.EffectiveEffort)
	if out.Options["reasoning_effort"] != nil || r.Options["reasoning_effort"] == nil {
		t.Fatalf("ceiling leaked to unconfigured model or mutated caller: %v", out.Options)
	}
}
