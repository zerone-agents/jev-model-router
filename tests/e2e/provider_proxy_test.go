package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
	"github.com/zerone-agents/jev-model-router/internal/transport/cli"
)

func proxyResource(t *testing.T, i *instance, want any) map[string]any {
	t.Helper()
	r := i.call("providers.get", map[string]string{"id": "p"}, 0, "")
	var d struct{ Resource map[string]any }
	if !r.OK || json.Unmarshal(r.Data, &d) != nil {
		t.Fatalf("provider read: %s %v", r.Data, r.Error)
	}
	if got, ok := d.Resource["proxy_url"]; !ok || got != want {
		t.Fatalf("proxy readback=%v present=%v want=%v", got, ok, want)
	}
	// Only the resource is writable: endpoint and api_key_masked belong to the
	// read envelope, not a providers.put replacement.
	return d.Resource
}

func proxyProbe(t *testing.T, i *instance) {
	t.Helper()
	r := i.call("models.test", map[string]string{"id": "probe"}, 0, "")
	var d struct{ OK bool }
	if !r.OK || json.Unmarshal(r.Data, &d) != nil || !d.OK {
		t.Fatalf("probe: %s %v", r.Data, r.Error)
	}
}

func TestAgentProviderProxyLifecycle(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			i := newInstance(t)
			i.server.Close()
			i.close()
			t.Setenv("PROXY_TEST_MASTER", strings.Repeat("ab", 32))
			i.cfg.EncryptionKeyRef = "env:PROXY_TEST_MASTER"
			i.start()
			p := proxytest.Start(t, proxytest.Options{Protocol: protocol, HTTPResponsePrefix: "HTTP/1.1 100 Continue\r\n\r\n"})
			var out, stderr bytes.Buffer
			if cli.Run(context.Background(), []string{"schema", "--url", i.server.URL}, nil, &out, &stderr) != 0 {
				t.Fatal("schema discovery failed", stderr.String())
			}
			var schema struct {
				Data []struct {
					ID          string
					InputSchema struct{ Properties map[string]any } `json:"input_schema"`
				}
			}
			if err := json.Unmarshal(out.Bytes(), &schema); err != nil {
				t.Fatal(err)
			}
			discovered := false
			for _, cap := range schema.Data {
				if cap.ID == "providers.put" {
					_, discovered = cap.InputSchema.Properties["proxy_url"]
				}
			}
			if !discovered {
				t.Fatal("runtime schema has no proxy_url input")
			}
			i.put("providers.put", map[string]any{"id": "p", "base_url": i.upstream.URL + "/v1", "api_key": "proxy-initial-secret"})
			resource := proxyResource(t, i, nil)
			delete(resource, "secret_ref")
			resource["api_key"] = "proxy-rotated-secret"
			resource["proxy_url"] = strings.ToUpper(protocol) + strings.TrimPrefix(p.URL(), protocol) + "/"
			v := i.version()
			saved := i.call("providers.put", resource, v, "set-proxy")
			if !saved.OK {
				t.Fatal(saved.Error)
			}
			proxyResource(t, i, p.URL())
			listed := i.call("providers.list", map[string]any{}, 0, "")
			if !listed.OK || !bytes.Contains(listed.Data, []byte(p.URL())) {
				t.Fatalf("list missing proxy: %s", listed.Data)
			}
			i.put("models.put", model("probe", false))
			if i.calls.Load() != 0 || len(p.Requests()) != 0 {
				t.Fatal("configuration save performed network I/O")
			}
			beforeProbe := i.version()
			proxyProbe(t, i)
			m := i.call("models.get", map[string]string{"id": "probe"}, 0, "")
			if !m.OK || !bytes.Contains(m.Data, []byte(`"enabled":false`)) || i.version() != beforeProbe {
				t.Fatal("disabled model probe changed configuration")
			}
			if len(p.Requests()) != 1 {
				t.Fatal("disabled probe bypassed proxy")
			}
			i.server.Close()
			i.close()
			i.start()
			replay := i.call("providers.put", resource, v, "set-proxy")
			if !replay.OK || replay.Meta.OperationID != saved.Meta.OperationID || i.version() != beforeProbe {
				t.Fatal("restart changed original-input replay")
			}
			proxyResource(t, i, p.URL())
			replacement := proxyResource(t, i, p.URL())
			delete(replacement, "proxy_url")
			i.put("providers.put", replacement)
			proxyResource(t, i, p.URL())
			proxyProbe(t, i)
			if len(p.Requests()) != 2 {
				t.Fatal("omitted proxy stopped being used")
			}
			replacement = proxyResource(t, i, p.URL())
			replacement["proxy_url"] = nil
			stale := i.call("providers.put", replacement, v, "clear-proxy")
			if stale.OK || stale.Error == nil || stale.Error.Code != "config_conflict" {
				t.Fatalf("expected version conflict: %+v", stale.Error)
			}
			cleared := i.call("providers.put", replacement, i.version(), "clear-proxy")
			if !cleared.OK {
				t.Fatal(cleared.Error)
			}
			proxyResource(t, i, nil)
			proxyProbe(t, i)
			if len(p.Requests()) != 2 || i.calls.Load() != 3 {
				t.Fatal("explicit null did not restore direct transport")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := p.WaitForClosedConnections(ctx, 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func proxyRecords(t *testing.T, r management.Result, wantAttempts int, wantModel string) {
	t.Helper()
	var d struct {
		Records []struct {
			ModelID  string `json:"model_id"`
			Attempts []struct {
				ModelID string `json:"model_id"`
				Index   int
			}
		}
	}
	if !r.OK || json.Unmarshal(r.Data, &d) != nil || len(d.Records) != 1 {
		t.Fatalf("records: %s %v", r.Data, r.Error)
	}
	record := d.Records[0]
	if len(record.Attempts) != wantAttempts || record.ModelID != wantModel {
		t.Fatalf("attempts=%d model=%s, data=%s", len(record.Attempts), record.ModelID, r.Data)
	}
	for index, a := range record.Attempts {
		if a.Index != index+1 || a.ModelID != string(rune('a'+index)) {
			t.Fatalf("attempt order: %s", r.Data)
		}
	}
}

func TestAgentProviderProxyFallback(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, auto := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/auto=%v/stream=%v", protocol, auto, stream), func(t *testing.T) {
					i := newInstance(t)
					var directHits atomic.Int32
					denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { directHits.Add(1); w.WriteHeader(500) }))
					defer denied.Close()
					bad := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: proxytest.Reject})
					good := proxytest.Start(t, proxytest.Options{Protocol: protocol})
					global := proxytest.Start(t, proxytest.Options{Protocol: "http", Mode: proxytest.Reject})
					for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
						t.Setenv(key, global.URL())
					}
					t.Setenv("NO_PROXY", "*")
					t.Setenv("no_proxy", "*")
					i.put("providers.put", map[string]any{"id": "p", "base_url": denied.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY", "proxy_url": bad.URL()})
					i.put("providers.put", map[string]any{"id": "q", "base_url": i.upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY", "proxy_url": good.URL()})
					i.put("models.put", model("a", true))
					b := model("b", true)
					b["provider_id"] = "q"
					i.put("models.put", b)
					i.put("decision.put", map[string]any{"base_url": i.upstream.URL, "model": "jev", "secret_ref": "env:TEST_PROVIDER_KEY"})
					selected := "a"
					if auto {
						selected = "auto"
					}
					code, body := i.request("POST", "/v1/chat/completions", "inference-secret", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":%v}`, selected, stream))
					if auto {
						if code != 200 || !bytes.Contains(body, []byte(`"model":"b"`)) || (stream && !bytes.Contains(body, []byte("[DONE]"))) {
							t.Fatalf("fallback: %d %s", code, body)
						}
						if len(good.Requests()) != 1 {
							t.Fatal("fallback did not use second provider's proxy")
						}
						proxyRecords(t, i.call("records.list", map[string]any{}, 0, ""), 2, "b")
						captures := i.call("records.capture.list", map[string]any{}, 0, "")
						if !captures.OK || !bytes.Contains(captures.Data, []byte(`"captures":[]`)) {
							t.Fatalf("successful fallback capture: %s", captures.Data)
						}
					} else {
						if (code == 200 && !bytes.Contains(body, []byte(`"error"`))) || len(good.Requests()) != 0 {
							t.Fatalf("explicit request switched: %d %s", code, body)
						}
						proxyRecords(t, i.call("records.list", map[string]any{}, 0, ""), 1, "a")
					}
					if directHits.Load() != 0 || len(bad.Requests()) != 1 || len(global.Requests()) != 0 {
						t.Fatalf("policy bypass: direct=%d configured=%d global=%d", directHits.Load(), len(bad.Requests()), len(global.Requests()))
					}
				})
			}
		}
	}
}
