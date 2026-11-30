package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMeasureRejectsMissingMalformedUsageAndIncompleteResponse(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		valid      bool
	}{
		{"valid", `{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}],"usage":{"prompt_tokens":42}}`, true},
		{"length", `{"choices":[{"finish_reason":"length","message":{"content":""}}],"usage":{"prompt_tokens":42}}`, true},
		{"missing", `{"choices":[{"finish_reason":"stop"}],"usage":{}}`, false},
		{"null", `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":null}}`, false},
		{"fraction", `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":4.5}}`, false},
		{"negative", `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":-1}}`, false},
		{"unfinished", `{"choices":[{"finish_reason":null}],"usage":{"prompt_tokens":42}}`, false},
		{"nochoice", `{"choices":[],"usage":{"prompt_tokens":42}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tt.body) }))
			defer upstream.Close()
			result := measure(context.Background(), upstream.Client(), upstream.URL, "test-token", "m", sample{ID: "x", Class: "english", Text: "hello"})
			if (result.Usage != nil) != tt.valid {
				t.Fatalf("invalid evidence accepted or valid usage rejected: %+v", result)
			}
			if tt.valid && *result.Usage != 42 {
				t.Fatal("wrong input usage")
			}
		})
	}
}
func TestFrozenFactorUsesCalibrationOnly(t *testing.T) {
	usage := int64(120)
	f, err := freeze([]measurement{{BaseInput: 100, Usage: &usage}})
	if err != nil || f != 12000 {
		t.Fatalf("%d %v", f, err)
	}
	tooLarge := int64(401)
	if _, err = freeze([]measurement{{BaseInput: 100, Usage: &tooLarge}}); err == nil {
		t.Fatal("unrepresentable factor accepted")
	}
	if _, err = freeze([]measurement{{BaseInput: 100}}); err == nil {
		t.Fatal("missing calibration usage accepted")
	}
}
func TestHoldoutGatesAndFallbackAccounting(t *testing.T) {
	cases := []measurement{}
	for n := 0; n < 60; n++ {
		usage := int64(240000)
		cases = append(cases, measurement{ID: fmt.Sprint(n), Class: "english", BaseInput: 200000, Usage: &usage, Reserve: 15000})
		if n%2 != 0 {
			cases[n].Reserve = 20000
		}
	}
	report := evaluate(cases, 12000, 256000)
	if !report.Accepted || report.VerifiedFit != 30 || report.VerifiedOverflow != 30 || report.Underestimated != 0 || report.FalseExcluded != 0 || report.FalseAdmitted != 0 || report.FallbackEligible != 30 {
		t.Fatalf("incorrect holdout acceptance: %+v", report)
	}
	report = evaluate(cases, 10000, 256000)
	if report.Accepted || report.Underestimated != 60 || report.FalseAdmitted != 30 {
		t.Fatalf("underestimation passed: %+v", report)
	}
	report = evaluate(cases, 13000, 256000)
	if report.Accepted || report.FalseExcluded != 30 {
		t.Fatalf("overcorrection passed: %+v", report)
	}
	report = evaluate(cases[:59], 12000, 256000)
	if report.Accepted {
		t.Fatal("insufficient holdout passed")
	}
	cases[0].Usage = nil
	if evaluate(cases, 12000, 256000).Accepted {
		t.Fatal("missing usage counted as verified")
	}
}

func TestMeasureDoesNotTreatErrorOrRetryAsEvidence(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"usage":{"prompt_tokens":260000}}`)
	}))
	defer upstream.Close()
	result := measure(context.Background(), upstream.Client(), upstream.URL, "token", "m", sample{ID: "failed", Text: "hello"})
	if result.Usage != nil || result.Status != 400 || calls != 1 {
		t.Fatalf("generic error became evidence or retried: %+v calls=%d", result, calls)
	}
}

func TestMeasurementRequiresExplicitModel(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":42}}`)
	}))
	defer upstream.Close()
	result := measure(context.Background(), upstream.Client(), upstream.URL, "token", "auto", sample{ID: "invalid", Text: "hello"})
	if result.Usage != nil || calls != 0 {
		t.Fatalf("auto measurement mixed model identities: %+v calls=%d", result, calls)
	}
}
func TestLongSyntheticTextUsesValidLosslessBlocks(t *testing.T) {
	for _, text := range []string{strings.Repeat("a", 1150000), strings.Repeat("中文🙂", 180000)} {
		req := request("model", text)
		if err := routing.ValidateRequest(req); err != nil {
			t.Fatal("generated measurement invalid before provider", err)
		}
		var blocks []struct{ Type, Text string }
		if err := json.Unmarshal(req.Messages[0].Content, &blocks); err != nil {
			t.Fatal("long text not split into text blocks", err)
		}
		var combined strings.Builder
		for _, b := range blocks {
			if b.Type != "text" || !utf8.ValidString(b.Text) {
				t.Fatal("invalid UTF-8 or block type")
			}
			combined.WriteString(b.Text)
		}
		if combined.String() != text {
			t.Fatal("split changed or truncated synthetic text")
		}
		e, err := routing.EstimateRequestContext(req)
		if err != nil || e.TextBytes != int64(len(text)) {
			t.Fatal("estimated shape differs from actual outgoing request")
		}
	}
}

func TestCollectorBoundsConcurrentCallsWithoutRetries(t *testing.T) {
	var active, peak, calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		n := active.Add(1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		active.Add(-1)
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":42}}`)
	}))
	defer upstream.Close()
	samples := []sample{}
	for n := 0; n < 8; n++ {
		samples = append(samples, sample{ID: fmt.Sprint(n), Text: "hello"})
	}
	results, err := collect(upstream.Client(), upstream.URL, "test-token", "model", filepath.Join(t.TempDir(), "measurements.jsonl"), samples)
	if err != nil || len(results) != 8 || calls.Load() != 8 || peak.Load() < 2 || peak.Load() > 4 {
		t.Fatalf("collection count/concurrency: len=%d calls=%d peak=%d err=%v", len(results), calls.Load(), peak.Load(), err)
	}
	seen := map[string]bool{}
	for _, r := range results {
		if seen[r.ID] {
			t.Fatal("duplicated sample")
		}
		seen[r.ID] = true
	}
}
