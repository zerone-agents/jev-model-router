package routing

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func calibratedFixture() (Snapshot, Request) {
	s, r := planFixture()
	s.Providers[0].BaseURL = "https://example.com/v1"
	s.Models[0].Capabilities = Capabilities{ContextLimit: 256000, Tools: true, Images: true, StructuredOutput: true}
	s.Models[1].Capabilities = Capabilities{ContextLimit: 1000000, Tools: true, Images: true, StructuredOutput: true}
	s.Models[0].ContextCalibration = &ContextCalibration{FactorBPS: 12500, Binding: (Target{Provider: s.Providers[0], Model: s.Models[0]}).CalibrationBinding(ContextEstimatorVersion)}
	r.Messages = []Message{{Role: "system", Content: json.RawMessage(`""`)}, {Role: "user"}}
	r.Messages[1].Content, _ = json.Marshal(strings.Repeat("x", 959549))
	r.Options = map[string]json.RawMessage{"max_completion_tokens": json.RawMessage(`8192`)}
	return s, r
}
func TestCalibrationFiltersBeforeDecision(t *testing.T) {
	s, r := calibratedFixture()
	calls := 0
	p, err := counterPlanner(&calls).Plan(context.Background(), s, r)
	if err != nil || calls != 0 || !reflect.DeepEqual(p.CandidateIDs, []string{"b"}) {
		t.Fatalf("calibration did not exclude small model: %+v %v calls=%d", p, err, calls)
	}
	if len(r.Messages) != 2 || len(r.Messages[1].Content) != 959551 {
		t.Fatal("generation input truncated")
	}
}
func TestCalibrationControlsAndFallback(t *testing.T) {
	for _, mode := range []string{"fit", "unconfigured", "exact", "explicit", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			s, r := calibratedFixture()
			calls := 0
			planner := counterPlanner(&calls)
			switch mode {
			case "fit":
				r.Messages[1].Content = json.RawMessage(`"short"`)
			case "unconfigured":
				s.Models[0].ContextCalibration = nil
			case "exact":
				planner.Estimate = func(Model, Request) (int64, bool, error) { return 248088, true, nil }
			case "explicit":
				r.Model = "a"
			case "fallback":
				s.Models = s.Models[:1]
			}
			p, err := planner.Plan(context.Background(), s, r)
			if err != nil || p.ModelID != "a" {
				t.Fatalf("%+v %v", p, err)
			}
			if mode == "fallback" && p.Path != "context_estimate_fallback" {
				t.Fatal("calibrated overflow did not retain fallback", p.Path)
			}
			if mode == "explicit" && (p.ContextEstimate != nil || calls != 0) {
				t.Fatal("explicit selection estimated or decided")
			}
		})
	}
}
func TestCalibrationCoverageFromCompleteChat(t *testing.T) {
	variants := []struct {
		name, content string
		change        func(*Request)
		excluded      bool
	}{
		{name: "text-blocks", content: `[{"type":"text","text":"code and JSON"}]`, excluded: true},
		{name: "code-json", content: `"func main() {} {\"data\":1}"`, excluded: true},
		{name: "image", content: `[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`},
		{name: "tools", change: func(r *Request) {
			r.Tools = []Tool{{Type: "function", Function: Function{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}}
		}},
		{name: "history", change: func(r *Request) {
			r.Messages = append(r.Messages, Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "c", Type: "function", Function: CallFunction{Name: "read", Arguments: "{}"}}}}, Message{Role: "tool", ToolCallID: "c", Content: json.RawMessage(`"result"`)})
		}},
		{name: "choice", change: func(r *Request) {
			r.Tools = []Tool{{Type: "function", Function: Function{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}}
			r.Options["tool_choice"] = json.RawMessage(`"auto"`)
		}},
		{name: "structured", change: func(r *Request) { r.Options["response_format"] = json.RawMessage(`{"type":"json_object"}`) }},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			s, r := calibratedFixture()
			s.Models[0].Capabilities.ContextLimit = 257000
			if v.content != "" {
				r.Messages = append(r.Messages, Message{Role: "user", Content: json.RawMessage(v.content)})
			}
			if v.change != nil {
				v.change(&r)
			}
			calls := 0
			p, err := counterPlanner(&calls).Plan(context.Background(), s, r)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"a", "b"}
			if v.excluded {
				want = []string{"b"}
			}
			if !reflect.DeepEqual(p.CandidateIDs, want) {
				t.Fatalf("coverage lost: got %v want %v", p.CandidateIDs, want)
			}
		})
	}
}

func TestGoogleSignatureDisablesTextCalibration(t *testing.T) {
	for _, history := range []string{
		`{"role":"assistant","content":"answer","extra_content":{"google":{"thought_signature":"signed"}}}`,
		`{"role":"assistant","content":null,"extra_content":{"google":{"thought_signature":"signed"}}}`,
		`{"role":"assistant","extra_content":{"google":{"thought_signature":"signed"}}}`,
		`{"role":"assistant","tool_calls":[{"id":"call","type":"function","function":{"name":"read","arguments":"{}"},"extra_content":{"google":{"thought_signature":"signed"}}}]}`,
	} {
		var request Request
		if err := json.Unmarshal([]byte(`{"model":"auto","messages":[`+history+`]}`), &request); err != nil {
			t.Fatal(err)
		}
		coverage := ChatCalibrationCoverage(request)
		if !strings.Contains(strings.Join(coverage, ","), "unknown_input") {
			t.Fatalf("signature retained pure-text coverage: %v", coverage)
		}
	}

	snapshot, request := calibratedFixture()
	var history Message
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":"answer","extra_content":{"google":{"thought_signature":"signed"}}}`), &history); err != nil {
		t.Fatal(err)
	}
	request.Messages = append(request.Messages, history)
	calls := 0
	plan, err := counterPlanner(&calls).Plan(context.Background(), snapshot, request)
	if err != nil || !reflect.DeepEqual(plan.CandidateIDs, []string{"a", "b"}) {
		t.Fatalf("signature used unverified text calibration: %+v %v", plan, err)
	}
	if len(plan.CapacityChecks) != 2 || plan.CapacityChecks[0].CalibrationSkipReason != "input_outside_calibration_coverage" ||
		!reflect.DeepEqual(plan.CapacityChecks[0].UncoveredInputs, []string{"unknown_input"}) || plan.CapacityChecks[0].FactorBPS != 10000 {
		t.Fatalf("signature calibration skip was not explained: %+v", plan.CapacityChecks)
	}
}
func TestExact260kNeverReentersFallback(t *testing.T) {
	for _, mode := range []string{"sole", "larger", "mixed_overflow"} {
		t.Run(mode, func(t *testing.T) {
			s, r := calibratedFixture()
			calls := 0
			planner := counterPlanner(&calls)
			if mode == "sole" {
				s.Models = s.Models[:1]
			}
			estimator := func(target Target) (ContextEstimate, bool, error) {
				if target.Model.ID == "a" {
					return ContextEstimate{Method: "trusted", InputTokens: 260000, TotalTokens: 260000}, true, nil
				}
				units := int64(260000)
				if mode == "mixed_overflow" {
					units = 2000000
				}
				return ContextEstimate{Method: ContextEstimatorVersion, InputTokens: units, TotalTokens: units}, false, nil
			}
			p, err := planner.PlanPreparedWithEstimate(context.Background(), s, r, func(Target) error { return nil }, estimator)
			if calls != 0 {
				t.Fatal("exact overflow reached decision")
			}
			if mode == "larger" {
				if err != nil || !reflect.DeepEqual(p.CandidateIDs, []string{"b"}) {
					t.Fatalf("%+v %v", p, err)
				}
			} else if err == nil || len(p.CandidateIDs) != 0 {
				t.Fatalf("overflow reentered: %+v %v", p, err)
			}
		})
	}
}

func TestCalibrationDiagnosticsAndInactiveBindings(t *testing.T) {
	for _, reason := range []string{"", "binding_mismatch", "estimator_version_mismatch", "input_outside_calibration_coverage"} {
		t.Run(reason, func(t *testing.T) {
			s, r := calibratedFixture()
			if reason == "binding_mismatch" {
				s.Models[0].ContextCalibration.Binding.Endpoint = "https://old.example/v1"
			}
			if reason == "estimator_version_mismatch" {
				s.Models[0].ContextCalibration.Binding.EstimatorVersion = "retired"
			}
			if reason == "input_outside_calibration_coverage" {
				r.Tools = []Tool{{Type: "function", Function: Function{Name: "f", Parameters: json.RawMessage(`{"type":"object"}`)}}}
			}
			calls := 0
			p, err := counterPlanner(&calls).Plan(context.Background(), s, r)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.CapacityChecks) != 2 {
				t.Fatalf("missing excluded/admitted diagnostics: %+v", p)
			}
			d := p.CapacityChecks[0]
			if d.CalibrationSkipReason != reason {
				t.Fatalf("wrong skip reason: %+v", d)
			}
			if reason == "" {
				if d.BaseInputTokens != 239896 || d.AdjustedInputTokens != 299870 || d.OutputReserve != 8192 || d.TotalTokens != 308062 || d.FactorBPS != 12500 || d.Outcome != "excluded" {
					t.Fatalf("output reserve multiplied or incorrect rounding: %+v", d)
				}
			} else if d.FactorBPS != 10000 || d.AdjustedInputTokens != d.BaseInputTokens || d.Outcome != "admitted" {
				t.Fatalf("inactive calibration applied: %+v", d)
			}
		})
	}
}
func TestCalibrationCoverageCategories(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Request)
		want   []string
	}{
		{"call", func(r *Request) {
			r.Messages = append(r.Messages, Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "c"}}})
		}, []string{"tool_calls"}},
		{"result", func(r *Request) {
			r.Messages = append(r.Messages, Message{Role: "tool", Content: json.RawMessage(`"result"`)})
		}, []string{"tool_results"}},
		{"choice", func(r *Request) { r.Options["tool_choice"] = json.RawMessage(`"none"`) }, []string{"tool_choice"}},
		{"unknown", func(r *Request) { r.Messages[0].Content = json.RawMessage(`[{"type":"future"}]`) }, []string{"unknown_input"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, r := planFixture()
			r.Options = map[string]json.RawMessage{}
			tt.change(&r)
			if got := ChatCalibrationCoverage(r); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}
