package routing

import (
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/health"
)

func TestSubscriptionInactiveClassification(t *testing.T) {
	const exact = `{"error":{"type":"request_params_invalid","message":"you have no active step plan subscription"}}`
	positive := []struct {
		name string
		err  *UpstreamError
	}{
		{"stepfun_400", &UpstreamError{Status: 400, ReportedCode: ReportedErrorCode(map[string]any{"type": "request_params_invalid"}), Body: map[string]any{"message": "you have no active step plan subscription", "type": "request_params_invalid"}, Details: SanitizeUpstream(exact)}},
		{"details_payload", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "upstream rejected generation request", "type": "invalid_request"}, Details: SanitizeUpstream(exact)}},
		{"case_whitespace_punctuation", &UpstreamError{Status: 400, Body: map[string]any{"message": "  You HAVE\nno active   Step Plan subscription.  "}}},
		{"equivalent_inactive_wording", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "Your Step Plan subscription is not active"}}},
	}
	for _, tc := range positive {
		t.Run(tc.name, func(t *testing.T) {
			outcome := HealthOutcome(tc.err)
			if outcome.Kind != health.Permanent || outcome.Success || outcome.Status != 400 {
				t.Fatalf("subscription failure must isolate as permanent: %+v", outcome)
			}
			d := Diagnose(tc.err)
			if d.Code != "upstream_quota" || d.UpstreamStatus != 400 {
				t.Fatalf("subscription failure must not be reported as invalid request: %+v", d)
			}
		})
	}

	// Ordinary request errors and other-provider subscription phrases must not isolate.
	ordinary := []struct {
		name string
		err  *UpstreamError
	}{
		{"status_only", &UpstreamError{Status: 400}},
		{"type_only", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid"}},
		{"request_params_invalid_message", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "max_tokens must be a positive integer", "type": "request_params_invalid"}}},
		{"generic_subscription_wording", &UpstreamError{Status: 400, Body: map[string]any{"message": "invalid subscription parameter"}}},
		{"generic_inactive_subscription_sentence", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "your subscription is inactive"}}},
		{"other_provider_stepfun_sentence", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "your stepfun subscription is inactive"}}},
	}
	for _, tc := range ordinary {
		t.Run(tc.name, func(t *testing.T) {
			if outcome := HealthOutcome(tc.err); outcome.Kind != "" || outcome.Success {
				t.Fatalf("ordinary request error must not isolate: %+v", outcome)
			}
			if tc.err.Status == 400 {
				d := Diagnose(tc.err)
				if d.Code != "upstream_invalid_request" {
					t.Fatalf("ordinary 400 must retain invalid request diagnostic: %+v", d)
				}
				if tc.err.ReportedCode == "request_params_invalid" && d.UpstreamCode != "request_params_invalid" {
					t.Fatalf("reported upstream code was not preserved: %+v", d)
				}
			}
		})
	}

	// request_params_invalid must not erase status-based health classification.
	statusCases := []struct {
		name     string
		status   int
		wantKind health.Kind
		wantDiag string
	}{
		{"request_params_invalid_over_429", 429, health.Limited, "upstream_rate_limit"},
		{"request_params_invalid_over_500", 500, health.Transient, "upstream_unavailable"},
		{"request_params_invalid_over_503", 503, health.Transient, "upstream_unavailable"},
	}
	for _, tc := range statusCases {
		t.Run(tc.name, func(t *testing.T) {
			u := &UpstreamError{Status: tc.status, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "invalid parameter", "type": "request_params_invalid"}}
			if outcome := HealthOutcome(u); outcome.Kind != tc.wantKind {
				t.Fatalf("status %d must keep health kind %q: %+v", tc.status, tc.wantKind, outcome)
			}
			if d := Diagnose(u); d.Code != tc.wantDiag || d.UpstreamCode != "request_params_invalid" {
				t.Fatalf("status %d diagnostic mismatch: %+v", tc.status, d)
			}
		})
	}

	// Known type beats code=request_params_invalid and matches baseline behavior.
	t.Run("mixed_fields_known_type_wins", func(t *testing.T) {
		reported := ReportedErrorCode(map[string]any{"code": "request_params_invalid", "type": "permission_denied_error"})
		if reported != "permission_denied_error" {
			t.Fatalf("known type must not be masked by request_params_invalid: %q", reported)
		}
		u := &UpstreamError{Status: 403, ReportedCode: reported, Body: map[string]any{"code": "request_params_invalid", "type": "permission_denied_error", "message": "permission denied"}}
		if outcome := HealthOutcome(u); outcome.Kind != health.Permanent || outcome.Success {
			t.Fatalf("permission_denied_error must isolate as permanent: %+v", outcome)
		}
		if d := Diagnose(u); d.Code != "upstream_permission" || d.UpstreamCode != "permission_denied_error" {
			t.Fatalf("mixed permission diagnostic mismatch: %+v", d)
		}
	})

	// A conflicting explicit category (content_filter) wins in both diagnostic and health.
	t.Run("content_filter_conflict_priority", func(t *testing.T) {
		u := &UpstreamError{Status: 400, ReportedCode: "content_filter", Body: map[string]any{"message": "you have no active step plan subscription"}}
		if outcome := HealthOutcome(u); outcome.Kind != "" || outcome.Success {
			t.Fatalf("content_filter must not become a permanent subscription failure: %+v", outcome)
		}
		if d := Diagnose(u); d.Code != "upstream_content_rejected" {
			t.Fatalf("content_filter diagnostic must win over subscription message: %+v", d)
		}
	})

	if code := ReportedErrorCode(map[string]any{"message": "you have no active step plan subscription"}); code != "" {
		t.Fatalf("message text alone must not set a reported code: %q", code)
	}
	if code := ReportedErrorCode(map[string]any{"type": "request_params_invalid"}); code != "request_params_invalid" {
		t.Fatalf("upstream request_params_invalid type not recognized: %q", code)
	}
}
