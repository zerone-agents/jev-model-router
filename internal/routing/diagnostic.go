package routing

import (
	"encoding/json"
	"errors"

	"github.com/zerone-agents/jev-model-router/internal/health"
)

// Diagnostic combines a stable classification with sanitized upstream details.
type Diagnostic struct {
	Attempts       []AttemptDiagnostic `json:"attempts,omitempty"`
	UpstreamError  *UpstreamDetails    `json:"upstream_error,omitempty"`
	Code           string              `json:"code"`
	Message        string              `json:"message"`
	UpstreamStatus int                 `json:"upstream_status,omitempty"`
	UpstreamCode   string              `json:"upstream_code,omitempty"`
}

// upstreamFailureClass is the single source of truth for upstream failure
// classification shared by Diagnose and HealthOutcome. Keeping diagnostic and
// health precedence in one place prevents conflicting status/code/message rules.
func upstreamFailureClass(u *UpstreamError) (diagCode, diagMsg, reported string, kind health.Kind, zeroNeutral bool) {
	reported = u.ReportedCode
	diagCode, diagMsg = "upstream_error", "Upstream provider failed"
	if u.Status >= 400 && u.Status <= 599 {
		switch u.Status {
		case 400, 413, 422:
			diagCode, diagMsg = "upstream_invalid_request", "Provider rejected the request"
		case 401:
			diagCode, diagMsg = "upstream_authentication", "Provider authentication failed"
		case 402:
			diagCode, diagMsg = "upstream_quota", "Provider billing or quota limit reached"
		case 403:
			diagCode, diagMsg = "upstream_permission", "Provider denied access"
		case 404:
			diagCode, diagMsg = "upstream_not_found", "Provider model or endpoint unavailable"
		case 429:
			diagCode, diagMsg = "upstream_rate_limit", "Provider rate limit reached"
		case 500, 502, 503, 529:
			diagCode, diagMsg = "upstream_unavailable", "Provider service unavailable"
		case 504:
			diagCode, diagMsg = "timeout", "Provider request timed out"
		case 499:
			diagCode, diagMsg = "cancelled", "Request cancelled"
		}
	}
	// Known explicit upstream codes/types override the status default.
	switch reported {
	case "access_terminated_error", "insufficient_quota", "billing_error":
		diagCode, diagMsg = "upstream_quota", "Provider billing or quota limit reached"
	case "content_filter", "content_policy_violation":
		diagCode, diagMsg = "upstream_content_rejected", "Provider rejected the content"
	case "authentication_error", "invalid_api_key":
		diagCode, diagMsg = "upstream_authentication", "Provider authentication failed"
	case "rate_limit_error", "rate_limit_exceeded":
		diagCode, diagMsg = "upstream_rate_limit", "Provider rate limit reached"
	}
	// The explicit inactive-subscription message only upgrades failures whose
	// explicit code/type did not identify another category.
	if (reported == "" || reported == "request_params_invalid") && upstreamSubscriptionInactive(u) {
		diagCode, diagMsg = "upstream_quota", "Provider billing or quota limit reached"
		kind = health.Permanent
		return
	}
	switch reported {
	case "billing_error", "invalid_api_key", "authentication_error", "access_terminated_error", "insufficient_quota", "quota_exceeded", "model_not_found", "insufficient_balance", "permission_denied_error":
		kind = health.Permanent
		return
	case "rate_limit_error", "rate_limit_exceeded":
		kind = health.Limited
		return
	case "content_filter", "content_policy_violation", "context_length_exceeded", "invalid_request_error", "unsupported_parameter", "request_too_large":
		zeroNeutral = true
		return
	case "request_params_invalid":
		// Preserve the upstream code, but keep health classification governed
		// by status (400 neutral; 429 limited; 5xx transient) like baseline.
	}
	if u.Status == 429 {
		kind = health.Limited
	} else if u.Status >= 500 && u.Status <= 599 {
		kind = health.Transient
	}
	return
}

func Diagnose(err error) (d Diagnostic) {
	defer func() {
		var a *AttemptError
		if errors.As(err, &a) {
			d.Attempts = BoundAttempts(a.Attempts)
			for i := range d.Attempts {
				b, _ := json.Marshal(d)
				if len(b) <= 32<<10 {
					break
				}
				if v := d.Attempts[i].Diagnostic; v != nil && v.UpstreamError != nil {
					v.UpstreamError.Body = nil
					v.UpstreamError.Truncated = true
				}
			}
			b, _ := json.Marshal(d)
			if len(b) > 32<<10 && d.UpstreamError != nil {
				u := *d.UpstreamError
				u.Body = nil
				u.Truncated = true
				d.UpstreamError = &u
			}
		}
	}()
	d = Diagnostic{Code: "internal_error", Message: "Request failed"}
	var up *UpstreamError
	if errors.As(err, &up) {
		if up.Status >= 400 && up.Status <= 599 {
			d.UpstreamStatus = up.Status
		}
		value := ReportedErrorCode(map[string]any{"code": up.ReportedCode})
		d.Code, d.Message, _, _, _ = upstreamFailureClass(up)
		d.UpstreamCode = value
		d.UpstreamError = up.Details
		return d
	}
	var known *Error
	if errors.As(err, &known) {
		d.Code = known.Code
		d.Message = "Request failed (" + known.Code + ")"
	}
	return d
}

// ReportedErrorCode selects only recognized values from a real upstream error.
// Never pass locally synthesized protocol error bodies to this function.
func ReportedErrorCode(body map[string]any) string {
	stringValue := func(field string) string {
		v := body[field]
		value, _ := v.(string)
		if ptr, ok := v.(*string); ok && ptr != nil {
			value = *ptr
		}
		return value
	}
	// Prefer pre-existing recognized code/type values in both fields over the
	// newly added generic request_params_invalid marker, so a known type (for
	// example permission_denied_error) is never masked by code=request_params_invalid.
	for _, field := range []string{"code", "type"} {
		switch value := stringValue(field); value {
		case "quota_exceeded", "model_not_found", "insufficient_balance", "context_length_exceeded", "unsupported_parameter",
			"access_terminated_error", "insufficient_quota", "billing_error", "content_filter", "content_policy_violation",
			"authentication_error", "invalid_api_key", "rate_limit_error", "rate_limit_exceeded",
			"invalid_request_error", "permission_error", "permission_denied_error", "not_found_error", "conflict_error",
			"request_too_large", "api_error", "timeout_error", "overloaded_error":
			return value
		}
	}
	for _, field := range []string{"code", "type"} {
		if stringValue(field) == "request_params_invalid" {
			return "request_params_invalid"
		}
	}
	return ""
}
