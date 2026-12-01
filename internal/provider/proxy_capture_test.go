package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

func TestProxyErrorsAreNotUpstreamDiagnostics(t *testing.T) {
	for _, kind := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, api := range []string{"chat", "messages"} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%v", kind, wire, api, stream), func(t *testing.T) {
						var direct atomic.Int32
						up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct.Add(1); fmt.Fprint(w, success) }))
						defer up.Close()
						p := proxytest.Start(t, proxytest.Options{Protocol: kind, Mode: proxytest.Reject, HTTPResponsePrefix: "HTTP/1.1 103 Early Hints\r\nX-Request-Id: interim-header-sentinel\r\n\r\n", RejectBody: `<html>proxy-body-sentinel API_KEY_ECHO_SENTINEL authentication_error insufficient_quota</html>`, RejectHeaders: http.Header{"Retry-After": []string{"3600"}, "X-Request-Id": []string{"proxy-header-sentinel"}}})
						target := proxyTarget(up.URL, p.URL())
						target.Provider.Protocol = wire
						g := generator(t).(*bifrostGenerator)
						g.resolve = func(string) ([]byte, error) { return []byte("API_KEY_ECHO_SENTINEL"), nil }
						collector := &failurecapture.Collector{}
						ctx, cancel := context.WithTimeout(failurecapture.WithCollector(context.Background(), collector), 3*time.Second)
						defer cancel()
						_, err := invokeProxyPath(ctx, g, target, api, stream)
						if err == nil {
							t.Fatal("rejected proxy succeeded")
						}
						publicError := err.Error()
						var upstream *routing.UpstreamError
						if errors.As(err, &upstream) {
							t.Fatal("proxy reply became upstream response")
						}
						outcome := routing.HealthOutcome(err)
						if outcome.Kind != health.Transient || outcome.Status != 0 || outcome.Code != "" || !outcome.RetryAt.IsZero() {
							t.Fatalf("proxy reply attributed to model credential/quota: %+v", outcome)
						}
						if direct.Load() != 0 || len(p.Requests()) != 1 {
							t.Fatal("proxy failure retried directly or bypassed proxy")
						}
						if err = p.WaitForClosedConnections(ctx, 1); err != nil {
							t.Fatal(err)
						}
						evidence := string(collector.Evidence())
						for _, sentinel := range []string{"interim-header-sentinel", "proxy-body-sentinel", "proxy-header-sentinel", "API_KEY_ECHO_SENTINEL", "authentication_error", "insufficient_quota", "Retry-After"} {
							if strings.Contains(evidence+publicError, sentinel) {
								t.Fatalf("proxy metadata entered failure capture: %s", sentinel)
							}
						}
						var captured struct {
							Exchanges []struct {
								Status          int
								ResponseHeaders map[string]string `json:"response_headers"`
								ParsedErrorType string            `json:"parsed_error_type"`
							}
						}
						if err = json.Unmarshal([]byte(evidence), &captured); err != nil {
							t.Fatal(err)
						}
						for _, exchange := range captured.Exchanges {
							if exchange.Status != 0 || len(exchange.ResponseHeaders) > 0 || exchange.ParsedErrorType != "" {
								t.Fatal("proxy response survived SDK failure capture")
							}
						}
					})
				}
			}
		}
	}
}

func TestProviderProxyKeepsTunneledUpstreamDiagnostics(t *testing.T) {
	for _, kind := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", kind, wire, stream), func(t *testing.T) {
					up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						io.Copy(io.Discard, r.Body)
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Retry-After", "60")
						w.WriteHeader(429)
						fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_error","message":"upstream-sentinel"}}`)
					}))
					defer up.Close()
					p := proxytest.Start(t, proxytest.Options{Protocol: kind})
					target := proxyTarget(up.URL, p.URL())
					target.Provider.Protocol = wire
					collector := &failurecapture.Collector{}
					ctx, cancel := context.WithTimeout(failurecapture.WithCollector(context.Background(), collector), 3*time.Second)
					defer cancel()
					_, err := invokeProxyPath(ctx, generator(t).(*bifrostGenerator), target, "chat", stream)
					var upstream *routing.UpstreamError
					if !errors.As(err, &upstream) || upstream.Status != 429 {
						t.Fatalf("lost tunneled response: %v", err)
					}
					details, _ := json.Marshal(upstream.Details)
					if !strings.Contains(string(details), "upstream-sentinel") || !strings.Contains(string(collector.Evidence()), `"status":429`) {
						t.Fatal("lost actual upstream diagnostics")
					}
					if err = p.WaitForClosedConnections(ctx, 1); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
}
