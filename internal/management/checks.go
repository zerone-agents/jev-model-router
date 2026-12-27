package management

import (
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"time"
)

type Checks struct {
	Test                               func(context.Context, string) (TestResult, error)
	Store                              ConfigStore
	Planner                            *routing.Planner
	Generator                          routing.Generator
	DecisionTimeout, FirstEventTimeout time.Duration
}
type TestResult struct {
	Health         *health.View        `json:"health,omitempty"`
	Persisted      *bool               `json:"persisted,omitempty"`
	OK             bool                `json:"ok"`
	Error          *Error              `json:"error,omitempty"`
	Diagnostic     *routing.Diagnostic `json:"diagnostic,omitempty"`
	DurationMillis int64               `json:"duration_ms"`
	ConfigVersion  int64               `json:"config_version"`
}

func (c *Checks) Inspect(ctx context.Context, r routing.Request) (routing.Plan, error) {
	turn := c.Planner.Reuse.Begin(true)
	r.BindChatTurn(turn)
	s, e := c.Store.Snapshot(ctx)
	if e != nil {
		return routing.Plan{}, e
	}
	d := c.DecisionTimeout
	if d <= 0 {
		d = 10 * time.Second
	}
	options := routing.PlanOptions{Turn: turn}
	var assessment routing.PrivacyAssessment
	if s.Privacy.Enabled {
		classificationCtx, cancel := context.WithTimeout(ctx, d)
		assessment = routing.AssessPrivacy(classificationCtx, s, c.Planner.PrivacyClassifier, r.PrivacyInput())
		cancel()
		if ctx.Err() != nil {
			return routing.Plan{}, routing.Fail("cancelled", "request cancelled")
		}
		options.PrivacyChecked = true
		options.LocalOnly = assessment.Outcome != routing.PrivacyNonSensitive
	}
	planCtx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	plan, err := c.Planner.PlanWithOptions(planCtx, s, r, nil, nil, options)
	if s.Privacy.Enabled {
		plan.PrivacyOutcome = assessment.Outcome
		plan.PrivacyDecisionUsage = &assessment.Usage
	}
	plan.Close()
	return plan, err
}
func (c *Checks) TestModel(ctx context.Context, id string) (TestResult, error) {
	if c.Test != nil {
		return c.Test(ctx, id)
	}
	s, e := c.Store.Snapshot(ctx)
	if e != nil {
		return TestResult{}, e
	}
	var target routing.Target
	found := false
	for _, m := range s.Models {
		if m.ID == id {
			target.Model = m
			for _, p := range s.Providers {
				if p.ID == m.ProviderID {
					target.Provider = p
					found = true
				}
			}
			break
		}
	}
	if !found {
		return TestResult{}, routing.Fail("not_found", "model not found")
	}
	start := time.Now()
	d := c.FirstEventTimeout
	if d <= 0 {
		d = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	if target.Provider.EffectiveProtocol() == routing.ProtocolOpenAIResponses {
		type responsesCompleter interface {
			CompleteResponses(context.Context, routing.Target, *provider.PreparedResponses) (json.RawMessage, error)
		}
		if gen, ok := c.Generator.(responsesCompleter); ok {
			_, e = gen.CompleteResponses(ctx, target, provider.TestResponsesRequest(16))
		} else {
			e = routing.Fail("unsupported_request", "responses generator unavailable")
		}
	} else {
		_, e = c.Generator.Complete(ctx, target, provider.TestRequest())
	}
	result := TestResult{OK: e == nil, ConfigVersion: s.Version, DurationMillis: time.Since(start).Milliseconds()}
	if e != nil {
		result.Error = Failure(e).Error
		diagnostic := routing.Diagnose(e)
		result.Diagnostic = &diagnostic
	}
	return result, nil
}
func (c *Checks) Register(s *Service) {
	s.Register("route.inspect", func(ctx context.Context, _ string, call Call) (Result, error) {
		var r routing.Request
		if json.Unmarshal(call.Input, &r) != nil {
			return Result{}, routing.Fail("invalid_request", "invalid request")
		}
		p, e := c.Inspect(ctx, r)
		if e != nil {
			return Result{}, e
		}
		return Success(p, time.Now()), nil
	})
	s.Register("models.test", func(ctx context.Context, _ string, call Call) (Result, error) {
		var v struct{ ID string }
		json.Unmarshal(call.Input, &v)
		r, e := c.TestModel(ctx, v.ID)
		if e != nil {
			return Result{}, e
		}
		return Success(r, time.Now()), nil
	})
}
