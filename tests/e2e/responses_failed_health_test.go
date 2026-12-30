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

func newResponsesFailureInstance(t *testing.T, failedSSE string) (*instance, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	i := newInstance(t)
	var badCalls, goodCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		if body.Model == "bad" {
			badCalls.Add(1)
			_, _ = w.Write([]byte(failedSSE))
			return
		}
		goodCalls.Add(1)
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
		assertAutoResponsesFallbackThenExclusion(t, sse, secret, `"upstream_code":"request_params_invalid"`)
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
