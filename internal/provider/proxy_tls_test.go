package provider_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

const proxyTLSChildEnv = "JEV_ROUTER_TEST_PROXY_TLS_CHILD"

// Fallback roots are process-global. Run the real provider transport in a child
// so this fixture cannot change certificate validation in any other test.
func TestProviderProxyTLS(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestProviderProxyTLSChild$", "-test.v", "-test.timeout=35s")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, proxyTLSChildEnv+"=") && !strings.HasPrefix(entry, "GODEBUG=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	var debug []string
	for _, option := range strings.Split(os.Getenv("GODEBUG"), ",") {
		if option != "" && !strings.HasPrefix(option, "x509usefallbackroots=") {
			debug = append(debug, option)
		}
	}
	debug = append(debug, "x509usefallbackroots=1")
	cmd.Env = append(cmd.Env, proxyTLSChildEnv+"=1", "GODEBUG="+strings.Join(debug, ","))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated TLS proxy checks: %v\n%s", err, output)
	}
	t.Log(string(output))
}

func TestProviderProxyTLSChild(t *testing.T) {
	if os.Getenv(proxyTLSChildEnv) != "1" {
		t.Skip("run by TestProviderProxyTLS with isolated trust roots")
	}
	trustedCA, trustedKey := proxyTLSCA(t)
	untrustedCA, untrustedKey := proxyTLSCA(t)
	roots := x509.NewCertPool()
	roots.AddCert(trustedCA)
	x509.SetFallbackRoots(roots)
	cases := []struct {
		name        string
		cert        tls.Certificate
		wantSuccess bool
	}{
		{"trusted", proxyTLSCertificate(t, trustedCA, trustedKey, "origin.invalid"), true},
		{"untrusted", proxyTLSCertificate(t, untrustedCA, untrustedKey, "origin.invalid"), false},
		{"wrong_hostname", proxyTLSCertificate(t, trustedCA, trustedKey, "other.invalid"), false},
	}
	for _, proxyProtocol := range []string{"http", "socks5"} {
		for _, protocol := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, stream := range []bool{false, true} {
				for _, tc := range cases {
					t.Run(fmt.Sprintf("%s/%s/stream=%v/%s", proxyProtocol, protocol, stream, tc.name), func(t *testing.T) {
						checkProviderProxyTLS(t, proxyProtocol, protocol, stream, tc.cert, tc.wantSuccess)
					})
				}
			}
		}
	}
}

func checkProviderProxyTLS(t *testing.T, proxyProtocol string, protocol routing.ProviderProtocol, stream bool, certificate tls.Certificate, wantSuccess bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	sni := make(chan string, 4)
	var requests atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		defer r.Body.Close()
		wantPath := "/v1/chat/completions"
		if protocol == routing.ProtocolAnthropic {
			wantPath = "/v1/messages"
			if r.Header.Get("X-Api-Key") != "fixture-key" {
				t.Error("missing Anthropic authentication")
			}
		} else if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("missing OpenAI authentication")
		}
		if r.Method != http.MethodPost || r.URL.Path != wantPath || r.Host != "origin.invalid" || r.TLS == nil {
			t.Errorf("unexpected HTTPS request: %s %s host=%q TLS=%v", r.Method, r.URL.Path, r.Host, r.TLS != nil)
		}
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Stream != stream {
			t.Errorf("request stream=%v want %v; decode error=%v", body.Stream, stream, err)
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		fmt.Fprint(w, proxyTLSResponse(protocol, stream))
		if stream {
			w.(http.Flusher).Flush()
		}
	}))
	origin.Config.ReadHeaderTimeout = 2 * time.Second
	origin.Config.ErrorLog = log.New(io.Discard, "", 0)
	origin.TLS = &tls.Config{
		Certificates: []tls.Certificate{certificate},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case sni <- hello.ServerName:
			default:
				t.Error("unexpected repeated TLS handshake")
			}
			return nil, nil
		},
	}
	origin.StartTLS()
	t.Cleanup(func() { origin.CloseClientConnections(); origin.Close() })
	p := proxytest.Start(t, proxytest.Options{
		Protocol: proxyProtocol,
		Dial: func(ctx context.Context, network, authority string) (net.Conn, error) {
			if authority != "origin.invalid:443" {
				return nil, fmt.Errorf("unexpected proxy authority %q", authority)
			}
			// Resolve the synthetic target at the proxy, never with local DNS.
			return (&net.Dialer{}).DialContext(ctx, network, origin.Listener.Addr().String())
		},
	})
	g, err := provider.New(func(string) ([]byte, error) { return []byte("fixture-key"), nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		p.Close()
		origin.CloseClientConnections()
		done := make(chan error, 1)
		go func() { done <- g.(io.Closer).Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("provider shutdown did not finish after closing fixture sockets")
		}
	})
	proxyURL := p.URL()
	target := routing.Target{
		Provider: routing.Provider{ID: "tls-provider", BaseURL: "https://origin.invalid/v1", SecretRef: "env:KEY", Protocol: protocol, ProxyURL: &proxyURL},
		Model:    routing.Model{ID: "tls-model", ProviderID: "tls-provider", UpstreamName: "fixture", Enabled: true, Location: "cloud", Capabilities: routing.Capabilities{ContextLimit: 8192}},
	}
	text, terminals, err := invokeProxyTLS(ctx, g, target, stream)
	if wantSuccess {
		if err != nil || text != "tls-ok" || terminals != 1 {
			t.Errorf("HTTPS completion text=%q terminals=%d error=%v", text, terminals, err)
		}
		if got := requests.Load(); got != 1 {
			t.Errorf("HTTPS request count=%d want 1", got)
		}
	} else {
		if err == nil || text != "" || terminals != 0 {
			t.Errorf("invalid certificate accepted: text=%q terminals=%d error=%v", text, terminals, err)
		}
		if got := requests.Load(); got != 0 {
			t.Errorf("invalid certificate received %d HTTP requests", got)
		}
	}
	if err := p.WaitForHandshakes(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if got := p.Requests(); len(got) != 1 || got[0].Command != "CONNECT" || got[0].Authority != "origin.invalid:443" {
		t.Errorf("unexpected proxy handshakes: %+v", got)
	}
	select {
	case got := <-sni:
		if got != "origin.invalid" {
			t.Errorf("SNI=%q want origin.invalid", got)
		}
	case <-ctx.Done():
		t.Error("origin did not observe a TLS ClientHello")
	}
	if err := p.WaitForClosedConnections(ctx, 1); err != nil || p.ActiveConnections() != 0 {
		t.Errorf("completed TLS request retained proxy sockets: %v, active=%d", err, p.ActiveConnections())
	}
}

func invokeProxyTLS(ctx context.Context, g routing.Generator, target routing.Target, streaming bool) (string, int, error) {
	request := provider.TestRequest()
	request.Stream = streaming
	var text strings.Builder
	terminals := 0
	consume := func(event routing.Completion) error {
		for _, choice := range event.Choices {
			if choice.FinishReason != nil {
				terminals++
			}
			message := choice.Message
			if message == nil {
				message = choice.Delta
			}
			if message != nil && len(message.Content) != 0 && string(message.Content) != "null" {
				var content string
				if err := json.Unmarshal(message.Content, &content); err != nil {
					return err
				}
				text.WriteString(content)
			}
		}
		return nil
	}
	if !streaming {
		out, err := g.Complete(ctx, target, request)
		if err == nil {
			err = consume(out)
		}
		return text.String(), terminals, err
	}
	out, err := g.Stream(ctx, target, request)
	if err != nil {
		return "", 0, err
	}
	defer out.Close()
	for {
		event, err := out.Next(ctx)
		if err == io.EOF {
			return text.String(), terminals, nil
		}
		if err != nil {
			return text.String(), terminals, err
		}
		if err = consume(event); err != nil {
			return text.String(), terminals, err
		}
	}
}

func proxyTLSResponse(protocol routing.ProviderProtocol, stream bool) string {
	if protocol == routing.ProtocolOpenAI {
		if !stream {
			return `{"id":"tls","choices":[{"index":0,"message":{"role":"assistant","content":"tls-ok"},"finish_reason":"stop"}]}`
		}
		return "data: {\"id\":\"tls\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"tls-ok\"}}]}\n\ndata: {\"id\":\"tls\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	}
	if !stream {
		return `{"id":"tls","type":"message","role":"assistant","model":"fixture","content":[{"type":"text","text":"tls-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	}
	frame := func(event, body string) string { return "event: " + event + "\ndata: " + body + "\n\n" }
	return frame("message_start", `{"type":"message_start","message":{"id":"tls","type":"message","role":"assistant","model":"fixture","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`) +
		frame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		frame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"tls-ok"}}`) +
		frame("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		frame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`) +
		frame("message_stop", `{"type":"message_stop"}`)
}

func proxyTLSCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "proxy fixture CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed, key
}

func proxyTLSCertificate(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, hostname string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{hostname}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
