package routing

import (
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"slices"
)

type continuation struct {
	entry     reuse.Lookup
	report    *reuse.Report
	candidate bool
	turn      *reuse.Turn
}

func beginReuse(o PlanOptions, version int64) *continuation {
	l, r := o.Turn.Lookup(o.Retry != nil)
	m := &continuation{entry: l, report: r, turn: o.Turn}
	if r == nil || r.Status != "miss" || r.Reason != "" {
		return m
	}
	r.Status = "invalidated"
	if l.Version != version {
		r.Reason = "config_changed"
		return m
	}
	r.Reason = "ineligible"
	m.candidate = true
	return m
}
func (m *continuation) exclude(id, why string) {
	if !m.candidate || m.entry.Model != id {
		return
	}
	switch why {
	case "local_only":
		m.report.Reason = "privacy_restricted"
	case "isolated":
		m.report.Reason = "isolated"
	case "context_limit_exceeded":
		m.report.Reason = "capacity"
	default:
		m.report.Reason = "capability"
	}
}
func (m *continuation) compatible(t Target) bool {
	return m.turn.Allows(t.Model.ID, string(t.HealthIdentity()))
}
func (m *continuation) conflictingOrigin() bool { return m.turn.Conflict() }
func (m *continuation) selectTarget(p *Planner, targets []Target, r Request, o PlanOptions, saved bool) (Target, bool) {
	if !m.candidate {
		return Target{}, false
	}
	for _, t := range targets {
		if t.Model.ID != m.entry.Model {
			continue
		}
		if m.entry.Target == "" || string(t.HealthIdentity()) != m.entry.Target {
			m.report.Reason = "target_changed"
			break
		}
		if m.turn.IsResponses() && t.Provider.EffectiveProtocol() == ProtocolAnthropic {
			m.report.Reason = "cross_protocol"
			break
		}
		if m.turn.IsNativeMessages() && t.Provider.EffectiveProtocol() == ProtocolOpenAIResponses {
			m.report.Reason = "cross_protocol"
			break
		}
		levels := AutomaticEffortLevels(t.Model, t.Provider.EffectiveProtocol())
		effort := m.entry.Effort
		if (len(levels) > 0 || effort != "") && !slices.Contains(levels, effort) {
			m.report.Reason = "effort_changed"
			break
		}
		if effort != "" {
			var err error
			if o.CheckEffort != nil {
				err = o.CheckEffort(t, effort)
			} else {
				effective := WithEffectiveEffort(r, effort)
				err = ValidateRequest(effective)
				if err == nil {
					if p.PrepareCheck != nil {
						err = p.PrepareCheck(effective)(t)
					} else if p.Check != nil {
						err = p.Check(t, effective)
					}
				}
			}
			if err != nil {
				m.report.Reason = "effort_changed"
				break
			}
		}
		if hit := o.Turn.Hit(m.entry, saved); hit != nil {
			m.report = hit
			return t, true
		}
		_, latest := o.Turn.Lookup(false)
		if latest.Reason == "" {
			latest.Reason = "not_found"
		}
		m.report = latest
		break
	}
	return Target{}, false
}

// BindChatTurn hashes the validated wire history synchronously without
// copying the raw body or exposing it outside this request.
func (r Request) BindChatTurn(turn *reuse.Turn) {
	if turn == nil {
		return
	}
	raw := r.raw
	if raw == nil && r.Model == "auto" {
		raw = r.PrivacyInput()
	}
	turn.Input(raw, r.Model == "auto", false)
}
