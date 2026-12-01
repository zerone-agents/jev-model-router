package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func proxyCall(version int64, key string, fields map[string]any) management.Call {
	input := map[string]any{"id": "p", "base_url": "https://example.com/v1", "secret_ref": "env:KEY"}
	for k, v := range fields {
		input[k] = v
	}
	if _, ok := fields["api_key"]; ok {
		delete(input, "secret_ref")
	}
	b, _ := json.Marshal(input)
	return management.Call{CapabilityID: "providers.put", Input: b, ExpectedVersion: &version, IdempotencyKey: key}
}
func proxySnapshot(t *testing.T, s *Store) routing.Snapshot {
	t.Helper()
	out, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func proxyApply(t *testing.T, s *Store, c management.Call) routing.Provider {
	t.Helper()
	r, err := s.Apply(context.Background(), "settings", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Resource routing.Provider }
	if err = json.Unmarshal(r.Data, &out); err != nil {
		t.Fatal(err)
	}
	return out.Resource
}
func assertProxy(t *testing.T, p routing.Provider, want string) {
	t.Helper()
	if want == "" {
		if p.ProxyURL != nil {
			t.Fatalf("expected direct, got %v", *p.ProxyURL)
		}
		return
	}
	if p.ProxyURL == nil || *p.ProxyURL != want {
		t.Fatalf("proxy=%v, want %q", p.ProxyURL, want)
	}
}

func TestProviderProxyReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	assertProxy(t, proxyApply(t, s, proxyCall(1, "create", nil)), "")
	set := proxyCall(2, "set", map[string]any{"proxy_url": "HTTP://MiHoMo:7890/"})
	assertProxy(t, proxyApply(t, s, set), "http://mihomo:7890")
	assertProxy(t, proxyApply(t, s, set), "http://mihomo:7890")
	changed := proxyCall(2, "set", map[string]any{"proxy_url": "http://mihomo:7890"})
	if _, err = s.Apply(context.Background(), "settings", changed, nil); err == nil {
		t.Fatal("canonical equivalent input reused original receipt")
	}
	assertProxy(t, proxyApply(t, s, proxyCall(3, "omit", nil)), "http://mihomo:7890")
	if _, err = s.Apply(context.Background(), "settings", proxyCall(3, "omit", map[string]any{"proxy_url": nil}), nil); err == nil {
		t.Fatal("null and omission share idempotency identity")
	}
	assertProxy(t, proxyApply(t, s, proxyCall(4, "clear", map[string]any{"proxy_url": nil})), "")
	// Rows written before this field existed remain direct after restart.
	_, err = s.db.Exec(`UPDATE providers SET body=? WHERE id='p'`, `{"id":"p","base_url":"https://example.com/v1","secret_ref":"env:KEY"}`)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	assertProxy(t, proxySnapshot(t, s).Providers[0], "")
	proxyApply(t, s, proxyCall(5, "restart-proxy", map[string]any{"proxy_url": "socks5://proxy:1080"}))
	s.Close()
	s, err = Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	assertProxy(t, proxySnapshot(t, s).Providers[0], "socks5://proxy:1080")
}

func TestProviderProxyManagedRotation(t *testing.T) {
	for _, mode := range []string{"omit", "null", "replace"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			cipher := cipherForTest(t)
			s, err := OpenWithCipher(path, time.Now, cipher)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			old := proxyApply(t, s, proxyCall(1, "create", map[string]any{"api_key": "proxy-old-sentinel", "proxy_url": "http://a:80"}))
			fields := map[string]any{"api_key": "proxy-new-sentinel", "thinking_format": "top_level", "chat_unsigned_thinking": true}
			want := "http://a:80"
			if mode == "null" {
				fields["proxy_url"] = nil
				want = ""
			}
			if mode == "replace" {
				fields["proxy_url"] = "SOCKS5://B:1080/"
				want = "socks5://b:1080"
			}
			p := proxyApply(t, s, proxyCall(2, "rotate", fields))
			assertProxy(t, p, want)
			if p.ThinkingFormat != "top_level" || p.ChatUnsignedThinking == nil || !*p.ChatUnsignedThinking || p.SecretRef == old.SecretRef {
				t.Fatal("rotation lost compatibility or immutable revision")
			}
			for ref, key := range map[string]string{old.SecretRef: "proxy-old-sentinel", p.SecretRef: "proxy-new-sentinel"} {
				got, e := s.ResolveManaged(ref)
				if e != nil || string(got) != key {
					t.Fatal("wrong credential revision", e)
				}
			}
			for table, column := range map[string]string{"providers": "body", "managed_credentials": "envelope", "idempotency": "result"} {
				var n int
				if err = s.db.QueryRow("SELECT count(*) FROM " + table + " WHERE " + column + " LIKE '%sentinel%'").Scan(&n); err != nil || n != 0 {
					t.Fatal("plaintext retained", table, err)
				}
			}
			s.Close()
			s, err = OpenWithCipher(path, time.Now, cipher)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p, proxySnapshot(t, s).Providers[0]) {
				t.Fatal("restart changed resource")
			}
		})
	}
}

func TestProviderProxyAtomicRollback(t *testing.T) {
	s, err := OpenWithCipher(filepath.Join(t.TempDir(), "db"), time.Now, cipherForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	proxyApply(t, s, proxyCall(1, "create", map[string]any{"api_key": "initial", "proxy_url": "http://a:80"}))
	before := proxySnapshot(t, s)
	for i, raw := range []string{"http://p:70000", "http://new:80"} {
		call := proxyCall(2, fmt.Sprint("failed-", i), map[string]any{"api_key": "rejected-sentinel", "proxy_url": raw})
		_, err = s.Apply(context.Background(), "settings", call, func(routing.Snapshot) error { return errors.New("abort after preparing credential") })
		if err == nil || !reflect.DeepEqual(before, proxySnapshot(t, s)) {
			t.Fatal("failed write changed configuration")
		}
		for _, table := range []string{"managed_credentials", "idempotency"} {
			var n int
			if e := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); e != nil || n != 1 {
				t.Fatal("rollback retained revision/receipt", table, n, e)
			}
		}
	}
	corrected := proxyCall(2, "failed-0", map[string]any{"api_key": "accepted", "proxy_url": nil})
	p := proxyApply(t, s, corrected)
	assertProxy(t, p, "")
	if !strings.HasPrefix(p.SecretRef, "managed:") {
		t.Fatal("missing managed credential")
	}
}
