package httptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/inference"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type responsesGenerator interface {
	CompleteResponses(context.Context, routing.Target, *provider.PreparedResponses) (json.RawMessage, error)
	StreamResponses(context.Context, routing.Target, *provider.PreparedResponses) (provider.ResponsesStream, error)
}

func isResponsesStatefulPath(method, path string) bool {
	if !strings.HasPrefix(path, "/v1/responses/") {
		return false
	}
	rest := strings.TrimPrefix(path, "/v1/responses/")
	if rest == "" {
		return false
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 1:
		return parts[0] != "" && (method == http.MethodGet || method == http.MethodDelete)
	case 2:
		if parts[0] == "" {
			return false
		}
		if parts[1] == "cancel" && method == http.MethodPost {
			return true
		}
		if parts[1] == "input_items" && method == http.MethodGet {
			return true
		}
	}
	return false
}

func responsesErrorStatus(err error) int {
	var upstream *routing.UpstreamError
	if errors.As(err, &upstream) && upstream.Status >= 400 && upstream.Status <= 599 {
		return upstream.Status
	}
	known := management.Failure(err).Error
	switch known.Code {
	case "unsupported_request":
		return http.StatusUnprocessableEntity
	case "method_not_allowed":
		return http.StatusMethodNotAllowed
	}
	return contracts.ErrorMapping(known.Code).HTTP
}

func writeResponsesError(w http.ResponseWriter, err error) {
	status := responsesErrorStatus(err)
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusMethodNotAllowed {
		w.Header().Set("Allow", "POST")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody(err))
}

func writeResponsesNotImplemented(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotImplemented)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": "stateful Responses API endpoints are not supported in stateless mode",
			"type":    "unsupported_request",
			"code":    "unsupported_request",
			"param":   nil,
		},
	})
}

func (s *server) responses(w http.ResponseWriter, r *http.Request) {
	w, r, finishCapture := beginFailureCapture(w, r, s.store, s.limits.MaxBodyBytes)
	id := w.Header().Get("X-Request-ID")
	execution := s.inference.Begin(r.Context(), id)
	execution.Turn = s.planner.Reuse.Begin(false)
	var finalErr error
	defer func() { execution.Finish(finalErr); finishCapture(finalErr) }()
	fail := func(err error) { finalErr = err; writeResponsesError(w, err) }

	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		fail(routing.Fail("invalid_request", "Content-Type must be application/json"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.limits.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			fail(routing.Fail("request_too_large", "body too large"))
		} else {
			fail(routing.Fail("invalid_request", "cannot read Responses body"))
		}
		return
	}
	prepared, err := provider.PrepareResponses(body)
	if err != nil {
		fail(err)
		return
	}
	gen, ok := s.executor.Generator.(responsesGenerator)
	if !ok {
		fail(routing.Fail("config_missing", "Responses generator unavailable"))
		return
	}
	started := false
	projection := prepared.Projection()
	projection.SetPrivacyInput(body)
	execution.Turn.InputResponses(body, projection.Model == "auto")
	if execution.Turn != nil {
		w = observedResponse{w, execution.Turn}
	}

	finalErr = execution.Execute(projection, prepared.Check, prepared.Estimate, prepared.Summary(), func(attemptCtx context.Context, plan routing.Plan, _ int) inference.AttemptResult {
		if err := prepared.Check(plan.Target); err != nil {
			return inference.AttemptResult{Err: err}
		}
		if !prepared.Stream() {
			ctx, cancel := routing.WithStageTimeout(attemptCtx, s.limits.FirstEventTimeout)
			defer cancel()
			result, e := gen.CompleteResponses(ctx, plan.Target, prepared)
			e = contextError(ctx, e)
			if e != nil {
				return inference.AttemptResult{Err: e, RetryableGenerationFailure: routing.HealthOutcome(e).Kind != ""}
			}
			started = true
			e = writeWithinRequest(attemptCtx, w, s.limits.IdleTimeout, func() error {
				w.Header().Set("Content-Type", "application/json")
				_, err := w.Write(append(result, '\n'))
				return err
			})
			return inference.AttemptResult{
				Err:              e,
				Committed:        true,
				InputTokens:      prepared.VerifiedInput(responsesInputTokens(result)),
				SkipReusePublish: plan.Target.Provider.EffectiveProtocol() == routing.ProtocolAnthropic,
			}
		}

		ctx, stop := context.WithCancelCause(attemptCtx)
		defer stop(context.Canceled)
		firstCtx, cancel := routing.WithStageTimeout(ctx, s.limits.FirstEventTimeout)
		defer cancel()
		stopOpening := context.AfterFunc(firstCtx, func() { stop(context.Cause(firstCtx)) })
		defer stopOpening()

		stream, e := gen.StreamResponses(ctx, plan.Target, prepared)
		if e != nil {
			e = contextError(firstCtx, e)
			return inference.AttemptResult{Err: e, RetryableGenerationFailure: routing.HealthOutcome(e).Kind != ""}
		}
		defer stream.Close()

		replay, e := prepareResponsesStream(firstCtx, stream)
		if e != nil {
			e = contextError(firstCtx, e)
			return inference.AttemptResult{Err: e, RetryableGenerationFailure: routing.HealthOutcome(e).Kind != ""}
		}
		if !stopOpening() {
			return inference.AttemptResult{Err: contextError(firstCtx, firstCtx.Err()), RetryableGenerationFailure: true}
		}
		first, e := replay.Next(ctx)
		if e != nil {
			return inference.AttemptResult{Err: e}
		}
		started = true
		inputTokens, writeErr := writeResponsesStream(ctx, w, replay, first, s.limits.IdleTimeout)
		return inference.AttemptResult{
			Err:              writeErr,
			Committed:        true,
			InputTokens:      prepared.VerifiedInput(inputTokens),
			SkipReusePublish: plan.Target.Provider.EffectiveProtocol() == routing.ProtocolAnthropic,
		}
	})
	if finalErr != nil && !started {
		_ = writeWithinRequest(execution.Context(), w, s.limits.IdleTimeout, func() error { writeResponsesError(w, finalErr); return nil })
	}
}

// responsesUsage extracts and validates input_tokens and optional
// input_tokens_details.cached_tokens, preserving explicit 0 vs absent semantics.
// Invalid, negative, or inconsistent reports invalidate calibration evidence.
type responsesUsage struct {
	input   *int64
	cached  *int64
	invalid bool
}

func (u *responsesUsage) observeEvent(eventType string, raw json.RawMessage) {
	// Only extract calibration usage from terminal SSE events.
	if eventType != "response.completed" && eventType != "response.incomplete" {
		return
	}
	u.observe(raw)
}

func (u *responsesUsage) observe(raw json.RawMessage) {
	if u.invalid || len(raw) == 0 {
		return
	}
	var env struct {
		Usage    json.RawMessage `json:"usage"`
		Response *struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	hasTop := len(env.Usage) > 0 && string(env.Usage) != "null"
	hasNested := env.Response != nil && len(env.Response.Usage) > 0 && string(env.Response.Usage) != "null"
	if !hasTop && !hasNested {
		return
	}
	parseUsage := func(usageRaw json.RawMessage) (*int64, *int64, bool) {
		var parsed struct {
			InputTokens *int64 `json:"input_tokens"`
			Details     *struct {
				CachedTokens *int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		}
		if json.Unmarshal(usageRaw, &parsed) != nil {
			return nil, nil, false
		}
		var in, cached *int64
		if parsed.InputTokens != nil {
			if *parsed.InputTokens < 0 {
				return nil, nil, false
			}
			v := *parsed.InputTokens
			in = &v
		}
		if parsed.Details != nil && parsed.Details.CachedTokens != nil {
			if *parsed.Details.CachedTokens < 0 {
				return nil, nil, false
			}
			v := *parsed.Details.CachedTokens
			cached = &v
		}
		if in != nil && cached != nil && *cached > *in {
			return nil, nil, false
		}
		return in, cached, true
	}
	apply := func(in, cached *int64) bool {
		if in != nil {
			if u.input != nil && *u.input != *in {
				return false
			}
			u.input = in
		}
		if cached != nil {
			if u.cached != nil && *u.cached != *cached {
				return false
			}
			u.cached = cached
		}
		return u.input == nil || u.cached == nil || *u.cached <= *u.input
	}
	if hasTop {
		in, cached, ok := parseUsage(env.Usage)
		if !ok || !apply(in, cached) {
			u.invalid = true
			return
		}
	}
	if hasNested {
		in, cached, ok := parseUsage(env.Response.Usage)
		if !ok || !apply(in, cached) {
			u.invalid = true
			return
		}
	}
}

func (u *responsesUsage) verifiedInput() int64 {
	if u.invalid || u.input == nil || *u.input <= 0 {
		return 0
	}
	return *u.input
}

func responsesInputTokens(raw json.RawMessage) int64 {
	var u responsesUsage
	u.observe(raw)
	return u.verifiedInput()
}

func writeResponsesStream(ctx context.Context, w http.ResponseWriter, stream provider.ResponsesStream, first provider.ResponsesEvent, idle time.Duration) (int64, error) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	controller := http.NewResponseController(w)
	send := func(e provider.ResponsesEvent) error {
		return writeWithinRequest(ctx, w, idle, func() error {
			if e.Type != "" {
				if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, e.Data); err != nil {
					return err
				}
			} else {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", e.Data); err != nil {
					return err
				}
			}
			return controller.Flush()
		})
	}

	var usage responsesUsage
	if err := send(first); err != nil {
		return usage.verifiedInput(), err
	}
	usage.observeEvent(first.Type, first.Data)
	terminal := first.Terminal
	failed := first.Failed
	failedErr := first.Err
	for {
		nextCtx, cancel := routing.WithStageTimeout(ctx, idle)
		e, err := stream.Next(nextCtx)
		err = contextError(nextCtx, err)
		cancel()
		if err == io.EOF {
			if terminal {
				if failed {
					if failedErr != nil {
						return usage.verifiedInput(), failedErr
					}
					return usage.verifiedInput(), routing.Fail("upstream_error", "upstream response failed")
				}
				return usage.verifiedInput(), nil
			}
			err = routing.Fail("upstream_error", "stream ended without completion")
		}
		if err != nil {
			if ctx.Err() == nil || errors.Is(context.Cause(ctx), routing.ErrRequestBudgetExhausted) || errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				b, _ := json.Marshal(errorBody(err))
				_ = send(provider.ResponsesEvent{Type: "error", Data: b})
			}
			return usage.verifiedInput(), err
		}
		if terminal {
			return usage.verifiedInput(), routing.Fail("upstream_error", "event after Responses completion")
		}
		if err = send(e); err != nil {
			return usage.verifiedInput(), err
		}
		usage.observeEvent(e.Type, e.Data)
		terminal = e.Terminal
		failed = e.Failed
		failedErr = e.Err
	}
}
