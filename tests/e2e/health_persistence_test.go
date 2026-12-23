package e2e

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHealthPersistenceContention(t *testing.T) {
	i := newInstance(t)
	i.provider()
	i.put("models.put", model("fast", true))
	reader, err := sql.Open("sqlite", i.cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM routing_records").Scan(&n); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			code, body, elapsed := healthRequest(t, i, path, stream)
			end := "[DONE]"
			if path == "/v1/messages" {
				end = "message_stop"
			}
			if code != 200 || !strings.Contains(string(body), "OK") || (stream && !strings.Contains(string(body), end)) {
				t.Fatalf("%s stream=%t: %d %s", path, stream, code, body)
			}
			t.Logf("%s stream=%t through EOF: %s", path, stream, elapsed)
			// Allow for the independent record_timeout and scheduling on CI.
			if elapsed > 600*time.Millisecond {
				t.Errorf("health storage stalled %s stream=%t: %s", path, stream, elapsed)
			}
		}
	}
	check := func(health, records bool) {
		t.Helper()
		status := i.call("status.get", map[string]any{}, 0, "")
		if !status.OK || slices.Contains(status.Warnings, "health_degraded") != health || slices.Contains(status.Warnings, "records_degraded") != records || slices.Contains(status.Warnings, "record_maintenance_degraded") {
			t.Fatalf("unexpected warnings: %v", status.Warnings)
		}
	}
	check(true, true)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	code, body := i.request("POST", "/v1/chat/completions", "inference-secret", `{"model":"fast","messages":[{"role":"user","content":"recover"}]}`)
	if code != 200 {
		t.Fatal(string(body))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		status := i.call("status.get", map[string]any{}, 0, "")
		if status.OK && !slices.Contains(status.Warnings, "health_degraded") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	check(false, true)
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	i.server.Close()
	i.close()
	i.start()
	check(false, false)
	result := i.call("models.get", map[string]any{"id": "fast"}, 0, "")
	if !result.OK || !strings.Contains(string(result.Data), `"state":"healthy"`) {
		t.Fatalf("restarted health: %s", result.Data)
	}
}

// Fail only health writes. Routing records and failure captures remain writable.
func TestHealthPersistenceErrorsAndScheduledRetry(t *testing.T) {
	i := newInstance(t)
	i.server.Close()
	i.close()
	i.cfg.Health.Interval = 500 * time.Millisecond
	i.start()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"type":"access_terminated_error","message":"quota"}}`)
	}))
	defer upstream.Close()
	i.put("providers.put", map[string]any{"id": "p", "base_url": upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	i.put("models.put", model("fast", true))
	db, err := sql.Open("sqlite", i.cfg.Database+"?_pragma=busy_timeout(1000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER fail_health BEFORE INSERT ON health_records BEGIN SELECT RAISE(ABORT, 'unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			code, body, elapsed := healthRequest(t, i, path, stream)
			if elapsed > 600*time.Millisecond || code < 400 || !strings.Contains(string(body), "access_terminated_error") {
				t.Fatalf("%s stream=%t: %d %s", path, stream, code, body)
			}
		}
	}
	check := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			status := i.call("status.get", map[string]any{}, 0, "")
			if !status.OK || slices.Contains(status.Warnings, "records_degraded") || slices.Contains(status.Warnings, "record_maintenance_degraded") {
				t.Fatalf("unexpected status: %+v", status)
			}
			if slices.Contains(status.Warnings, "health_degraded") == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("warnings: %v", status.Warnings)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	check(true)
	if code, _ := i.request("POST", "/v1/chat/completions", "inference-secret", `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`); code != 422 {
		t.Fatalf("Auto ignored isolation: %d", code)
	}
	if _, err := db.Exec("DROP TRIGGER fail_health"); err != nil {
		t.Fatal(err)
	}
	check(false)
	var count int
	if err := db.QueryRow("SELECT count(*) FROM health_records WHERE json_extract(body,'$.state')='isolated' AND json_extract(body,'$.sequence')=4").Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected durable latest isolation before shutdown, got %d: %v", count, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	i.server.Close()
	i.close()
	i.start()
	result := i.call("models.get", map[string]any{"id": "fast"}, 0, "")
	if !result.OK || !strings.Contains(string(result.Data), `"state":"isolated"`) {
		t.Fatalf("restarted health: %s", result.Data)
	}
}

func healthRequest(t *testing.T, i *instance, path string, stream bool) (int, []byte, time.Duration) {
	t.Helper()
	req, err := http.NewRequest("POST", i.server.URL+path, strings.NewReader(fmt.Sprintf(`{"model":"fast","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"stream":%t}`, stream)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer inference-secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	start := time.Now()
	res, err := i.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, body, elapsed
}
