package provider

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestNativeCalibrationUsesCompleteInputCoverage(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		uncovered []string
	}{
		{"text", `{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"code {}"}]}]}`, nil},
		{"tools", `{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`, []string{"tool_definitions"}},
		{"history", `{"model":"auto","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"result"}]}]}`, []string{"tool_calls", "tool_results"}},
		{"image", `{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`, []string{"images"}},
		{"thinking", `{"model":"auto","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"history","signature":"signature"},{"type":"text","text":"hi"}]},{"role":"user","content":"continue"}]}`, []string{"unknown_input"}},
		{"cache", `{"model":"auto","max_tokens":16,"system":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`, []string{"unknown_input"}},
		{"structured", `{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false}}}}`, []string{"structured_output"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := PrepareMessages([]byte(tt.raw))
			if err != nil {
				t.Fatal(err)
			}
			target := nativeMessagesTarget()
			target.Model.ID = "n"
			target.Model.ProviderID = target.Provider.ID
			target.Model.Enabled = true
			target.Model.Capabilities = routing.Capabilities{ContextLimit: 100000, Tools: true, Images: true, StructuredOutput: true}
			target.Model.ContextCalibration = &routing.ContextCalibration{FactorBPS: 12500, Binding: target.CalibrationBinding(routing.NativeContextEstimatorVersion)}
			e, _, err := p.Estimate(target)
			if err != nil {
				t.Fatal(err)
			}
			if !e.CoverageKnown || !reflect.DeepEqual(e.UncoveredInputs, tt.uncovered) {
				t.Fatalf("full-input coverage lost: %+v want %v", e, tt.uncovered)
			}
			plan, err := (&routing.Planner{}).PlanPreparedWithEstimate(context.Background(), routing.Snapshot{Providers: []routing.Provider{target.Provider}, Models: []routing.Model{target.Model}}, p.Projection(), func(routing.Target) error { return nil }, p.Estimate)
			if err != nil {
				t.Fatal(err)
			}
			var b map[string]any
			wire, _ := json.Marshal(plan)
			json.Unmarshal(wire, &b)
			check := b["capacity_checks"].([]any)[0].(map[string]any)
			if len(tt.uncovered) == 0 {
				if check["factor_bps"] != float64(12500) {
					t.Fatal("native text not calibrated", check)
				}
			} else if check["calibration_skip_reason"] != "input_outside_calibration_coverage" {
				t.Fatal("native nontext was calibrated", check)
			}
		})
	}
}

func TestProjectionWithoutFullEstimateCannotActivateCalibration(t *testing.T) {
	p, err := PrepareMessages([]byte(`{"model":"auto","max_tokens":16,"system":[{"type":"text","text":"system","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	target := nativeMessagesTarget()
	target.Model.ID = "n"
	target.Model.ProviderID = target.Provider.ID
	target.Model.Enabled = true
	target.Model.Capabilities.ContextLimit = 100000
	target.Model.ContextCalibration = &routing.ContextCalibration{FactorBPS: 12500, Binding: target.CalibrationBinding(routing.ContextEstimatorVersion)}
	plan, err := (&routing.Planner{}).PlanPrepared(context.Background(), routing.Snapshot{Providers: []routing.Provider{target.Provider}, Models: []routing.Model{target.Model}}, p.Projection(), p.Check)
	if err != nil {
		t.Fatal(err)
	}
	d := plan.CapacityChecks[0]
	if d.FactorBPS != 10000 || d.CalibrationSkipReason != "input_outside_calibration_coverage" || !reflect.DeepEqual(d.UncoveredInputs, []string{"unknown_input"}) {
		t.Fatalf("decision-only projection certified full coverage: %+v", d)
	}
}
