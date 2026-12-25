package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func TestCalibrationCLIWriteReadback(t *testing.T) {
	i := newInstance(t)
	i.provider()
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"schema", "models.put", "--url", i.server.URL}, nil, &out, &stderr); code != 0 {
		t.Fatalf("schema: %d %s", code, stderr.String())
	}
	var schema map[string]any
	if json.Unmarshal(out.Bytes(), &schema) != nil || !bytes.Contains(out.Bytes(), []byte(`"context_calibration"`)) {
		t.Fatal("calibration undiscoverable")
	}
	m := model("small", true)
	m["context_calibration"] = map[string]any{"factor_bps": 12500, "binding": map[string]any{"provider_id": "p", "upstream_name": "gpt-4o-mini", "endpoint": i.upstream.URL + "/v1", "protocol": "openai", "estimator_version": "semantic_bytes_v1", "coverage": "text_only"}}
	i.put("models.put", m)
	r := i.call("models.get", map[string]any{"id": "small"}, 0, "")
	var read struct{ Resource map[string]any }
	if !r.OK || json.Unmarshal(r.Data, &read) != nil || read.Resource["context_calibration"] == nil {
		t.Fatalf("readback: %s", r.Data)
	}
	delete(read.Resource, "health")
	delete(read.Resource, "automatic_effort_levels")
	read.Resource["description"] = "Changed through CLI"
	i.put("models.put", read.Resource)
	r = i.call("models.get", map[string]any{"id": "small"}, 0, "")
	if !r.OK || json.Unmarshal(r.Data, &read) != nil || read.Resource["context_calibration"].(map[string]any)["factor_bps"] != float64(12500) {
		t.Fatal("roundtrip lost calibration")
	}
}

func TestCalibrationInspectionMatchesGeneration(t *testing.T) {
	i := newInstance(t)
	received := make(chan map[string]json.RawMessage, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid generation request")
		}
		received <- body
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"c","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9}}`))
	}))
	defer up.Close()
	i.put("providers.put", map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	small := model("small", true)
	small["upstream_name"] = "small-upstream"
	small["capabilities"].(map[string]any)["context_limit"] = 256000
	small["context_calibration"] = map[string]any{"factor_bps": 12500, "binding": map[string]any{"provider_id": "p", "upstream_name": "small-upstream", "endpoint": up.URL + "/v1", "protocol": "openai", "estimator_version": "semantic_bytes_v1", "coverage": "text_only"}}
	large := model("large", true)
	large["upstream_name"] = "large-upstream"
	large["capabilities"].(map[string]any)["context_limit"] = 1000000
	i.put("models.put", small)
	i.put("models.put", large)
	long := strings.Repeat("x", 959549)
	for _, test := range []struct{ name, text, model, path string }{
		{"filtered", long, "large", "single_candidate"},
		{"fitting", "short", "small", "single_candidate"},
		{"fallback", long, "small", "context_estimate_fallback"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "fitting" {
				large["enabled"] = false
				i.put("models.put", large)
			}
			body := map[string]any{"model": "auto", "messages": []map[string]string{{"role": "system", "content": ""}, {"role": "user", "content": test.text}}, "max_completion_tokens": 8192}
			inspect := i.call("route.inspect", body, 0, "")
			var plan routing.Plan
			if !inspect.OK || json.Unmarshal(inspect.Data, &plan) != nil {
				t.Fatalf("inspect failed: %+v", inspect)
			}
			if plan.ModelID != test.model || plan.Path != test.path {
				t.Fatalf("inspect chose wrong model/path: %+v", plan)
			}
			if len(plan.CapacityChecks) == 0 {
				t.Fatal("inspection missing diagnostics")
			}
			select {
			case <-received:
				t.Fatal("inspection generated")
			default:
			}
			input, _ := json.Marshal(body)
			code, result := i.request("POST", "/v1/chat/completions", "inference-secret", string(input))
			if code != 200 {
				t.Fatalf("generation failed: %d %s", code, result)
			}
			var response struct{ Model string }
			json.Unmarshal(result, &response)
			if response.Model != test.model {
				t.Fatalf("generation differs from inspection: %s", result)
			}
			sent := <-received
			var messages []map[string]string
			if json.Unmarshal(sent["messages"], &messages) != nil || len(messages) != 2 || messages[1]["content"] != test.text {
				t.Fatal("generation lost full original input")
			}
			if string(sent["model"]) != `"`+test.model+`-upstream"` {
				t.Fatalf("wrong upstream: %s", sent["model"])
			}
		})
	}
}

func TestDynamicCLIWorkflow(t *testing.T) {
	i := newInstance(t)
	i.provider()
	i.put("models.put", model("alpha", true))
	i.put("models.put", model("beta", false))
	v := i.version()
	input := map[string]any{"model_id": "alpha"}
	restart := func() { i.server.Close(); i.close(); i.start() }
	for _, id := range []string{"calibration.get", "calibration.list", "calibration.reset"} {
		var out, stderr bytes.Buffer
		if cli.Run(context.Background(), []string{"schema", id, "--url", i.server.URL}, nil, &out, &stderr) != 0 || !strings.Contains(out.String(), id) {
			t.Fatal(id, stderr.String())
		}
		code, _ := i.request("POST", "/admin/v1/call/"+id, "inference-secret", `{"input":{}}`)
		if code != 401 && code != 403 {
			t.Fatal(id, code)
		}
	}
	for _, x := range []struct{ cursor, model string }{{"", "alpha"}, {"alpha", "beta"}} {
		in := map[string]any{"limit": 1}
		if x.cursor != "" {
			in["cursor"] = x.cursor
		}
		res := i.call("calibration.list", in, 0, "")
		if !res.OK || !strings.Contains(string(res.Data), `"model_id":"`+x.model+`"`) {
			t.Fatal(res.Error, string(res.Data))
		}
	}
	check := func(n int) {
		t.Helper()
		var detail struct {
			Queries int
			Enabled bool
			Groups  []json.RawMessage
		}
		r := i.call("calibration.get", input, 0, "")
		if !r.OK || json.Unmarshal(r.Data, &detail) != nil || !detail.Enabled || detail.Queries != n || len(detail.Groups) != 16 {
			t.Fatalf("expected %d observations: %v %.200s", n, r.Error, r.Data)
		}
	}
	generate := func() {
		t.Helper()
		code, body := i.request("POST", "/v1/chat/completions", "inference-secret", `{"model":"alpha","messages":[{"role":"user","content":"`+strings.Repeat("a", 5000)+`"}]}`)
		if code != 200 {
			t.Fatalf("%d %.200s", code, body)
		}
		restart()
		check(1)
		r := i.call("records.list", map[string]any{}, 0, "")
		if !r.OK || !bytes.Contains(r.Data, []byte(`"actual_input_tokens":3`)) || !bytes.Contains(r.Data, []byte(`"feedback_only":true`)) {
			t.Fatalf("missing record: %.1500s", r.Data)
		}
	}
	check(0)
	generate()
	if i.call("calibration.reset", input, v-1, "stale-reset").OK {
		t.Fatal("accepted stale reset")
	}
	if i.call("calibration.reset", map[string]any{"model_id": "alpha", "length_bucket": "short"}, v, "bad-scope").OK {
		t.Fatal("invalid scope")
	}
	for j, in := range []map[string]any{{"model_id": "alpha", "profile": "text", "length_bucket": "short"}, {"model_id": "alpha", "profile": "text"}, input} {
		key := []string{"leaf-reset", "profile-reset", "target-reset"}[j]
		res := i.call("calibration.reset", in, v, key)
		if !res.OK || i.version() != v {
			t.Fatal(res.Error, string(res.Data))
		}
		check(0)
		generate()
		again := i.call("calibration.reset", in, v, key)
		if !again.OK || !bytes.Equal(again.Data, res.Data) {
			t.Fatal("receipt replay failed")
		}
		if i.call("calibration.reset", map[string]any{"model_id": "beta"}, v, key).OK {
			t.Fatal("accepted key conflict")
		}
		check(1)
	}
}

func TestDynamicWireUsage(t *testing.T) {
	i := newInstance(t)
	payload := strings.Repeat("Z", 5000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream   bool
			Messages []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 1 || !bytes.Contains(body.Messages[0], []byte(payload)) {
			t.Error("changed request")
			w.WriteHeader(400)
			return
		}
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112,"prompt_tokens_details":{"cached_tokens":100}}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1234,"completion_tokens":1,"total_tokens":1235}}

data: [DONE]

`))
	}))
	defer upstream.Close()
	i.put("providers.put", map[string]any{"id": "p", "base_url": upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	i.put("models.put", model("alpha", true))
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			req, _ := http.NewRequest("POST", i.server.URL+path, strings.NewReader(fmt.Sprintf(`{"model":"auto","stream":%t,"messages":[{"role":"user","content":%q}],"max_tokens":100}`, stream, payload)))
			req.Header.Set("Authorization", "Bearer inference-secret")
			req.Header.Set("Content-Type", "application/json")
			if path == "/v1/messages" {
				req.Header.Set("anthropic-version", "2023-06-01")
			}
			res, err := i.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || !bytes.Contains(raw, []byte("OK")) {
				t.Fatalf("%s %t %s", path, stream, raw)
			}
		}
	}
	i.server.Close()
	i.close()
	i.start()
	result := i.call("records.list", map[string]any{}, 0, "")
	var data struct{ Records []routing.Record }
	if !result.OK || json.Unmarshal(result.Data, &data) != nil || len(data.Records) != 4 {
		t.Fatalf("missing attempts %.240s", result.Data)
	}
	counts := map[int64]int{}
	for _, rec := range data.Records {
		if len(rec.Attempts) != 1 || rec.Attempts[0].ContextUsage == nil {
			t.Fatal(rec)
		}
		counts[rec.Attempts[0].ContextUsage.Actual]++
	}
	if counts[1111] != 2 || counts[1234] != 2 {
		t.Fatal(counts)
	}
	detail := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
	var groups struct {
		Groups []struct {
			Method  string
			Queries int
		}
	}
	if json.Unmarshal(detail.Data, &groups) != nil {
		t.Fatal(detail.Error)
	}
	sums := map[string]int{}
	for _, g := range groups.Groups {
		sums[g.Method] += g.Queries
	}
	if sums[routing.ContextEstimatorVersion] != 2 || sums[routing.NativeContextEstimatorVersion] != 2 {
		t.Fatal(sums)
	}
}

func TestCalibrationRejectsBadChatEvidence(t *testing.T) {
	i := newInstance(t)
	replies := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, <-replies)
	}))
	defer up.Close()
	i.put("providers.put", map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
	i.put("models.put", model("alpha", true))
	msg := strings.Repeat("a", 5000)
	inspect := i.call("route.inspect", map[string]any{"model": "alpha", "messages": []map[string]string{{"role": "user", "content": msg}}}, 0, "")
	if !inspect.OK || bytes.Contains(inspect.Data, []byte(`"context_estimate"`)) || bytes.Contains(inspect.Data, []byte(`"capacity_checks"`)) || !bytes.Contains(inspect.Data, []byte(`"context_exact":false`)) {
		t.Errorf("explicit inspection: %.400s", inspect.Data)
	}
	for _, tc := range []struct{ finish, usage string }{
		{`"stop"`, `{"prompt_tokens":1111,"completion_tokens":123,"total_tokens":1112}`},
		{`"stop"`, `{"prompt_tokens":1000,"completion_tokens":1,"total_tokens":1001,"prompt_tokens_details":{"cached_tokens":2000}}`},
		{`"stop"`, `{"prompt_tokens":1111}`},
		{`null`, `{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}`},
	} {
		replies <- fmt.Sprintf(`{"id":"c","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":%s}],"usage":%s}`, tc.finish, tc.usage)
		code, out := i.request("POST", "/v1/chat/completions", "inference-secret", `{"model":"auto","messages":[{"role":"user","content":"`+msg+`"}]}`)
		if code != 200 || !bytes.Contains(out, []byte("OK")) {
			t.Fatalf("response changed: %d %.200s", code, out)
		}
	}
	i.server.Close()
	i.close()
	i.start()
	res := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
	var detail struct{ Queries int }
	if !res.OK || json.Unmarshal(res.Data, &detail) != nil || detail.Queries != 0 {
		t.Fatal("invalid samples", detail.Queries, res.Error)
	}
}

func TestConvertedUsageAndChatFinishEvidence(t *testing.T) {
	const good = `{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}`
	const bad = `{"prompt_tokens":1111,"completion_tokens":123,"total_tokens":1112}`
	const changed = `{"prompt_tokens":2222,"completion_tokens":1,"total_tokens":2223}`
	type sample struct {
		name, path, reason, first, tail string
		want                            int
	}
	cases := []sample{
		{"messages-json-invalid", "messages", "", "", bad, 0},
		{"messages-json-valid", "messages", "", "", good, 1},
		{"messages-sse-invalid", "messages", "stop", "", bad, 0},
		{"messages-sse-conflict", "messages", "stop", good, changed, 0},
		{"messages-sse-valid", "messages", "stop", "", good, 1},
		{"chat-sse-error", "chat/completions", "error", "", good, 0},
		{"chat-sse-incomplete", "chat/completions", "incomplete", "", good, 0},
		{"chat-sse-empty", "chat/completions", "", "null", good, 0},
		{"chat-sse-valid", "chat/completions", "stop", "", good, 1},
	}
	const dup = `{"prompt_tokens":2222,"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}`
	cached := func(k string, n int) string {
		return fmt.Sprintf(`{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112,"prompt_tokens_details":{"%s":%d}}`, k, n)
	}
	for _, path := range []string{"messages", "chat/completions"} {
		for _, tc := range []sample{
			{"duplicate-json", path, "", "", dup, 0},
			{"duplicate-sse", path, "stop", "", dup, 0},
			{"cache-conflict-sse", path, "stop", cached("cached_tokens", 200), cached("cached_tokens", 700), 0},
			{"cache-overflow-sse", path, "stop", cached("cached_tokens", 200), cached("cache_write_tokens", 1000), 0},
			{"cache-reverse-sse", path, "stop", cached("cache_write_tokens", 1000), cached("cached_tokens", 200), 0},
			{"cache-match-sse", path, "stop", cached("cached_tokens", 200), cached("cached_read_tokens", 200), 1},
			{"failed-sse", path, "stop", "", good, 0},
			{"truncated-sse", path, "stop", "", good, 0},
			{"native-conflict", path, "", "", `"cache_creation_input_tokens":2,`, 0},
			{"native-missing", path, "", "", "", 0},
			{"native-match", path, "", "", `"cache_creation_input_tokens":3000,`, 1},
		} {
			tc.name = path + "-" + tc.name
			cases = append(cases, tc)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i := newInstance(t)
			stream := strings.Contains(tc.name, "sse")
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if strings.Contains(tc.name, "native-") {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":"alpha","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1111,"output_tokens":1,%s"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0}}}`, tc.tail)
					return
				}
				if !stream {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"id":"c","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":%s}`, tc.tail)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				first := tc.first
				if first == "" {
					first = "null"
				}
				if strings.HasSuffix(tc.name, "failed-sse") {
					fmt.Fprint(w, `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":null}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"error"}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

`)
				} else {
					fmt.Fprintf(w, `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":%q}],"usage":%s}

`, tc.reason, first)
				}
				fmt.Fprintf(w, `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[],"usage":%s}

`, tc.tail)
				if strings.HasSuffix(tc.name, "truncated-sse") {
					fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":222`)
					return
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer up.Close()
			provider := map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"}
			if strings.Contains(tc.name, "native-") {
				provider["protocol"] = "anthropic"
			}
			i.put("providers.put", provider)
			i.put("models.put", model("alpha", true))
			req, err := http.NewRequest("POST", i.server.URL+"/v1/"+tc.path, strings.NewReader(fmt.Sprintf(`{"model":"auto","stream":%t,"max_tokens":100,"messages":[{"role":"user","content":%q}]}`, stream, strings.Repeat("a", 5000))))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer inference-secret")
			req.Header.Set("Content-Type", "application/json")
			if tc.path == "messages" {
				req.Header.Set("anthropic-version", "2023-06-01")
			}
			res, err := i.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || !bytes.Contains(body, []byte("OK")) {
				t.Fatalf("response %d %.200s", res.StatusCode, body)
			}
			i.server.Close()
			i.close()
			i.start()
			records := i.call("records.list", map[string]any{}, 0, "")
			var listed struct{ Records []routing.Record }
			if !records.OK || json.Unmarshal(records.Data, &listed) != nil || len(listed.Records) != 1 || len(listed.Records[0].Attempts) != 1 {
				t.Fatal("missing attempt")
			}
			wantInput := int64(tc.want * 1111)
			if strings.HasSuffix(tc.name, "native-match") {
				wantInput = 4111
			}
			if usage := listed.Records[0].Attempts[0].ContextUsage; usage == nil || usage.Actual != wantInput {
				t.Fatalf("usage=%+v want input=%d", usage, wantInput)
			}
			result := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
			var data struct{ Queries int }
			if !result.OK || json.Unmarshal(result.Data, &data) != nil || data.Queries != tc.want {
				t.Fatalf("queries=%d want=%d", data.Queries, tc.want)
			}
		})
	}
}

func TestCalibrationDuplicateUsageAndFinishRegression(t *testing.T) {
	t.Run("anthropic-chat-json-duplicate-usage", func(t *testing.T) {
		i := newInstance(t)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"alpha","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":9999,"input_tokens":1111,"output_tokens":1,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0}}}`)
		}))
		defer up.Close()
		i.put("providers.put", map[string]any{"id": "p", "protocol": "anthropic", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
		i.put("models.put", model("alpha", true))
		code, body := i.request("POST", "/v1/chat/completions", "inference-secret", fmt.Sprintf(`{"model":"auto","stream":false,"max_tokens":100,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", 5000)))
		if code != 200 || !bytes.Contains(body, []byte("OK")) {
			t.Fatalf("response %d %.200s", code, body)
		}
		i.server.Close()
		i.close()
		i.start()
		records := i.call("records.list", map[string]any{}, 0, "")
		var listed struct{ Records []routing.Record }
		if !records.OK || json.Unmarshal(records.Data, &listed) != nil || len(listed.Records) != 1 || len(listed.Records[0].Attempts) != 1 || listed.Records[0].Attempts[0].ContextUsage == nil || listed.Records[0].Attempts[0].ContextUsage.Actual != 0 {
			t.Fatalf("expected actual=0 in record: %.400s", records.Data)
		}
		result := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
		var data struct{ Queries int }
		if !result.OK || json.Unmarshal(result.Data, &data) != nil || data.Queries != 0 {
			t.Fatalf("queries=%d want=0", data.Queries)
		}
	})

	t.Run("anthropic-chat-sse-duplicate-usage", func(t *testing.T) {
		i := newInstance(t)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"alpha\",\"content\":[],\"usage\":{\"input_tokens\":9999,\"input_tokens\":1111,\"output_tokens\":0,\"cache_creation_input_tokens\":3000,\"cache_creation\":{\"ephemeral_5m_input_tokens\":3000,\"ephemeral_1h_input_tokens\":0}}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":1}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer up.Close()
		i.put("providers.put", map[string]any{"id": "p", "protocol": "anthropic", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
		i.put("models.put", model("alpha", true))
		code, body := i.request("POST", "/v1/chat/completions", "inference-secret", fmt.Sprintf(`{"model":"auto","stream":true,"max_tokens":100,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", 5000)))
		if code != 200 || !bytes.Contains(body, []byte("OK")) {
			t.Fatalf("response %d %.200s", code, body)
		}
		i.server.Close()
		i.close()
		i.start()
		records := i.call("records.list", map[string]any{}, 0, "")
		var listed struct{ Records []routing.Record }
		if !records.OK || json.Unmarshal(records.Data, &listed) != nil || len(listed.Records) != 1 || len(listed.Records[0].Attempts) != 1 || listed.Records[0].Attempts[0].ContextUsage == nil || listed.Records[0].Attempts[0].ContextUsage.Actual != 0 {
			t.Fatalf("expected actual=0 in record: %.400s", records.Data)
		}
		result := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
		var data struct{ Queries int }
		if !result.OK || json.Unmarshal(result.Data, &data) != nil || data.Queries != 0 {
			t.Fatalf("queries=%d want=0", data.Queries)
		}
	})

	t.Run("anthropic-chat-sse-message-delta-duplicate-usage", func(t *testing.T) {
		i := newInstance(t)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"alpha\",\"content\":[],\"usage\":{\"input_tokens\":1111,\"output_tokens\":0,\"cache_creation_input_tokens\":3000,\"cache_creation\":{\"ephemeral_5m_input_tokens\":3000,\"ephemeral_1h_input_tokens\":0}}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"input_tokens\":9999,\"input_tokens\":1111,\"output_tokens\":1}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer up.Close()
		i.put("providers.put", map[string]any{"id": "p", "protocol": "anthropic", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
		i.put("models.put", model("alpha", true))
		code, body := i.request("POST", "/v1/chat/completions", "inference-secret", fmt.Sprintf(`{"model":"auto","stream":true,"max_tokens":100,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", 5000)))
		if code != 200 || !bytes.Contains(body, []byte("OK")) {
			t.Fatalf("response %d %.200s", code, body)
		}
		i.server.Close()
		i.close()
		i.start()
		result := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
		var data struct{ Queries int }
		if !result.OK || json.Unmarshal(result.Data, &data) != nil || data.Queries != 0 {
			t.Fatalf("queries=%d want=0", data.Queries)
		}
	})

	for _, path := range []string{"chat/completions", "messages"} {
		t.Run("duplicate-finish-without-usage-"+path, func(t *testing.T) {
			i := newInstance(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":null}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"error","finish_reason":"stop"}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[],"usage":{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}}

data: [DONE]

`)
			}))
			defer up.Close()
			i.put("providers.put", map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"})
			i.put("models.put", model("alpha", true))
			req, err := http.NewRequest("POST", i.server.URL+"/v1/"+path, strings.NewReader(fmt.Sprintf(`{"model":"auto","stream":true,"max_tokens":100,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", 5000))))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer inference-secret")
			req.Header.Set("Content-Type", "application/json")
			if path == "messages" {
				req.Header.Set("anthropic-version", "2023-06-01")
			}
			res, err := i.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || !bytes.Contains(body, []byte("OK")) {
				t.Fatalf("response %d %.200s", res.StatusCode, body)
			}
			i.server.Close()
			i.close()
			i.start()
			records := i.call("records.list", map[string]any{}, 0, "")
			var listed struct{ Records []routing.Record }
			if !records.OK || json.Unmarshal(records.Data, &listed) != nil || len(listed.Records) != 1 || len(listed.Records[0].Attempts) != 1 || listed.Records[0].Attempts[0].ContextUsage == nil || listed.Records[0].Attempts[0].ContextUsage.Actual != 0 {
				t.Fatalf("expected actual=0 in record: %.400s", records.Data)
			}
			result := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
			var data struct{ Queries int }
			if !result.OK || json.Unmarshal(result.Data, &data) != nil || data.Queries != 0 {
				t.Fatalf("queries=%d want=0", data.Queries)
			}
		})
	}
}

func TestCalibrationSSEZeroPlaceholderRegression(t *testing.T) {
	const (
		stepfunSSE = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\",\"reasoning\":\"We\",\"reasoning_content\":\"We\"}}],\"usage\":{\"prompt_tokens\":930,\"completion_tokens\":1,\"total_tokens\":931,\"prompt_tokens_details\":{\"cached_read_tokens\":768,\"cached_tokens\":768,\"cache_write_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":1}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"}}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":930,\"completion_tokens\":24,\"total_tokens\":954,\"prompt_tokens_details\":{\"cached_read_tokens\":768,\"cached_tokens\":768,\"cache_write_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":21}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":930,\"completion_tokens\":24,\"total_tokens\":954,\"prompt_tokens_details\":{\"cached_read_tokens\":768,\"cached_tokens\":768,\"cache_write_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":21}}}\n\n" +
			"data: [DONE]\n\n"
		stepfunCacheHitSSE = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}],\"usage\":{\"prompt_tokens\":1230,\"completion_tokens\":0,\"total_tokens\":1230,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\",\"reasoning\":\"We\"}}],\"usage\":{\"prompt_tokens\":1230,\"completion_tokens\":1,\"total_tokens\":1231,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":1}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"}}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1230,\"completion_tokens\":21,\"total_tokens\":1251,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":18}}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[],\"usage\":{\"cached_tokens\":1024,\"prompt_tokens\":1230,\"completion_tokens\":21,\"total_tokens\":1251,\"prompt_tokens_details\":{\"cached_tokens\":1024},\"completion_tokens_details\":{\"reasoning_tokens\":18}}}\n\n" +
			"data: [DONE]\n\n"
		stepfunNoTrailingUsageSSE = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}],\"usage\":{\"prompt_tokens\":930,\"completion_tokens\":1,\"total_tokens\":931}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0}}\n\n" +
			"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"step-5\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"
		bigmodelPrefixSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"alpha\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
		bigmodelSSE = bigmodelPrefixSSE +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"input_tokens\":931,\"output_tokens\":19,\"cache_read_input_tokens\":0,\"server_tool_use\":{\"web_search_requests\":0},\"service_tier\":\"standard\"}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		bigmodelCacheHitSSE = bigmodelPrefixSSE +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"cache_read_input_tokens\":1000,\"output_tokens\":19}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		bigmodelNullCreationSSE = bigmodelPrefixSSE +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":19,\"cache_creation\":null}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	)
	for _, tc := range []struct {
		name        string
		path        string
		anthropic   bool
		body        string
		wantInput   int64
		wantQueries int
	}{
		{name: "stepfun-chat-sse", path: "chat/completions", body: stepfunSSE, wantInput: 930, wantQueries: 1},
		{name: "stepfun-messages-sse", path: "messages", body: stepfunSSE, wantInput: 930, wantQueries: 1},
		{name: "stepfun-chat-sse-cache-hit", path: "chat/completions", body: stepfunCacheHitSSE, wantInput: 1230, wantQueries: 1},
		{name: "stepfun-messages-sse-cache-hit", path: "messages", body: stepfunCacheHitSSE, wantInput: 1230, wantQueries: 1},
		{name: "stepfun-messages-sse-zero-mid-no-trailing-usage", path: "messages", body: stepfunNoTrailingUsageSSE, wantInput: 930, wantQueries: 1},
		{name: "bigmodel-chat-sse", path: "chat/completions", anthropic: true, body: bigmodelSSE, wantInput: 931, wantQueries: 1},
		{name: "bigmodel-messages-sse", path: "messages", anthropic: true, body: bigmodelSSE, wantInput: 931, wantQueries: 1},
		{name: "bigmodel-chat-sse-100pct-cache-hit", path: "chat/completions", anthropic: true, body: bigmodelCacheHitSSE, wantInput: 1000, wantQueries: 1},
		{name: "bigmodel-messages-sse-100pct-cache-hit", path: "messages", anthropic: true, body: bigmodelCacheHitSSE, wantInput: 1000, wantQueries: 1},
		{name: "bigmodel-chat-sse-cache-creation-null", path: "chat/completions", anthropic: true, body: bigmodelNullCreationSSE, wantInput: 0, wantQueries: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := newInstance(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.body)
			}))
			defer up.Close()
			prov := map[string]any{"id": "p", "base_url": up.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"}
			if tc.anthropic {
				prov["protocol"] = "anthropic"
			}
			i.put("providers.put", prov)
			i.put("models.put", model("alpha", true))
			req, err := http.NewRequest("POST", i.server.URL+"/v1/"+tc.path, strings.NewReader(fmt.Sprintf(`{"model":"auto","stream":true,"max_tokens":100,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", 5000))))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer inference-secret")
			req.Header.Set("Content-Type", "application/json")
			if tc.path == "messages" {
				req.Header.Set("anthropic-version", "2023-06-01")
			}
			res, err := i.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || !bytes.Contains(body, []byte("OK")) {
				t.Fatalf("response %d %.200s", res.StatusCode, body)
			}
			if tc.name == "stepfun-messages-sse-cache-hit" && (!bytes.Contains(body, []byte(`"cache_read_input_tokens":1024`)) || !bytes.Contains(body, []byte(`"input_tokens":206`))) {
				t.Fatalf("expected cache_read_input_tokens=1024 and input_tokens=206 in Messages SSE: %.600s", body)
			}
			i.server.Close()
			i.close()
			i.start()
			records := i.call("records.list", map[string]any{}, 0, "")
			var listed struct{ Records []routing.Record }
			if !records.OK || json.Unmarshal(records.Data, &listed) != nil || len(listed.Records) != 1 || len(listed.Records[0].Attempts) != 1 || listed.Records[0].Attempts[0].ContextUsage == nil || listed.Records[0].Attempts[0].ContextUsage.Actual != tc.wantInput {
				t.Fatalf("expected actual=%d in record: %.400s", tc.wantInput, records.Data)
			}
			result := i.call("calibration.get", map[string]any{"model_id": "alpha"}, 0, "")
			var data struct{ Queries int }
			if !result.OK || json.Unmarshal(result.Data, &data) != nil || data.Queries != tc.wantQueries {
				t.Fatalf("queries=%d want=%d", data.Queries, tc.wantQueries)
			}
		})
	}
}
