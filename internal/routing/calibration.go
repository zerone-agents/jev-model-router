package routing

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
)

const ContextEstimatorVersion = "semantic_bytes_v1"
const NativeContextEstimatorVersion = "native_messages_bytes_v1"

// ContextCalibration contains an operator-validated factor and its evidence scope.
// It never changes exact counts, explicit selection, or the request sent upstream.
type ContextCalibration struct {
	FactorBPS int64              `json:"factor_bps"`
	Binding   CalibrationBinding `json:"binding"`
}

// JSON Schema integers include decimal and exponential spellings. Decode the
// bounded factor without rejecting mathematically equivalent client payloads.
func (c *ContextCalibration) UnmarshalJSON(raw []byte) error {
	var value struct {
		Factor  json.Number        `json:"factor_bps"`
		Binding CalibrationBinding `json:"binding"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	factor, err := value.Factor.Float64()
	if err != nil || factor < 10000 || factor > 40000 || math.Trunc(factor) != factor {
		return errors.New("invalid calibration factor")
	}
	*c = ContextCalibration{FactorBPS: int64(factor), Binding: value.Binding}
	return nil
}

type CalibrationBinding struct {
	ProviderID       string           `json:"provider_id"`
	UpstreamName     string           `json:"upstream_name"`
	Endpoint         string           `json:"endpoint"`
	Protocol         ProviderProtocol `json:"protocol"`
	EstimatorVersion string           `json:"estimator_version"`
	Coverage         string           `json:"coverage"`
}

// Endpoint is the API prefix used by generation, without trailing separators.
func (p Provider) Endpoint() string { return strings.TrimRight(p.BaseURL, "/") }

func (t Target) CalibrationBinding(estimator string) CalibrationBinding {
	return CalibrationBinding{ProviderID: t.Provider.ID, UpstreamName: t.Model.UpstreamName, Endpoint: t.Provider.Endpoint(), Protocol: t.Provider.EffectiveProtocol(), EstimatorVersion: estimator, Coverage: "text_only"}
}
func CurrentContextEstimator(version string) bool {
	return version == ContextEstimatorVersion || version == NativeContextEstimatorVersion
}
func (c ContextCalibration) Matches(t Target) bool {
	return c.Binding == t.CalibrationBinding(c.Binding.EstimatorVersion)
}

// adjustInputTokens rounds upward without overflowing the multiplication.
// Splitting the quotient avoids saturating cases whose final quotient still fits.
func adjustInputTokens(input, factorBPS int64) int64 {
	if input <= 0 {
		return 0
	}
	if factorBPS < 10000 || factorBPS > 40000 {
		return input
	}
	whole, remainder := input/10000, input%10000
	if whole > math.MaxInt64/factorBPS {
		return math.MaxInt64
	}
	return saturatedSum(whole*factorBPS, (remainder*factorBPS+9999)/10000)
}

// CapacityCheck describes screening, not a guarantee of upstream acceptance.
// ContextEstimate remains the unmodified base estimate for compatibility.
type CapacityCheck struct {
	Source                string   `json:"source,omitempty"`
	Profile               string   `json:"profile,omitempty"`
	LengthBucket          string   `json:"length_bucket,omitempty"`
	Level                 int      `json:"level,omitempty"`
	Generation            uint64   `json:"generation,omitempty"`
	SampleCount           int      `json:"sample_count,omitempty"`
	ModelID               string   `json:"model_id"`
	ContextLimit          int64    `json:"context_limit"`
	Method                string   `json:"method"`
	Exact                 bool     `json:"exact"`
	BaseInputTokens       int64    `json:"base_input_tokens"`
	AdjustedInputTokens   int64    `json:"adjusted_input_tokens"`
	OutputReserve         int64    `json:"output_reserve"`
	TotalTokens           int64    `json:"total_tokens"`
	FactorBPS             int64    `json:"factor_bps"`
	ConfiguredFactorBPS   int64    `json:"configured_factor_bps,omitempty"`
	Outcome               string   `json:"outcome"`
	Reason                string   `json:"reason,omitempty"`
	CalibrationSkipReason string   `json:"calibration_skip_reason,omitempty"`
	UncoveredInputs       []string `json:"uncovered_inputs,omitempty"`
}

func capacityCheck(t Target, e ContextEstimate, exact bool) CapacityCheck {
	d := CapacityCheck{ModelID: t.Model.ID, ContextLimit: t.Model.Capabilities.ContextLimit, Method: e.Method, Exact: exact, BaseInputTokens: e.InputTokens, AdjustedInputTokens: e.InputTokens, OutputReserve: e.OutputReserve, TotalTokens: e.TotalTokens, FactorBPS: 10000, Outcome: "admitted"}
	c := t.Model.ContextCalibration
	switch {
	case c == nil:
		d.CalibrationSkipReason = "not_configured"
	case exact:
		d.CalibrationSkipReason = "exact_count"
	case !c.Matches(t):
		d.CalibrationSkipReason = "binding_mismatch"
	case !CurrentContextEstimator(c.Binding.EstimatorVersion) || c.Binding.EstimatorVersion != e.Method:
		d.CalibrationSkipReason = "estimator_version_mismatch"
	case c.FactorBPS < 10000 || c.FactorBPS > 40000:
		d.CalibrationSkipReason = "invalid_factor"
	case !e.CoverageKnown || len(e.UncoveredInputs) > 0:
		d.CalibrationSkipReason = "input_outside_calibration_coverage"
		d.UncoveredInputs = append([]string(nil), e.UncoveredInputs...)
		if !e.CoverageKnown {
			d.UncoveredInputs = append(d.UncoveredInputs, "unknown_input")
		}
	default:
		d.FactorBPS = c.FactorBPS
		d.AdjustedInputTokens = adjustInputTokens(e.InputTokens, c.FactorBPS)
		d.TotalTokens = saturatedSum(d.AdjustedInputTokens, e.OutputReserve)
	}
	if c != nil {
		d.ConfiguredFactorBPS = c.FactorBPS
	}
	if d.TotalTokens > d.ContextLimit {
		d.Outcome = "excluded"
		d.Reason = "context_limit_exceeded"
	}
	return d
}

// ChatCalibrationCoverage examines the complete parsed Chat input, including
// retained tool history, rather than the reduced decision projection.
func ChatCalibrationCoverage(r Request) []string {
	uncovered := map[string]bool{}
	if len(r.Tools) > 0 {
		uncovered["tool_definitions"] = true
	}
	if _, ok := r.Options["tool_choice"]; ok {
		uncovered["tool_choice"] = true
	}
	if RequiresStructuredOutput(r) {
		uncovered["structured_output"] = true
	}
	for _, m := range r.Messages {
		if m.ExtraContent != nil {
			uncovered["unknown_input"] = true
		}
		if len(m.ToolCalls) > 0 {
			uncovered["tool_calls"] = true
		}
		for _, call := range m.ToolCalls {
			if call.ExtraContent != nil {
				uncovered["unknown_input"] = true
			}
		}
		if m.Role == "tool" {
			uncovered["tool_results"] = true
		}
		if len(m.Content) == 0 || string(bytes.TrimSpace(m.Content)) == "null" {
			continue
		}
		var text string
		if json.Unmarshal(m.Content, &text) == nil {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			uncovered["unknown_input"] = true
			continue
		}
		for _, p := range parts {
			switch p.Type {
			case "text":
			case "image_url":
				uncovered["images"] = true
			default:
				uncovered["unknown_input"] = true
			}
		}
	}
	out := []string{}
	for category := range uncovered {
		out = append(out, category)
	}
	sort.Strings(out)
	return out
}
