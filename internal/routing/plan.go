package routing

import (
	"context"
	"errors"
	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
)

type Planner struct {
	Calibration       *cal.Runtime
	Reuse             reuse.Scope
	PrivacyClassifier PrivacyClassifier
	Health            *HealthGate
	Decider           Decider
	Check             func(Target, Request) error
	PrepareCheck      func(Request) func(Target) error
	Estimate          func(Model, Request) (int64, bool, error)
}
type Plan struct {
	Reuse                     *reuse.Report     `json:"reuse,omitempty"`
	CapacityChecks            []CapacityCheck   `json:"capacity_checks,omitempty"`
	PrivacyOutcome            PrivacyOutcome    `json:"privacy_outcome,omitempty"`
	PrivacyDecisionUsage      *DecisionUsage    `json:"privacy_decision_usage,omitempty"`
	EffectiveEffort           string            `json:"effective_effort,omitempty"`
	DecisionInvoked           bool              `json:"-"`
	DecisionFailed            bool              `json:"-"`
	HealthExclusionsTruncated bool              `json:"health_exclusions_truncated,omitempty"`
	HealthExclusions          []HealthExclusion `json:"health_exclusions,omitempty"`
	ConfigVersion             int64             `json:"config_version"`
	Target                    Target            `json:"-"`
	ModelID                   string            `json:"model_id"`
	CandidateIDs              []string          `json:"candidate_ids"`
	Path                      string            `json:"path"`
	DecisionUsage             *Usage            `json:"decision_usage,omitempty"`
	ContextEstimate           *ContextEstimate  `json:"context_estimate,omitempty"`
	ContextExact              bool              `json:"context_exact"`
}

func (p *Planner) Plan(ctx context.Context, s Snapshot, r Request) (Plan, error) {
	return p.plan(ctx, s, r, nil, false, nil, PlanOptions{})
}

// PlanPrepared checks the full request using a request-local adapter. Shared
// default checks and Chat wire-size validation are intentionally not used for
// its decision-only projection. The adapter must validate the complete source
// request before constructing it; check validates that source for each target.
func (p *Planner) PlanPrepared(ctx context.Context, s Snapshot, r Request, check func(Target) error) (Plan, error) {
	if check == nil {
		return Plan{}, Fail("internal_error", "prepared request checker required")
	}
	return p.PlanPreparedWithEstimate(ctx, s, r, check, nil)
}

type PreparedEstimate func(Target) (ContextEstimate, bool, error)

func (p *Planner) PlanPreparedWithEstimate(ctx context.Context, s Snapshot, r Request, check func(Target) error, estimate PreparedEstimate) (Plan, error) {
	if check == nil {
		return Plan{}, Fail("internal_error", "prepared request checker required")
	}
	return p.plan(ctx, s, r, check, true, estimate, PlanOptions{})
}

func (p *Planner) plan(ctx context.Context, s Snapshot, r Request, check func(Target) error, prepared bool, preparedEstimate PreparedEstimate, options PlanOptions) (result Plan, retErr error) {
	result = Plan{ConfigVersion: s.Version, CandidateIDs: []string{}}
	if r.Model != "auto" {
		result.EffectiveEffort = ExplicitEffort(r)
	}
	// Every privacy-enabled planning path must pass through the shared gate.
	if s.Privacy.Enabled && !options.PrivacyChecked {
		return result, Fail("config_missing", "privacy classification was not performed")
	}
	if !prepared {
		if e := ValidateRequest(r); e != nil {
			return result, e
		}
	} else if r.Model == "" || len(r.Messages) == 0 {
		return result, Fail("internal_error", "invalid prepared planning projection")
	}
	if e := ValidateAutoEffortControls(r); e != nil {
		return result, e
	}
	effortCeiling := ExplicitEffort(r)
	if r.Model == "auto" {
		r = RequestWithoutEffort(r)
	}
	if !prepared && p.PrepareCheck != nil {
		check = p.PrepareCheck(r)
	}
	match := beginReuse(options, s.Version)
	defer func() { result.Reuse = match.report; options.Turn.Count(result.Reuse) }()
	// Freeze all slices before any external decision call.
	s.Models = append([]Model{}, s.Models...)
	for i, m := range s.Models {
		if m.ContextCalibration != nil {
			value := *m.ContextCalibration
			s.Models[i].ContextCalibration = &value
		}
		s.Models[i].Capabilities.Reasoning = append([]ReasoningCombination(nil), m.Capabilities.Reasoning...)
		for j, entry := range s.Models[i].Capabilities.Reasoning {
			if entry.EnableThinking != nil {
				enabled := *entry.EnableThinking
				s.Models[i].Capabilities.Reasoning[j].EnableThinking = &enabled
			}
		}
	}
	s.Providers = append([]Provider{}, s.Providers...)
	if r.Model == "auto" {
		enabled := false
		for _, m := range s.Models {
			if m.Enabled {
				enabled = true
				break
			}
		}
		if !enabled {
			return result, Fail("config_missing", "configure and enable a generation model")
		}
	}

	var healthSnapshot map[health.TargetID]health.Record
	var preparedTargets []Target
	defer func() {
		for _, t := range preparedTargets {
			if retErr != nil || result.Target.Prepared != t.Prepared {
				if t.Prepared != nil {
					t.Prepared.Close()
				}
			}
		}
	}()
	if p.Health != nil && r.Model == "auto" {
		var err error
		healthSnapshot, err = p.Health.Service.Snapshot()
		if err != nil {
			return result, Fail("health_unavailable", "upstream health state unavailable")
		}
	}
	view := options.Calibration
	if view == nil {
		view = p.Calibration.View()
	}
	estimate := p.Estimate
	estimates := map[string]ContextEstimate{}
	hasImages, requiresTools, requiresStructured := HasImages(r), RequiresTools(r), RequiresStructuredOutput(r)
	targets := []Target{}
	// Keep only fixed reason codes and allowlisted fields. Adapter errors may include
	// request data. These details are returned only if Auto exhausts all candidates.
	var exclusions []CandidateExclusion
	truncated := false
	exclude := func(id, reason, field string) {
		match.exclude(id, reason)
		if len(exclusions) >= 200 {
			truncated = true
			return
		}
		exclusions = append(exclusions, CandidateExclusion{ModelID: id, Reason: reason, Field: field})
	}
	var overflow []Target
	exactOverflow := false
	exact := map[string]bool{}
	for _, m := range s.Models {
		excluded := false
		for _, id := range options.ExcludedModelIDs {
			if id == m.ID {
				excluded = true
				break
			}
		}
		if excluded && r.Model == "auto" && m.Enabled {
			exclude(m.ID, "previous_attempt", "")
			continue
		}
		if r.Model != "auto" && m.ID != r.Model {
			continue
		}
		if !m.Enabled {
			continue
		}
		if options.LocalOnly && m.Location != "local" {
			if r.Model != "auto" {
				return result, Fail("forbidden", "privacy routing requires a local model")
			}
			exclude(m.ID, "local_only", "")
			continue
		}
		var provider Provider
		found := false
		for _, v := range s.Providers {
			if v.ID == m.ProviderID {
				provider = v
				found = true
				break
			}
		}
		if !found {
			return result, Fail("config_missing", "model provider missing")
		}
		target := Target{Provider: provider, Model: m}
		var e error
		reason := ""
		switch {
		case hasImages && !m.Capabilities.Images:
			reason = "images_unsupported"
		case requiresTools && !m.Capabilities.Tools:
			reason = "tools_unsupported"
		case requiresStructured && !m.Capabilities.StructuredOutput:
			reason = "structured_output_unsupported"
		}
		if reason != "" {
			e = Fail("unsupported_request", "model capabilities do not support request")
		}
		if e == nil && check != nil {
			e = check(target)
			if e != nil {
				var known *Error
				if !errors.As(e, &known) || known.Code != "unsupported_request" {
					return result, e
				}
			}
		}
		if e == nil && !prepared && p.Check != nil {
			e = p.Check(target, r)
		}
		if e != nil {
			if r.Model != "auto" {
				return result, e
			}
			if reason == "" {
				reason = "adapter_incompatible"
			}
			exclude(m.ID, reason, SafeErrorField(e))
			continue
		}
		if p.Health != nil {
			var err error
			target, err = p.Health.PrepareTarget(ctx, target)
			if err != nil {
				return result, err
			}
			preparedTargets = append(preparedTargets, target)
			if r.Model == "auto" {
				if record := healthSnapshot[target.HealthIdentity()]; record.State == health.Isolated {
					exclude(m.ID, "isolated", "")
					if len(result.HealthExclusions) < 200 {
						result.HealthExclusions = append(result.HealthExclusions, HealthExclusion{ModelID: m.ID, State: record.State, Reason: record.Reason, NextProbe: record.NextProbe})
					} else {
						result.HealthExclusionsTruncated = true
					}
					continue
				}
			}
		}
		if !match.compatible(target) {
			exclude(m.ID, "adapter_incompatible", "")
			continue
		}
		// Explicit selection delegates context capacity entirely to the provider.
		if r.Model != "auto" {
			result.Target = target
			result.ModelID = m.ID
			result.CandidateIDs = []string{m.ID}
			result.Path = "explicit"
			if options.Calibration != nil {
				if preparedEstimate != nil {
					if value, precise, err := preparedEstimate(target); err == nil && !precise {
						result.ContextEstimate = &value
					}
				} else if !prepared {
					if value, err := EstimateTargetContext(target, r); err == nil {
						result.ContextEstimate = &value
					}
				}
			}
			result.EffectiveEffort = outgoingEffort(target, result.EffectiveEffort)
			return result, nil
		}
		var units int64
		var isExact bool
		if preparedEstimate != nil {
			value, precise, err := preparedEstimate(target)
			e, isExact, units = err, precise, value.TotalTokens
			estimates[m.ID] = value
		} else if estimate == nil {
			value, err := EstimateTargetContext(target, r)
			if prepared {
				// This API carries a decision-only projection. Without the
				// source adapter's estimator it cannot establish input coverage.
				value.CoverageKnown = false
			}
			e = err
			units = value.TotalTokens
			estimates[m.ID] = value
		} else {
			units, isExact, e = estimate(m, TargetRequest(target, r))
		}
		if e != nil {
			return result, e
		}
		if value, ok := estimates[m.ID]; ok {
			diagnostic := p.screen(view, target, value, isExact)
			units = diagnostic.TotalTokens
			result.CapacityChecks = append(result.CapacityChecks, diagnostic)
		}
		if units > m.Capabilities.ContextLimit {
			exclude(m.ID, "context_limit_exceeded", "")
			if isExact {
				exactOverflow = true
			} else {
				if len(overflow) == 0 || m.Capabilities.ContextLimit > overflow[0].Model.Capabilities.ContextLimit {
					overflow = []Target{target}
				} else if m.Capabilities.ContextLimit == overflow[0].Model.Capabilities.ContextLimit {
					overflow = append(overflow, target)
				}
			}
			continue
		}
		targets = append(targets, target)
		exact[m.ID] = isExact
		result.CandidateIDs = append(result.CandidateIDs, m.ID)
	}
	fallback := len(targets) == 0 && len(overflow) > 0 && !exactOverflow
	if fallback {
		targets = overflow
		for _, target := range targets {
			for i := range result.CapacityChecks {
				if result.CapacityChecks[i].ModelID == target.Model.ID {
					result.CapacityChecks[i].Outcome = "heuristic_fallback"
				}
			}
			result.CandidateIDs = append(result.CandidateIDs, target.Model.ID)
		}
	}
	if len(targets) == 0 {
		if r.Model != "auto" {
			return result, Fail("not_found", "model unavailable")
		}
		return result, &Error{
			Code: "no_candidates", Message: "no enabled model can accept the complete request",
			CandidateExclusions: exclusions, CandidateExclusionsTruncated: truncated,
			HealthExclusions: result.HealthExclusions, HealthExclusionsTruncated: result.HealthExclusionsTruncated,
			CapacityChecks: result.CapacityChecks,
		}
	}
	selected := targets[0]
	if r.Model != "auto" {
		result.Path = "explicit"
	} else if fallback {
		result.Path = "context_estimate_fallback"
	} else if len(targets) == 1 {
		result.Path = "single_candidate"
	} else {
		result.Path = "jev_choice"
	}
	selectEffort := false
	if r.Model == "auto" {
		for _, t := range targets {
			if len(AutomaticEffortLevels(t.Model, t.Provider.EffectiveProtocol())) > 0 {
				selectEffort = true
			}
		}
	}
	needsEffortDecision := selectEffort && (len(targets) > 1 || len(AutomaticEffortLevels(selected.Model, selected.Provider.EffectiveProtocol())) > 1)
	requestedEffort := ""
	invoke := r.Model == "auto" && (len(targets) > 1 || needsEffortDecision)
	cached, hit := match.selectTarget(p, targets, r, options, invoke && len(targets) > 1)
	if hit {
		selected = cached
		result.Path = "tool_continuation_reuse"
		result.EffectiveEffort = match.entry.Effort
		if levels := AutomaticEffortLevels(selected.Model, selected.Provider.EffectiveProtocol()); len(levels) > 0 {
			result.EffectiveEffort, _ = CapAutoEffort(levels, result.EffectiveEffort, effortCeiling)
		}
	} else if match.conflictingOrigin() {
		return result, Fail("no_candidates", "incompatible signed tool history")
	} else if invoke {
		if p.Decider == nil || s.Decision.Model == "" {
			return result, Fail("config_missing", "decision configuration required")
		}
		models := make([]Model, len(targets))
		for i, v := range targets {
			models[i] = v.Model
		}
		result.DecisionInvoked = true
		result.DecisionFailed = true
		d, e := p.Decider.Choose(ctx, s.Decision, DecisionInput{SelectEffort: needsEffortDecision, Retry: options.Retry, Prompt: s.Prompt, Candidates: models, Request: RequestWithoutEffort(r)})
		result.DecisionUsage = d.Usage
		if e != nil {
			return result, e
		}
		if needsEffortDecision {
			if effortRank(d.Effort) < 0 {
				return result, Fail("invalid_decision", "invalid automatic effort")
			}
			requestedEffort = d.Effort
		}
		if len(targets) == 1 {
			d.ModelID = selected.Model.ID
		}
		found := false
		for _, v := range targets {
			if v.Model.ID == d.ModelID {
				selected = v
				found = true
				break
			}
		}
		if !found {
			return result, Fail("invalid_decision", "unknown selected model")
		}
		result.DecisionFailed = false
	}
	levels := AutomaticEffortLevels(selected.Model, selected.Provider.EffectiveProtocol())
	if !hit && selectEffort && len(levels) > 0 {
		if !needsEffortDecision {
			requestedEffort = levels[0]
		}
		var err error
		result.EffectiveEffort, err = CapAutoEffort(levels, requestedEffort, effortCeiling)
		if err != nil {
			return result, err
		}
		if !prepared {
			effective := WithEffectiveEffort(r, result.EffectiveEffort)
			if err = ValidateRequest(effective); err != nil {
				return result, err
			}
			if p.PrepareCheck != nil {
				err = p.PrepareCheck(effective)(selected)
			} else if p.Check != nil {
				err = p.Check(selected, effective)
			}
			if err != nil {
				return result, err
			}
		}
	}
	result.EffectiveEffort = outgoingEffort(selected, result.EffectiveEffort)
	result.Target = selected
	result.ModelID = selected.Model.ID
	result.ContextExact = exact[selected.Model.ID]
	if value, ok := estimates[selected.Model.ID]; ok {
		result.ContextEstimate = &value
	}
	return result, nil
}
