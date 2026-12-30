package app

import (
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHealthRestartAndExplicitRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"quota", 429, `{"error":{"code":"insufficient_quota","message":"quota"}}`},
		{"kimi_access_terminated", 403, `{"error":{"type":"access_terminated_error","message":"weekly usage limit reached"}}`},
		{"kimi_permission_denied", 403, `{"error":{"type":"permission_denied_error","message":"Your current subscription does not have access to Kimi Code right now. Upgrade your plan to keep coding with Kimi Code: https://www.kimi.com/code/"}}`},
		{"stepfun_inactive_subscription", 400, `{"error":{"type":"request_params_invalid","message":"you have no active step plan subscription"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, probe := range []bool{false, true} {
				name := "generation"
				if probe {
					name = "manual_probe"
				}
				t.Run(name, func(t *testing.T) { testHealthRestartAndExplicitRecovery(t, tc.status, tc.body, probe) })
			}
		})
	}
}

func testHealthRestartAndExplicitRecovery(t *testing.T, status int, body string, probe bool) {
	t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
	t.Setenv("HEALTH_TEST_KEY", "provider-test")
	var fail atomic.Bool
	fail.Store(true)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if fail.Load() {
			w.WriteHeader(status)
			w.Write([]byte(body))
			return
		}
		w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()
	cfg, e := LoadConfig("", env(nil))
	if e != nil {
		t.Fatal(e)
	}
	cfg.Database = filepath.Join(t.TempDir(), "router.db")
	h, closeHandler, e := Handler(cfg)
	if e != nil {
		t.Fatal(e)
	}
	post := func(path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	b, _ := json.Marshal(map[string]any{"input": map[string]any{"id": "p", "base_url": upstream.URL + "/v1", "secret_ref": "env:HEALTH_TEST_KEY"}, "expected_version": 1, "idempotency_key": "p"})
	if w := post("/admin/v1/call/providers.put", "settings-test", string(b)); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := post("/admin/v1/call/models.put", "settings-test", `{"input":{"id":"m","provider_id":"p","upstream_name":"up","enabled":true,"location":"cloud","description":"test","capabilities":{"context_limit":8192,"tools":false,"images":false,"structured_output":false}},"expected_version":2,"idempotency_key":"m"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	chat := func(model string) *httptest.ResponseRecorder {
		return post("/v1/chat/completions", "inference-test", `{"model":"`+model+`","messages":[{"role":"user","content":"hello"}]}`)
	}
	wantCalls := int32(1)
	if probe {
		fail.Store(false)
		if w := chat("m"); w.Code != 200 {
			t.Fatalf("initial healthy request: %d %s", w.Code, w.Body)
		}
		fail.Store(true)
		w := post("/admin/v1/call/models.test", "settings-test", `{"input":{"id":"m"}}`)
		var envelope management.Result
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || w.Code != 200 || !envelope.OK {
			t.Fatalf("manual probe did not complete: %d %s (%v)", w.Code, w.Body, err)
		}
		var result management.TestResult
		if err := json.Unmarshal(envelope.Data, &result); err != nil {
			t.Fatal(err)
		}
		if result.OK || result.ConfigVersion != 3 || result.Persisted == nil || !*result.Persisted {
			t.Fatalf("incorrect probe result: %s", w.Body)
		}
		if result.Health == nil || result.Health.State != health.Isolated || result.Health.LastSuccess == nil || result.Health.LastFailure == nil || result.Health.LastFailure.Before(*result.Health.LastSuccess) || result.Health.NextProbe == nil || result.Health.Status != status {
			t.Fatalf("probe must update health after a successful request: %s", w.Body)
		}
		if result.Diagnostic == nil || result.Diagnostic.UpstreamStatus != status || result.Diagnostic.UpstreamCode == "" || result.Diagnostic.UpstreamError == nil || result.Diagnostic.UpstreamError.Body == nil {
			t.Fatalf("probe lost safe upstream diagnostics: %s", w.Body)
		}
		if result.Health.Code != result.Diagnostic.UpstreamCode {
			t.Fatalf("health and probe diagnosis disagree: %s", w.Body)
		}
		wantCalls++
	} else if w := chat("auto"); w.Code != 503 || !strings.Contains(w.Body.String(), "fallback_exhausted") {
		t.Fatalf("first upstream: %d %s", w.Code, w.Body)
	}
	if w := post("/admin/v1/call/models.get", "settings-test", `{"input":{"id":"m"}}`); !strings.Contains(w.Body.String(), `"state":"isolated"`) || !strings.Contains(w.Body.String(), `"enabled":true`) || !strings.Contains(w.Body.String(), `"version":3`) {
		t.Fatalf("isolation must not disable or rewrite model configuration: %s", w.Body)
	}
	if w := chat("auto"); w.Code != 422 || !strings.Contains(w.Body.String(), "health_exclusions") {
		t.Fatalf("not filtered: %d %s", w.Code, w.Body)
	}
	if calls.Load() != wantCalls {
		t.Fatal("isolated target called by auto")
	}
	closeHandler()
	h, closeHandler, e = Handler(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer closeHandler()
	if w := chat("auto"); w.Code != 422 {
		t.Fatalf("restart lost isolation: %d %s", w.Code, w.Body)
	}
	if calls.Load() != wantCalls {
		t.Fatal("isolated target called by auto after restart")
	}
	fail.Store(false)
	if w := chat("m"); w.Code != 200 {
		t.Fatalf("explicit blocked: %d %s", w.Code, w.Body)
	}
	if w := chat("auto"); w.Code != 200 {
		t.Fatalf("not recovered: %d %s", w.Code, w.Body)
	}
	w := post("/admin/v1/call/models.get", "settings-test", `{"input":{"id":"m"}}`)
	if !strings.Contains(w.Body.String(), `"state":"healthy"`) || !strings.Contains(w.Body.String(), `"version":3`) {
		t.Fatal(w.Body.String())
	}
}

func TestOrdinaryRequestParamsInvalidStaysHealthyAndAutoEligible(t *testing.T) {
	t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
	t.Setenv("HEALTH_TEST_KEY", "provider-test")
	var invalid atomic.Bool
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if invalid.Load() {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"type":"request_params_invalid","message":"max_tokens must be a positive integer"}}`))
			return
		}
		w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()
	cfg, e := LoadConfig("", env(nil))
	if e != nil {
		t.Fatal(e)
	}
	cfg.Database = filepath.Join(t.TempDir(), "router.db")
	h, closeHandler, e := Handler(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer closeHandler()
	post := func(path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	b, _ := json.Marshal(map[string]any{"input": map[string]any{"id": "p", "base_url": upstream.URL + "/v1", "secret_ref": "env:HEALTH_TEST_KEY"}, "expected_version": 1, "idempotency_key": "p"})
	if w := post("/admin/v1/call/providers.put", "settings-test", string(b)); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := post("/admin/v1/call/models.put", "settings-test", `{"input":{"id":"m","provider_id":"p","upstream_name":"up","enabled":true,"location":"cloud","description":"test","capabilities":{"context_limit":8192,"tools":false,"images":false,"structured_output":false}},"expected_version":2,"idempotency_key":"m"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	chat := func(model string) *httptest.ResponseRecorder {
		return post("/v1/chat/completions", "inference-test", `{"model":"`+model+`","messages":[{"role":"user","content":"hello"}]}`)
	}
	if w := chat("m"); w.Code != 200 {
		t.Fatalf("initial healthy request: %d %s", w.Code, w.Body)
	}
	invalid.Store(true)
	if w := chat("auto"); w.Code != 400 || !strings.Contains(w.Body.String(), `"code":"upstream_invalid_request"`) || !strings.Contains(w.Body.String(), `"upstream_code":"request_params_invalid"`) {
		t.Fatalf("ordinary request_params_invalid must retain its diagnostic without fallback: %d %s", w.Code, w.Body)
	}
	if w := post("/admin/v1/call/models.get", "settings-test", `{"input":{"id":"m"}}`); !strings.Contains(w.Body.String(), `"state":"healthy"`) || strings.Contains(w.Body.String(), `"state":"isolated"`) {
		t.Fatalf("ordinary request_params_invalid changed healthy state: %s", w.Body)
	}
	invalid.Store(false)
	if w := chat("auto"); w.Code != 200 {
		t.Fatalf("model excluded from Auto after ordinary 400: %d %s", w.Code, w.Body)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 upstream calls, got %d", calls.Load())
	}
}
