package provider_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/credential"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/state"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

func TestProviderProxySnapshotRotation(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprint("remove=", remove), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			releaseOld := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(releaseOld) }) }
			defer release()
			auth := make(chan string, 4)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				r.Body.Close()
				auth <- r.Header.Get("Authorization")
				if r.Header.Get("Authorization") == "Bearer old-key" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-releaseOld:
						fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					case <-r.Context().Done():
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(403)
				fmt.Fprint(w, `{"error":{"code":"insufficient_quota","message":"fixture quota"}}`)
			}))
			defer up.Close()
			a := proxytest.Start(t, proxytest.Options{Protocol: "http"})
			defer a.Close()
			b := proxytest.Start(t, proxytest.Options{Protocol: "socks5"})
			defer b.Close()
			cipher, err := credential.New(strings.Repeat("ab", 32))
			if err != nil {
				t.Fatal(err)
			}
			store, err := state.OpenWithCipher(filepath.Join(t.TempDir(), "db"), time.Now, cipher)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			// Drain observations after the provider closes and before SQLite teardown.
			healthService := health.New(store, health.DefaultPolicy(), nil)
			defer healthService.Shutdown(context.Background())
			put := func(version int64, proxy any, key string) {
				t.Helper()
				body, _ := json.Marshal(map[string]any{"id": "p", "base_url": up.URL + "/v1", "api_key": key, "proxy_url": proxy})
				_, e := store.Apply(ctx, "settings", management.Call{CapabilityID: "providers.put", Input: body, ExpectedVersion: &version, IdempotencyKey: fmt.Sprint(version)}, nil)
				if e != nil {
					t.Fatal(e)
				}
			}
			put(1, a.URL(), "old-key")
			raw, err := provider.New(store.ResolveManaged)
			if err != nil {
				t.Fatal(err)
			}
			g := raw
			defer raw.(io.Closer).Close()
			preparedGenerator := raw.(interface {
				SetHealth(*health.Service)
				Preparer([32]byte) func(context.Context, routing.Target) (routing.Target, error)
			})
			preparedGenerator.SetHealth(healthService)
			healthKey, err := healthService.Key()
			if err != nil {
				t.Fatal(err)
			}
			prepare := func() routing.Target {
				t.Helper()
				snapshot, e := store.Snapshot(ctx)
				if e != nil {
					t.Fatal(e)
				}
				target := routing.Target{Provider: snapshot.Providers[0], Model: routing.Model{ID: "m", Revision: "r", UpstreamName: "fixture", Capabilities: routing.Capabilities{ContextLimit: 8192}}}
				prepared, e := preparedGenerator.Preparer(healthKey)(ctx, target)
				if e != nil {
					t.Fatal(e)
				}
				return prepared
			}
			old := prepare()
			defer old.Prepared.Close()
			request := provider.TestRequest()
			request.Stream = true
			stream, err := g.Stream(ctx, old, request)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if _, err = stream.Next(ctx); err != nil {
				t.Fatal(err)
			}
			var nextProxy any = b.URL()
			if remove {
				nextProxy = nil
			}
			put(2, nextProxy, "new-key")
			current := prepare()
			defer current.Prepared.Close()
			if old.HealthIdentity() == current.HealthIdentity() {
				t.Fatal("rotated target shares old health identity")
			}
			if _, err = g.Complete(ctx, current, provider.TestRequest()); err == nil {
				t.Fatal("expected fixture quota response")
			}
			if len(a.Requests()) != 1 || (!remove && len(b.Requests()) != 1) || (remove && len(b.Requests()) != 0) {
				t.Fatal("new call used incorrect transport")
			}
			release()
			terminal := false
			for {
				event, e := stream.Next(ctx)
				if e == io.EOF {
					break
				}
				if e != nil {
					t.Fatal(e)
				}
				for _, c := range event.Choices {
					terminal = terminal || c.FinishReason != nil
				}
			}
			if !terminal {
				t.Fatal("old stream did not finish normally")
			}
			oldHealth, e := healthService.Get(old.HealthIdentity())
			if e != nil || oldHealth.State != health.Healthy {
				t.Fatal("old stream observation lost", e)
			}
			newHealth, e := healthService.Get(current.HealthIdentity())
			if e != nil || newHealth.State != health.Isolated {
				t.Fatal("old completion contaminated new health", e)
			}
			for _, want := range []string{"Bearer old-key", "Bearer new-key"} {
				select {
				case got := <-auth:
					if got != want {
						t.Fatalf("credential %q want %q", got, want)
					}
				case <-ctx.Done():
					t.Fatal("missing upstream request")
				}
			}
			if err = a.WaitForClosedConnections(ctx, 1); err != nil {
				t.Fatal(err)
			}
		})
	}
}
