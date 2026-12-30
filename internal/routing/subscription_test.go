package routing

import (
	"github.com/zerone-agents/jev-model-router/internal/health"
	"testing"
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

	negative := []struct {
		name string
		err  *UpstreamError
	}{
		{"status_only", &UpstreamError{Status: 400}},
		{"type_only", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid"}},
		{"request_params_invalid_message", &UpstreamError{Status: 400, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "max_tokens must be a positive integer", "type": "request_params_invalid"}}},
		{"generic_subscription_wording", &UpstreamError{Status: 400, Body: map[string]any{"message": "invalid subscription parameter"}}},
		{"request_params_invalid_over_500_status", &UpstreamError{Status: 500, ReportedCode: "request_params_invalid", Body: map[string]any{"message": "invalid parameter"}}},
	}
	for _, tc := range negative {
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
	if code := ReportedErrorCode(map[string]any{"message": "you have no active step plan subscription"}); code != "" {
		t.Fatalf("message text alone must not set a reported code: %q", code)
	}
	if code := ReportedErrorCode(map[string]any{"type": "request_params_invalid"}); code != "request_params_invalid" {
		t.Fatalf("upstream request_params_invalid type not recognized: %q", code)
	}
}
