package routing

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDiagnosticSafeClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{{401, "upstream_authentication"}, {402, "upstream_quota"}, {403, "upstream_permission"}, {429, "upstream_rate_limit"}, {503, "upstream_unavailable"}, {504, "timeout"}, {400, "upstream_invalid_request"}} {
		e := fmt.Errorf("wrapped: %w", &UpstreamError{Status: tc.status, Body: map[string]any{"message": "SECRET https://internal/", "code": "SECRET"}})
		d := Diagnose(e)
		b, _ := json.Marshal(d)
		if d.Code != tc.code || d.UpstreamStatus != tc.status || strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "internal/") {
			t.Fatal(string(b))
		}
	}
	code := "insufficient_quota"
	d := Diagnose(&UpstreamError{Status: 429, ReportedCode: ReportedErrorCode(map[string]any{"code": &code}), Body: map[string]any{"code": "local"}})
	if d.Code != "upstream_quota" || d.UpstreamCode != code {
		t.Fatal(d)
	}
}

func TestPermissionDeniedErrorRecognition(t *testing.T) {
	for _, body := range []map[string]any{
		{"type": "permission_denied_error"},
		{"code": "permission_denied_error"},
		{"code": "unknown_code", "type": "permission_denied_error"},
	} {
		code := ReportedErrorCode(body)
		if code != "permission_denied_error" {
			t.Fatalf("upstream permission error was discarded: %q", code)
		}
		d := Diagnose(&UpstreamError{Status: 403, ReportedCode: code})
		if d.Code != "upstream_permission" || d.UpstreamCode != code || d.UpstreamStatus != 403 {
			t.Fatalf("missing permission diagnostic: %+v", d)
		}
	}
	if got := ReportedErrorCode(map[string]any{"type": "unknown_permission_error", "message": "permission_denied_error"}); got != "" {
		t.Fatalf("unknown type or message text must not set the health code: %q", got)
	}
}
