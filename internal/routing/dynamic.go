package routing

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
)

func CalibrationKey(t Target, method string) cal.Key {
	raw, _ := json.Marshal([]any{"groups-v1", "conversion-v1", t.CalibrationBinding(method), t.Provider.ThinkingFormat, t.Provider.ChatUnsignedThinking, t.Model.ChatUnsignedThinking})
	return cal.Key{Model: t.Model.ID, Method: method, Binding: fmt.Sprintf("%x", sha256.Sum256(raw))}
}
func ManualFactor(t Target, method string) int64 {
	c := t.Model.ContextCalibration
	if c != nil && c.Binding.EstimatorVersion == method && c.Matches(t) && CurrentContextEstimator(method) && c.FactorBPS >= cal.Base && c.FactorBPS <= 40000 {
		return c.FactorBPS
	}
	return cal.Base
}

func (p *Planner) screen(view *cal.Snapshot, t Target, e ContextEstimate, exact bool) CapacityCheck {
	d := capacityCheck(t, e, exact)
	d.Source = "base"
	if exact {
		d.Source = "exact"
		return d
	}
	if d.CalibrationSkipReason == "" {
		d.Source = "manual"
	}
	if !CurrentContextEstimator(e.Method) {
		return d
	}
	leaf := cal.Leaf(e.InputTokens, e.CoverageKnown, e.UncoveredInputs)
	if !leaf.Valid() {
		return d
	}
	d.Profile = leaf.Profile
	d.LengthBucket = leaf.Bucket
	if view == nil {
		return d
	}
	k := CalibrationKey(t, e.Method)
	w := p.Calibration.Lookup(view, k, leaf, time.Now())
	b := view.Data[k]
	if w.Generation == 0 || b.Limit != t.Model.Capabilities.ContextLimit || b.Manual != ManualFactor(t, e.Method) {
		return d
	}
	d.Source = "dynamic"
	d.Generation = w.Generation
	d.Level = w.Level
	d.SampleCount = w.Metrics.Queries
	d.FactorBPS = w.Factor
	d.AdjustedInputTokens = cal.Total(e.InputTokens, w.Factor, 0)
	d.TotalTokens = cal.Total(e.InputTokens, w.Factor, e.OutputReserve)
	d.CalibrationSkipReason = ""
	d.Outcome = "admitted"
	d.Reason = ""
	if d.TotalTokens > d.ContextLimit {
		d.Outcome = "excluded"
		d.Reason = "context_limit_exceeded"
	}
	return d
}

type ContextUsage struct {
	Estimated    int64  `json:"estimated_input_tokens"`
	Adjusted     int64  `json:"adjusted_input_tokens"`
	Actual       int64  `json:"actual_input_tokens,omitempty"`
	Reserve      int64  `json:"output_reserve"`
	Factor       int64  `json:"factor_bps"`
	Source       string `json:"source"`
	Generation   uint64 `json:"generation,omitempty"`
	FeedbackOnly bool   `json:"feedback_only,omitempty"`
}

func (p Plan) UsageFeedback(snapshot *cal.Snapshot, query, turn string, actual int64, overflow bool) (*ContextUsage, *cal.Feedback) {
	e := p.ContextEstimate
	if e == nil {
		return nil, nil
	}
	u := &ContextUsage{Estimated: e.InputTokens, Adjusted: e.InputTokens, Reserve: e.OutputReserve, Factor: cal.Base, Source: "base", Actual: actual, FeedbackOnly: p.Path == "explicit"}
	forced := false
	for _, d := range p.CapacityChecks {
		if d.ModelID != p.ModelID {
			continue
		}
		u.Adjusted = d.AdjustedInputTokens
		u.Factor = d.FactorBPS
		u.Source = d.Source
		u.Generation = d.Generation
		forced = d.Outcome == "heuristic_fallback"
		break
	}
	leaf := cal.Leaf(e.InputTokens, e.CoverageKnown, e.UncoveredInputs)
	if snapshot == nil || !leaf.Valid() || p.ContextExact || !CurrentContextEstimator(e.Method) || actual <= 0 && !overflow {
		return u, nil
	}
	f := &cal.Feedback{Key: CalibrationKey(p.Target, e.Method), Epoch: snapshot.Epoch, Limit: p.Target.Model.Capabilities.ContextLimit, Manual: ManualFactor(p.Target, e.Method), Observation: cal.Observation{
		Query: query, Turn: turn, Leaf: leaf, Generation: u.Generation, Explicit: u.FeedbackOnly, Fallback: forced,
		Measurement: cal.Measurement{Input: e.InputTokens, Actual: actual, Reserve: e.OutputReserve, ExplicitReserve: e.ExplicitReserve, Overflow: overflow},
	}}
	f.Pin(snapshot)
	return u, f
}
