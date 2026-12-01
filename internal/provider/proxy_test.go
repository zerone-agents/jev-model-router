package provider

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func proxyTarget(endpoint, proxy string) routing.Target {
	t := target(endpoint)
	if proxy != "" {
		t.Provider.ProxyURL = &proxy
	}
	return t
}

func TestProviderProxyCacheIsolation(t *testing.T) {
	g := generator(t).(*bifrostGenerator)
	direct, release, _, err := g.acquire(target("http://origin.invalid/v1"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	a, release, _, err := g.acquire(proxyTarget("http://origin.invalid/v1", "http://a:7890"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	b, release, _, err := g.acquire(proxyTarget("http://origin.invalid/v1", "http://b:7890"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	canonical, release, _, err := g.acquire(proxyTarget("http://origin.invalid/v1", "HTTP://A:7890/"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	if direct == a || a == b || canonical != a {
		t.Fatal("proxy clients incorrectly shared or canonical URL not reused")
	}
	g.resolve = func(string) ([]byte, error) { return []byte("rotated"), nil }
	rotated, release, _, err := g.acquire(proxyTarget("http://origin.invalid/v1", "http://a:7890"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	if rotated == a {
		t.Fatal("proxy client reused previous credential")
	}
}

func TestProviderProxyHealthIdentity(t *testing.T) {
	g := generator(t).(*bifrostGenerator)
	key := [32]byte{3}
	prepare := g.Preparer(key)
	base := target("http://origin.invalid/v1")
	base.Model.Revision = "r"
	direct, err := prepare(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Prepared.Close()
	want := health.Identity(key, "r", base.Model.ID, base.Provider.ID, "openai", base.Provider.BaseURL, base.Model.UpstreamName, health.Fingerprint(key, []byte("key")))
	if direct.HealthIdentity() != want {
		t.Fatal("direct identity changed")
	}
	ids := map[health.TargetID]bool{want: true}
	var a routing.Target
	for _, proxy := range []string{"http://a:80", "http://b:80", "socks5://a:80"} {
		p := base
		p.Provider.ProxyURL = &proxy
		prepared, err := prepare(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Prepared.Close()
		if ids[prepared.HealthIdentity()] {
			t.Fatal("proxy health identity reused")
		}
		ids[prepared.HealthIdentity()] = true
		if proxy == "http://a:80" {
			a = prepared
		}
	}
	raw := "HTTP://A:80/"
	base.Provider.ProxyURL = &raw
	equivalent, err := prepare(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer equivalent.Prepared.Close()
	if equivalent.HealthIdentity() != a.HealthIdentity() {
		t.Fatal("canonical proxy health differs")
	}
	raw = "http://mutated:80"
	if *equivalent.Provider.ProxyURL != "http://a:80" {
		t.Fatal("prepared snapshot retained mutable proxy pointer")
	}
}

func TestProviderProxyConfig(t *testing.T) {
	if cfg, err := proxyConfig(routing.Provider{}); err != nil || cfg != nil {
		t.Fatal("direct configuration changed", err)
	}
	for _, tc := range []struct {
		url  string
		kind schemas.ProxyType
	}{{"HTTP://MiHoMo:7890/", schemas.HTTPProxy}, {"socks5://proxy:1080", schemas.Socks5Proxy}} {
		cfg, err := proxyConfig(routing.Provider{ProxyURL: &tc.url})
		if err != nil || cfg.Type != tc.kind {
			t.Fatal("wrong SDK proxy configuration", err)
		}
		want, _ := routing.NormalizeProxyURL(tc.url)
		if cfg.URL.GetValue() != want {
			t.Fatal("SDK proxy not canonical")
		}
	}
	g := generator(t).(*bifrostGenerator)
	invalid := proxyTarget("http://origin.invalid/v1", "http://p:70000")
	if _, _, _, err := g.acquire(invalid); err == nil {
		t.Fatal("malformed in-memory proxy fell back to direct")
	}
	if _, err := g.Preparer([32]byte{})(context.Background(), invalid); err == nil {
		t.Fatal("malformed health target accepted")
	}
	if len(g.clients) != 0 {
		t.Fatal("invalid proxy initialized SDK")
	}
}

func TestProviderProxyCachePreservesCredentialBytes(t *testing.T) {
	for _, proxy := range []string{"", "http://proxy.invalid:7890"} {
		t.Run(proxy, func(t *testing.T) {
			g := generator(t).(*bifrostGenerator)
			key := []byte{0xe9}
			g.resolve = func(string) ([]byte, error) { return key, nil }
			target := proxyTarget("http://origin.invalid/v1", proxy)
			first, release, _, err := g.acquire(target)
			if err != nil {
				t.Fatal(err)
			}
			release()
			key = []byte{0xc9}
			second, release, _, err := g.acquire(target)
			if err != nil {
				t.Fatal(err)
			}
			release()
			if first == second {
				t.Fatal("distinct external credential bytes reused the old SDK client")
			}
			key = []byte{0xe9}
			reused, release, _, err := g.acquire(target)
			if err != nil {
				t.Fatal(err)
			}
			release()
			if reused != first {
				t.Fatal("identical credential bytes did not reuse their own client")
			}
		})
	}
}
