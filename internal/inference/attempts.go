package inference

import (
	"context"
	"errors"
	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"time"
)

type AttemptResult struct {
	InputTokens                int64
	Err                        error
	Committed                  bool
	RetryableGenerationFailure bool
	SkipReusePublish           bool
}
type AttemptRunner func(context.Context, routing.Plan, int) AttemptResult
type AttemptSummary = routing.AttemptSummary

func (r *Request) Attempts() []AttemptSummary {
	return append([]AttemptSummary(nil), r.record.Attempts...)
}
func (r *Request) Execute(req routing.Request, check func(routing.Target) error, estimate routing.PreparedEstimate, summary string, run AttemptRunner) error {
	var calibration *cal.Snapshot
	if r.service.Planner != nil {
		calibration = r.service.Planner.Calibration.View()
	}
	cfg := r.service.Fallback
	enabled := req.Model == "auto" && cfg.Enabled && cfg.MaxRetries == 1
	if enabled {
		ctx, cancel := routing.WithRequestBudget(r.ctx, r.record.CreatedAt.Add(cfg.Timeout))
		r.cancelBudget = cancel
		r.ctx = ctx
	}
	privacyUsage := &routing.DecisionUsage{Complete: true}
	privacyChecked := false
	localOnly := false
	if r.snapshot == nil {
		snapshot, err := r.service.Store.Snapshot(r.ctx)
		if err != nil {
			return err
		}
		r.snapshot = &snapshot
	}
	if r.snapshot.Privacy.Enabled {
		privacyChecked = true
		start := time.Now()
		ctx, cancel := routing.WithStageTimeout(r.ctx, r.service.DecisionTimeout)
		assessment := routing.AssessPrivacy(ctx, *r.snapshot, r.service.Planner.PrivacyClassifier, req.PrivacyInput())
		cancel()
		privacyDuration := time.Since(start).Milliseconds()
		r.record.PrivacyDurationMillis = &privacyDuration
		*privacyUsage = assessment.Usage
		if assessment.Failed {
			r.record.PrivacyFailure = "classification_unavailable"
		}
		r.record.PrivacyOutcome = assessment.Outcome
		localOnly = assessment.Outcome != routing.PrivacyNonSensitive
		if localOnly {
			r.record.PrivacyRestriction = "local_only"
		} else {
			r.record.PrivacyRestriction = "unrestricted"
		}
		r.record.DecisionUsage.Invocations += privacyUsage.Invocations
		r.record.DecisionUsage.InputTokens += privacyUsage.InputTokens
		r.record.DecisionUsage.OutputTokens += privacyUsage.OutputTokens
		r.record.DecisionUsage.Complete = r.record.DecisionUsage.Complete && privacyUsage.Complete
	}
	if privacyChecked && (r.parent.Err() != nil || context.Cause(r.ctx) != nil) {
		err := terminalError(r.ctx, context.Cause(r.ctx))
		if r.parent.Err() != nil {
			err = terminalError(r.parent, r.parent.Err())
		}
		diag := routing.Diagnose(err)
		a := AttemptSummary{Index: 1, Stage: "routing", DurationMillis: *r.record.PrivacyDurationMillis, Outcome: "error", ErrorCode: diag.Code, DecisionUsage: privacyUsage}
		r.record.Attempts = append(r.record.Attempts, a)
		r.diagnostics = append(r.diagnostics, routing.AttemptDiagnostic{AttemptSummary: a, Diagnostic: &diag})
		return r.wrap(err)
	}
	var excluded []string
	var retry *routing.RetryContext
	for index := 1; index <= 2; index++ {
		if r.parent.Err() != nil {
			return r.wrap(terminalError(r.parent, r.parent.Err()))
		}
		if e := context.Cause(r.ctx); e != nil {
			return r.wrap(terminalError(r.ctx, e))
		}
		start := time.Now()
		r.options = routing.PlanOptions{Calibration: calibration, Turn: r.Turn, CheckEffort: r.CheckEffort, ExcludedModelIDs: excluded, Retry: retry, PrivacyChecked: privacyChecked, LocalOnly: localOnly}
		r.current = index
		before := r.record.DecisionMillis
		plan, err := r.PlanPrepared(req, check, estimate, summary)
		r.currentReuse = plan.Reuse
		if index == 1 {
			r.record.Reuse = plan.Reuse
			r.record.QueryID = r.Turn.QueryID(r.record.RequestID)
		}
		a := AttemptSummary{Reuse: plan.Reuse, DecisionUsage: plan.RecordedDecisionUsage(), Index: index, Stage: "routing", ModelID: plan.ModelID, Path: plan.Path, DecisionMillis: r.record.DecisionMillis - before, Outcome: "error"}
		if index == 1 {
			a.DecisionUsage.Invocations += privacyUsage.Invocations
			a.DecisionUsage.InputTokens += privacyUsage.InputTokens
			a.DecisionUsage.OutputTokens += privacyUsage.OutputTokens
			a.DecisionUsage.Complete = a.DecisionUsage.Complete && privacyUsage.Complete
		}
		result := AttemptResult{Err: err}
		if err == nil {
			a.Stage = "generation"
			a.EffectiveEffort = plan.EffectiveEffort
			r.record.EffectiveEffort = plan.EffectiveEffort
			r.healthWrite = &health.AttemptWrite{}
			plan.Target.HealthWrite = r.healthWrite
			result = run(failurecapture.WithAttempt(r.ctx, index), plan, index)
		}
		var winner reuse.Decision
		if result.Err == nil && r.Turn != nil {
			if result.SkipReusePublish {
				r.Turn.SkipPublish("cross_protocol")
				r.record.QueryID = r.record.RequestID
			} else {
				winner = reuse.Decision{QueryID: r.record.QueryID, Version: plan.ConfigVersion, Model: plan.ModelID, Target: string(plan.Target.HealthIdentity()), Effort: plan.EffectiveEffort}
			}
		}
		plan.Close()
		result.Err = terminalError(r.ctx, result.Err)
		if r.parent.Err() != nil {
			result.Err = terminalError(r.parent, result.Err)
		}
		if result.Err != nil && index > 1 {
			var e *routing.Error
			if errors.As(result.Err, &e) && e.Code == "no_candidates" {
				result.Err = routing.Fail("fallback_exhausted", "No eligible backup model is available")
			}
		}
		a.DurationMillis = time.Since(start).Milliseconds()
		d := routing.AttemptDiagnostic{AttemptSummary: a}
		if result.Err == nil {
			a.Outcome = "success"
			d.AttemptSummary = a
		} else {
			diag := routing.Diagnose(result.Err)
			a.ErrorCode = diag.Code
			d.AttemptSummary = a
			d.Diagnostic = &diag
		}
		if a.Stage == "generation" {
			actual := result.InputTokens
			if result.Err != nil || actual < 0 {
				actual = 0
			}
			usage, feedback := plan.UsageFeedback(calibration, r.record.QueryID, r.record.RequestID, actual, d.Diagnostic != nil && d.Diagnostic.UpstreamCode == "context_length_exceeded")
			a.ContextUsage = usage
			d.AttemptSummary = a
			if feedback != nil {
				r.service.Planner.Calibration.Submit(*feedback)
			}
		}
		r.record.Attempts = append(r.record.Attempts, a)
		r.diagnostics = append(r.diagnostics, d)
		if result.Err == nil {
			publication := r.Turn.Complete(winner)
			if a.Reuse != nil {
				a.Reuse.Publication = publication
			}
			if index > 1 && r.record.Reuse != nil {
				// Preserve the original lookup and keep attempt one independent.
				summary := *r.record.Reuse
				summary.Publication = publication
				r.record.Reuse = &summary
			}
			return nil
		}
		if !enabled || index == 2 || err != nil || result.Committed || !result.RetryableGenerationFailure || context.Cause(r.ctx) != nil || r.parent.Err() != nil {
			return r.wrap(result.Err)
		}
		r.healthWrite.Release()
		if r.OnRetry != nil {
			if e := r.OnRetry(); e != nil {
				return r.wrap(e)
			}
		}
		diag := routing.Diagnose(result.Err)
		retry = &routing.RetryContext{ModelID: plan.ModelID, Code: diag.Code, UpstreamStatus: diag.UpstreamStatus, UpstreamCode: diag.UpstreamCode}
		excluded = append(excluded, plan.ModelID)
	}
	return routing.Fail("internal_error", "attempt limit exceeded")
}
func terminalError(ctx context.Context, e error) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, routing.ErrRequestBudgetExhausted) || errors.Is(cause, context.DeadlineExceeded) {
		return routing.Fail("timeout", "request timed out")
	}
	if cause != nil {
		return routing.Fail("cancelled", "request cancelled")
	}
	return e
}
func (r *Request) wrap(e error) error {
	if e == nil {
		return nil
	}
	return &routing.AttemptError{Cause: e, Attempts: r.DiagnosticAttempts()}
}
func (r *Request) DiagnosticAttempts() []routing.AttemptDiagnostic {
	return routing.BoundAttempts(r.diagnostics)
}
