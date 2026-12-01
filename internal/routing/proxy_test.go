package routing

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeProxyURL(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"HTTP://MiHoMo:7890/", "http://mihomo:7890"},
		{"SoCkS5://Proxy.Example:00080", "socks5://proxy.example:80"},
		{"http://127.0.0.1:1", "http://127.0.0.1:1"},
		{"socks5://[::1]:65535/", "socks5://[::1]:65535"},
	} {
		got, err := NormalizeProxyURL(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v", tc.input, got, err)
		}
	}
	for _, input := range []string{
		"", "http://p:0", "http://p:65536", "http://p", "http://:80", "http://p:-1", "http://p:+80",
		"https://p:80", "socks5h://p:80", "http://user:password@p:80", "http://p:80?", "http://p:80#",
		"http://p:80/path", "http://p:80/%2f", "http://p:80/%2e", "http://user%40p:80", "http://p:80\\x",
		" http://p:80", "http://p:80\n", "http://p\x00:80", "http://p\u2003:80", "http://${PROXY}:80",
		"http://$PROXY:80", "env:PROXY", "http://::1:80", "http://[not-ip]:80", "http://p:80//",
		"http://" + strings.Repeat("x", 4087) + ":80",
	} {
		_, err := NormalizeProxyURL(input)
		if err == nil {
			t.Errorf("invalid proxy accepted: %q", input)
		}
		if err != nil && strings.Contains(err.Error(), "password") {
			t.Fatal("error exposed URL contents")
		}
	}
}

func TestProxySnapshotValidation(t *testing.T) {
	s := fixture()
	if value, err := s.Providers[0].CanonicalProxyURL(); value != "" || err != nil {
		t.Fatal(value, err)
	}
	b, _ := json.Marshal(s.Providers[0])
	if !strings.Contains(string(b), `"proxy_url":null`) {
		t.Fatal("direct provider must read back null")
	}
	for _, raw := range []string{"http://p:80", "", "http://p:70000", "http://p:80?", "http://u:password@p:80"} {
		s.Providers[0].ProxyURL = &raw
		err := ValidateSnapshot(s)
		if (err == nil) != (raw == "http://p:80") {
			t.Errorf("%q: %v", raw, err)
		}
	}
}
