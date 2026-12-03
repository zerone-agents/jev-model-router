package routing

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUpstreamDetails(t *testing.T) {
	raw := `{"detail":"{\"title\":\"Typesafe is not available in your region.\",\"status\":451}","api_key":"private","nested":{"Authorization":"Basic xyz","message":"credential EXACT_VALUE Bearer abc https://user:pass@example.org/?key=xyz"}}`
	d := SanitizeUpstream(raw, "EXACT_VALUE")
	b, _ := json.Marshal(d)
	for _, secret := range []string{"private", "xyz", "EXACT_VALUE", "user:pass", "Bearer abc"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("leaked %s: %s", secret, b)
		}
	}
	if !strings.Contains(string(b), "Typesafe is not available in your region.") {
		t.Fatal(string(b))
	}
	if _, ok := d.Body.(map[string]any)["detail"].(map[string]any); !ok {
		t.Fatal("nested JSON lost")
	}
}
func TestUpstreamDetailsBounds(t *testing.T) {
	for _, n := range []int{20000, 70000} {
		d := SanitizeUpstream(strings.Repeat("中", n))
		if !d.Truncated {
			t.Fatal("missing truncation marker")
		}
	}
	d := SanitizeUpstream(`<script>alert(1)</script> password=hunter2`)
	if strings.Contains(d.Body.(string), "hunter2") {
		t.Fatal(d)
	}
}

func TestMalformedErrorStillRedactsCredentials(t *testing.T) {
	for _, raw := range []string{`{"api_key":"private-value",broken`, "proxy Cookie: a=private-value; b=another-value", `https://user:private-value@example.org?token=another-value`} {
		b, _ := json.Marshal(SanitizeUpstream(raw))
		if strings.Contains(string(b), "private-value") || strings.Contains(string(b), "another-value") {
			t.Fatal(string(b))
		}
	}
}

func TestUpstreamDetailsReviewRegressions(t *testing.T) {
	for _, raw := range []string{
		`HTTPS://alice:PRIVATEPASS@example.org/path?session=PRIVATEQUERY#PRIVATEFRAGMENT`,
		`HtTpS://alice:PRIVATEPASS@example.org/path?session=PRIVATEQUERY#PRIVATEFRAGMENT`,
		`{"error":{"message":"Invalid request: {\"messages\":[{\"role\":\"user\",\"content\":\"PRIVATE_PROMPT\"}]} trailing explanation"}}`,
		`Invalid request: {"input":"PRIVATE_PROMPT"} trailing explanation`,
		`Invalid request: {"prompt":"PRIVATE_PROMPT", broken`,
		`Invalid request: {"messages":[{"content":"PRIVATE_PROMPT"}]`,
	} {
		b, _ := json.Marshal(SanitizeUpstream(raw))
		if strings.Contains(string(b), "PRIVATE") {
			t.Errorf("private content escaped sanitization: %s", b)
		}
	}
}

func TestEmbeddedErrorsPreserveSafeExplanation(t *testing.T) {
	raw := `Invalid request: {"messages":[{"content":"PRIVATE_PROMPT"}],"reason":"unsupported role"} retry with a valid role; {"input":"PRIVATE_INPUT","status":400}`
	b, _ := json.Marshal(SanitizeUpstream(raw))
	for _, expected := range []string{"Invalid request:", "unsupported role", "retry with a valid role", "status"} {
		if !strings.Contains(string(b), expected) {
			t.Fatalf("lost explanation %q: %s", expected, b)
		}
	}
	if strings.Contains(string(b), "PRIVATE") {
		t.Fatal(string(b))
	}
}

func TestBracketedProviderCodePreservesSafeText(t *testing.T) {
	raw := `{"error":{"code":"1301","message":"[1301][内容安全] Safety policy rejected content. Authorization: Bearer SECRET"}}`
	b, _ := json.Marshal(SanitizeUpstream(raw))
	if !strings.Contains(string(b), "[1301][内容安全] Safety policy rejected content.") || strings.Contains(string(b), "SECRET") {
		t.Fatal(string(b))
	}
}

func TestUpstreamDetailsRedactsGoogleThoughtSignatures(t *testing.T) {
	for _, raw := range []string{
		`{"error":{"extra_content":{"google":{"thought_signature":"PRIVATE_SIGNATURE"}},"reason":"invalid signature"}}`,
		`{"error":{"details":[{"thoughtSignature":"PRIVATE_SIGNATURE"},{"THOUGHT-SIGNATURE":"PRIVATE_SIGNATURE"}],"reason":"invalid signature"}}`,
		`{"error":{"message":"Invalid signature: {\"extra_content\":{\"google\":{\"thought_signature\":\"PRIVATE_SIGNATURE\"}}} retry the original signature"}}`,
		`Invalid signature: thought_signature="PRIVATE_SIGNATURE"; retry the original signature`,
		`Invalid signature: thoughtSignature=PRIVATE_SIGNATURE; retry the original signature`,
	} {
		body, err := json.Marshal(SanitizeUpstream(raw))
		if err != nil || strings.Contains(string(body), "PRIVATE_SIGNATURE") {
			t.Fatalf("signature escaped sanitization: %s (%v)", body, err)
		}
		if !strings.Contains(string(body), "signature") {
			t.Fatalf("safe diagnostic explanation lost: %s", body)
		}
	}
}

func TestUpstreamRedactionDoesNotExpandMarkers(t *testing.T) {
	if got := SanitizeUpstream(`"D"`, "D").Body; got != "[REDACTED]" {
		t.Fatalf("replacement processed its own output: %q", got)
	}
	b, _ := json.Marshal(SanitizeUpstream(`prefix {"detail":"D"} suffix`, "D", "R", "E", "A", "C", "T", "[REDACTED]"))
	if strings.Count(string(b), "[REDACTED]") != 1 || len(b) > 128 {
		t.Fatalf("nested redaction expanded its marker: %s", b)
	}
	if got := upstreamLiteralRedactor([]string{"D", "R"}).Replace("[REDACTED]"); got != "[REDACTED]" {
		t.Fatalf("existing marker expanded: %q", got)
	}
	if got := upstreamLiteralRedactor([]string{"prefix[REDACTED]suffix"}).Replace("prefix[REDACTED]suffix"); got != "[REDACTED]" {
		t.Fatalf("marker shield hid a longer signature: %q", got)
	}
}
