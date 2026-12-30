package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func newResponsesInstance(t *testing.T, badResponse func(http.ResponseWriter)) (*instance, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	i := newInstance(t)
	var badCalls, goodCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "bad" {
			badCalls.Add(1)
			badResponse(w)
			return
		}
		goodCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_ok\",\"model\":\"good\",\"status\":\"completed\",\"output\":[{\"id\":\"msg\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"))
	}))
	t.Cleanup(up.Close)
	i.put("providers.put", map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY", "protocol": "openai_responses"})
	bad := model("a", true)
	bad["upstream_name"] = "bad"
	good := model("b", true)
	good["upstream_name"] = "good"
	i.put("models.put", bad)
	i.put("models.put", good)
	i.put("decision.put", map[string]any{"base_url": i.upstream.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY"})
	return i, &badCalls, &goodCalls
}

func newResponsesFailureInstance(t *testing.T, failedSSE string) (*instance, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	return newResponsesInstance(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(failedSSE))
	})
}

func postAutoResponses(t *testing.T, i *instance, input string) (int, string) {
	t.Helper()
	code, body := i.request("POST", "/v1/responses", "inference-secret", fmt.Sprintf(`{"model":"auto","input":%q,"stream":true}`, input))
	return code, string(body)
}

func assertAutoResponsesFallbackThenExclusion(t *testing.T, failedSSE, secret string, healthFragments ...string) {
	t.Helper()
	i, badCalls, goodCalls := newResponsesFailureInstance(t, failedSSE)
	code, body := postAutoResponses(t, i, "first")
	if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") || strings.Contains(body, secret) {
		t.Fatalf("first Auto request: status=%d body=%s", code, body)
	}
	if badCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Fatalf("first Auto request calls: bad=%d good=%d", badCalls.Load(), goodCalls.Load())
	}
	health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
	if !health.OK {
		t.Fatalf("models.get failed: %+v", health.Error)
	}
	healthData := string(health.Data)
	if strings.Contains(healthData, secret) {
		t.Fatalf("health leaked secret: %s", healthData)
	}
	for _, fragment := range append([]string{`"state":"isolated"`, `"reason":"configuration_or_quota"`}, healthFragments...) {
		if !strings.Contains(healthData, fragment) {
			t.Fatalf("health missing %s: %s", fragment, healthData)
		}
	}
	code, body = postAutoResponses(t, i, "second")
	if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") || strings.Contains(body, secret) {
		t.Fatalf("second Auto request: status=%d body=%s", code, body)
	}
	if badCalls.Load() != 1 || goodCalls.Load() != 2 {
		t.Fatalf("second Auto request calls: bad=%d good=%d", badCalls.Load(), goodCalls.Load())
	}
}

func TestResponsesFailedEventHealthExclusion(t *testing.T) {
	const secret = "issue188-e2e-secret"

	t.Run("quota_failed_frame_precommit", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"code\":\"insufficient_quota\",\"message\":\"quota exhausted " + secret + "\"}}}\n\n"
		assertAutoResponsesFallbackThenExclusion(t, sse, secret, `"upstream_status":402`, `"upstream_code":"insufficient_quota"`)
	})

	t.Run("subscription_inactive_failed_frame_precommit", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"type\":\"request_params_invalid\",\"message\":\"you have no active step plan subscription\"}}}\n\n"
		assertAutoResponsesFallbackThenExclusion(t, sse, secret, `"upstream_status":400`, `"upstream_code":"request_params_invalid"`)
	})

	t.Run("content_then_failed_frame_committed", func(t *testing.T) {
		sse := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"delta\":\"partial\"}\n\n" +
			"event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"code\":\"insufficient_quota\",\"message\":\"quota exhausted " + secret + "\"}}}\n\n"
		i, badCalls, goodCalls := newResponsesFailureInstance(t, sse)
		code, body := postAutoResponses(t, i, "first")
		if code != 200 || strings.Count(body, "partial") != 1 || !strings.Contains(body, "event: response.failed") || strings.Contains(body, "response.completed") || strings.Contains(body, secret) {
			t.Fatalf("committed failure response: status=%d body=%s", code, body)
		}
		if badCalls.Load() != 1 || goodCalls.Load() != 0 {
			t.Fatalf("committed failure must not retry or fallback: bad=%d good=%d", badCalls.Load(), goodCalls.Load())
		}
		health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
		if !health.OK {
			t.Fatalf("models.get failed: %+v", health.Error)
		}
		healthData := string(health.Data)
		if strings.Contains(healthData, secret) {
			t.Fatalf("health leaked secret: %s", healthData)
		}
		for _, fragment := range []string{`"state":"isolated"`, `"reason":"configuration_or_quota"`, `"upstream_status":402`, `"upstream_code":"insufficient_quota"`} {
			if !strings.Contains(healthData, fragment) {
				t.Fatalf("health missing %s: %s", fragment, healthData)
			}
		}
		code, body = postAutoResponses(t, i, "second")
		if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") || strings.Contains(body, secret) {
			t.Fatalf("next Auto request after committed failure: status=%d body=%s", code, body)
		}
		if badCalls.Load() != 1 || goodCalls.Load() != 1 {
			t.Fatalf("next Auto request calls: bad=%d good=%d", badCalls.Load(), goodCalls.Load())
		}
	})
}

func assertNeutralHealthAfterThree(t *testing.T, i *instance) {
	t.Helper()
	health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
	if !health.OK {
		t.Fatalf("models.get failed: %+v", health.Error)
	}
	data := string(health.Data)
	if !strings.Contains(data, `"state":"unknown"`) {
		t.Fatalf("expected unknown neutral health: %s", data)
	}
	for _, forbidden := range []string{`"state":"isolated"`, `"temporary_failure"`, `"upstream_status":502`} {
		if strings.Contains(data, forbidden) {
			t.Fatalf("health contains %s: %s", forbidden, data)
		}
	}
}

func assertPersistentNeutralFailure(t *testing.T, failedSSE, secret string, wantStatus int, diagFragments ...string) {
	t.Helper()
	i, badCalls, goodCalls := newResponsesFailureInstance(t, failedSSE)
	for attempt := 1; attempt <= 4; attempt++ {
		code, body := postAutoResponses(t, i, fmt.Sprintf("request-%d", attempt))
		if code != wantStatus || strings.Contains(body, secret) {
			t.Fatalf("attempt %d: status=%d body=%s", attempt, code, body)
		}
		for _, fragment := range append([]string{`"diagnostic"`}, diagFragments...) {
			if !strings.Contains(body, fragment) {
				t.Fatalf("attempt %d response missing %s: %s", attempt, fragment, body)
			}
		}
		if badCalls.Load() != int32(attempt) || goodCalls.Load() != 0 {
			t.Fatalf("attempt %d calls: bad=%d good=%d", attempt, badCalls.Load(), goodCalls.Load())
		}
		if attempt == 3 {
			assertNeutralHealthAfterThree(t, i)
		}
	}
	assertNeutralHealthAfterThree(t, i)
}

func TestResponsesFailedEventContinuousAutoPolicy(t *testing.T) {
	const secret = "issue188-round2-e2e-secret"

	t.Run("request_params_invalid_stays_neutral_four_auto", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"type\":\"request_params_invalid\",\"message\":\"max_tokens must be positive\"}}}\n\n"
		assertPersistentNeutralFailure(t, sse, secret, 400, `"code":"upstream_invalid_request"`, `"upstream_status":400`, `"upstream_code":"request_params_invalid"`)
	})

	t.Run("permission_error_stays_neutral_four_auto", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"type\":\"permission_error\",\"message\":\"permission denied for model\"}}}\n\n"
		assertPersistentNeutralFailure(t, sse, secret, 403, `"code":"upstream_permission"`, `"upstream_status":403`, `"upstream_code":"permission_error"`)
	})

	t.Run("invalid_request_error_stays_neutral_four_auto", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"code\":\"invalid_request_error\",\"message\":\"bad parameter\"}}}\n\n"
		assertPersistentNeutralFailure(t, sse, secret, 400, `"code":"upstream_invalid_request"`, `"upstream_status":400`, `"upstream_code":"invalid_request_error"`)
	})

	t.Run("server_error_isolates_after_third_failure", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"upstream unavailable\"}}}\n\n"
		i, badCalls, goodCalls := newResponsesFailureInstance(t, sse)
		for attempt := 1; attempt <= 4; attempt++ {
			code, body := postAutoResponses(t, i, fmt.Sprintf("request-%d", attempt))
			if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") || strings.Contains(body, secret) {
				t.Fatalf("attempt %d: status=%d body=%s", attempt, code, body)
			}
			wantBad := int32(attempt)
			if wantBad > 3 {
				wantBad = 3
			}
			if badCalls.Load() != wantBad || goodCalls.Load() != int32(attempt) {
				t.Fatalf("attempt %d calls: bad=%d good=%d", attempt, badCalls.Load(), goodCalls.Load())
			}
		}
		health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
		if !health.OK {
			t.Fatalf("models.get failed: %+v", health.Error)
		}
		data := string(health.Data)
		for _, fragment := range []string{`"state":"isolated"`, `"reason":"temporary_failure"`, `"upstream_status":502`} {
			if !strings.Contains(data, fragment) {
				t.Fatalf("health missing %s: %s", fragment, data)
			}
		}
	})

	t.Run("step_plan_inactive_isolates_immediately", func(t *testing.T) {
		sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_bad\",\"model\":\"bad\",\"status\":\"failed\",\"error\":{\"type\":\"request_params_invalid\",\"message\":\"you have no active step plan subscription\"}}}\n\n"
		i, badCalls, goodCalls := newResponsesFailureInstance(t, sse)
		for attempt := 1; attempt <= 4; attempt++ {
			code, body := postAutoResponses(t, i, fmt.Sprintf("request-%d", attempt))
			if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") || strings.Contains(body, secret) {
				t.Fatalf("attempt %d: status=%d body=%s", attempt, code, body)
			}
			if badCalls.Load() != 1 || goodCalls.Load() != int32(attempt) {
				t.Fatalf("attempt %d calls: bad=%d good=%d", attempt, badCalls.Load(), goodCalls.Load())
			}
			if attempt == 1 {
				health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
				if !health.OK {
					t.Fatalf("models.get failed: %+v", health.Error)
				}
				data := string(health.Data)
				for _, fragment := range []string{`"state":"isolated"`, `"reason":"configuration_or_quota"`, `"upstream_status":400`, `"upstream_code":"request_params_invalid"`} {
					if !strings.Contains(data, fragment) {
						t.Fatalf("health missing %s: %s", fragment, data)
					}
				}
			}
		}
	})
}

func TestResponsesHTTPStatusHealthPolicy(t *testing.T) {
	t.Run("http_429_limited", func(t *testing.T) {
		i, badCalls, goodCalls := newResponsesInstance(t, func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`))
		})
		for attempt := 1; attempt <= 2; attempt++ {
			code, body := postAutoResponses(t, i, fmt.Sprintf("request-%d", attempt))
			if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") {
				t.Fatalf("attempt %d: status=%d body=%s", attempt, code, body)
			}
			if badCalls.Load() != 1 || goodCalls.Load() != int32(attempt) {
				t.Fatalf("attempt %d calls: bad=%d good=%d", attempt, badCalls.Load(), goodCalls.Load())
			}
		}
		health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
		if !health.OK {
			t.Fatalf("models.get failed: %+v", health.Error)
		}
		data := string(health.Data)
		for _, fragment := range []string{`"state":"isolated"`, `"reason":"rate_limited"`, `"upstream_status":429`, `"upstream_code":"rate_limit_exceeded"`} {
			if !strings.Contains(data, fragment) {
				t.Fatalf("health missing %s: %s", fragment, data)
			}
		}
	})

	for _, status := range []int{500, 502} {
		t.Run(fmt.Sprintf("http_%d_transient_threshold", status), func(t *testing.T) {
			i, badCalls, goodCalls := newResponsesInstance(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"server_error","message":"upstream unavailable"}}`))
			})
			for attempt := 1; attempt <= 4; attempt++ {
				code, body := postAutoResponses(t, i, fmt.Sprintf("request-%d", attempt))
				if code != 200 || !strings.Contains(body, `"model":"b"`) || !strings.Contains(body, "response.completed") {
					t.Fatalf("attempt %d: status=%d body=%s", attempt, code, body)
				}
				wantBad := int32(attempt)
				if wantBad > 3 {
					wantBad = 3
				}
				if badCalls.Load() != wantBad || goodCalls.Load() != int32(attempt) {
					t.Fatalf("attempt %d calls: bad=%d good=%d", attempt, badCalls.Load(), goodCalls.Load())
				}
			}
			health := i.call("models.get", map[string]any{"id": "a"}, 0, "")
			if !health.OK {
				t.Fatalf("models.get failed: %+v", health.Error)
			}
			data := string(health.Data)
			for _, fragment := range []string{`"state":"isolated"`, `"reason":"temporary_failure"`, fmt.Sprintf(`"upstream_status":%d`, status)} {
				if !strings.Contains(data, fragment) {
					t.Fatalf("health missing %s: %s", fragment, data)
				}
			}
		})
	}
}
