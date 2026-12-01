package utils

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func TestProxyMissingCAStopsBeforeConnection(t *testing.T) {
	t.Setenv("BIFROST_PROXY_TEST_MISSING_CA", "")
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	client := &fasthttp.Client{ReadTimeout: time.Second, WriteTimeout: time.Second}
	ConfigureProxy(client, &schemas.ProxyConfig{
		Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(proxy.URL),
		CACertPEM: schemas.NewSecretVar("env.BIFROST_PROXY_TEST_MISSING_CA"),
	}, noopLogger{})
	ConfigureDialer(client, true)
	defer client.CloseIdleConnections()
	var req fasthttp.Request
	var resp fasthttp.Response
	req.SetRequestURI("https://origin.invalid/test")
	err := client.Do(&req, &resp)
	if err == nil || !strings.Contains(err.Error(), "proxy.ca_cert_pem") || calls.Load() != 0 {
		t.Fatalf("expected CA configuration failure before connecting; err=%v proxy_calls=%d", err, calls.Load())
	}
}
