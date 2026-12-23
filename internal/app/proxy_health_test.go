package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/state"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

const proxyHealthSuccess = `{"id":"health","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`

func TestProviderProxyHealthRecovery(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol+"/recovery_and_deadlines", func(t *testing.T) { testProxyHealthRecovery(t, protocol) })
		t.Run(protocol+"/rotation", func(t *testing.T) { testProxyHealthRotation(t, protocol) })
	}
}

func testProxyHealthRecovery(t *testing.T, protocol string) {
	var proxiedCalls, directCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		io.Copy(io.Discard, r.Body)
		if r.Host == "origin.invalid" {
			proxiedCalls.Add(1)
		} else {
			directCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, proxyHealthSuccess)
	}))
	defer origin.Close()
	p := newHealthProxy(t, protocol, origin)
	defer p.Close()
	p.SetMode(proxytest.Silent)
	f := newProxyHealthHarness(t, p.URL(), origin.URL+"/v1")
	f.h.probes = health.NewProbeLimiter(1)
	before := f.snapshot(t)
	id := f.identity(t, "proxied")

	// Hold a probe after its CONNECT request, then exercise an unrelated direct
	// provider while the probe owns the sole health-probe slot.
	probeCtx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	canceled := startProxyHealthProbe(f.h, probeCtx, "proxied")
	waitHealthProxy(t, p, 1, false)
	if !f.h.probes.Active(id) {
		t.Fatal("in-flight probe did not reserve its health slot")
	}
	if _, err := f.h.test(f.ctx, "proxied", false); err == nil {
		t.Fatal("overlapping manual probe was accepted")
	} else {
		var failure *routing.Error
		if !errors.As(err, &failure) || failure.Code != "health_probe_in_progress" {
			t.Fatalf("overlapping probe error: %v", err)
		}
	}
	direct, _, err := f.h.target(f.ctx, "direct")
	if err != nil {
		t.Fatal(err)
	}
	direct, err = f.h.gate.PrepareTarget(f.ctx, direct)
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.h.generator.Complete(f.ctx, direct, provider.TestRequest())
	direct.Prepared.Close()
	if err != nil || len(out.Choices) != 1 || out.Choices[0].Message == nil || string(out.Choices[0].Message.Content) != `"ok"` {
		t.Fatalf("direct generation blocked by unavailable proxy: %v, %+v", err, out)
	}
	if directCalls.Load() != 1 || proxiedCalls.Load() != 0 || p.ActiveConnections() != 1 {
		t.Fatal("direct request bypass or silent proxy lifecycle mismatch")
	}
	cancel()
	result := awaitProxyHealthProbe(t, canceled)
	if result.OK || result.Error == nil || result.Health == nil || result.Health.State != health.Unknown {
		t.Fatalf("caller cancellation manufactured a health failure: %+v", result)
	}
	waitHealthProxy(t, p, 1, true)
	assertHealthProbeReleased(t, f.h, id)

	// A genuine probe deadline isolates the proxy target, but leaves configuration
	// untouched. The fake service clock makes normal backoff immediately due.
	timedOut := startProxyHealthProbe(f.h, f.ctx, "proxied")
	waitHealthProxy(t, p, 2, false)
	result = awaitProxyHealthProbe(t, timedOut)
	if result.OK || result.Error == nil || result.Health == nil || result.Health.State != health.Isolated || result.Health.Reason != string(health.Transient) {
		t.Fatalf("probe timeout did not isolate transport failure: %+v", result)
	}
	waitHealthProxy(t, p, 2, true)
	assertHealthProbeReleased(t, f.h, id)
	f.requireState(t, id, health.Isolated)
	if proxiedCalls.Load() != 0 {
		t.Fatal("silent proxy failure fell back to direct")
	}

	p.SetMode(proxytest.Tunnel)
	result, err = f.h.test(f.ctx, "proxied", false)
	assertProxyHealthResult(t, result, err, true, before.Version)
	waitHealthProxy(t, p, 3, true)
	f.requireState(t, id, health.Healthy)
	assertHealthProbeReleased(t, f.h, id)

	// Fail a real manual check again, then let the actual background tick recover
	// it. A disabled, due model must remain excluded from background work.
	p.SetMode(proxytest.Reject)
	result, err = f.h.test(f.ctx, "proxied", false)
	assertProxyHealthResult(t, result, err, false, before.Version)
	waitHealthProxy(t, p, 4, true)
	f.requireState(t, id, health.Isolated)
	disabledID := f.identity(t, "disabled")
	if err := f.h.gate.Service.Observe(f.ctx, disabledID, f.h.gate.Service.Begin(disabledID), health.Outcome{Kind: health.Permanent}); err != nil {
		t.Fatal(err)
	}
	p.SetMode(proxytest.Tunnel)
	f.h.tick(f.ctx)
	waitProxyHealthWorkers(t, f.h)
	waitHealthProxy(t, p, 5, true)
	f.requireState(t, id, health.Healthy)
	f.requireState(t, disabledID, health.Isolated)
	assertHealthProbeReleased(t, f.h, id)
	f.h.tick(f.ctx)
	waitProxyHealthWorkers(t, f.h)
	if len(p.Requests()) != 5 || proxiedCalls.Load() != 2 || directCalls.Load() != 1 {
		t.Fatalf("manual/background proxy calls=%d origin=%d direct=%d", len(p.Requests()), proxiedCalls.Load(), directCalls.Load())
	}
	if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Fatal("health checks changed model enablement or configuration")
	}
}

func testProxyHealthRotation(t *testing.T, protocol string) {
	entered, releaseOld := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOld) }) }
	oldOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		io.Copy(io.Discard, r.Body)
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-releaseOld:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"message":"fixture unavailable"}}`)
		case <-r.Context().Done():
		}
	}))
	defer oldOrigin.Close()
	defer release()
	newOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, proxyHealthSuccess)
	}))
	defer newOrigin.Close()
	oldProxy := newHealthProxy(t, protocol, oldOrigin)
	defer oldProxy.Close()
	newProxy := newHealthProxy(t, protocol, newOrigin)
	defer newProxy.Close()
	f := newProxyHealthHarness(t, oldProxy.URL(), newOrigin.URL+"/v1")
	f.h.limits.Timeout = 4 * time.Second
	before := f.snapshot(t)
	oldID := f.identity(t, "proxied")
	oldProbe := startProxyHealthProbe(f.h, f.ctx, "proxied")
	waitHealthProxy(t, oldProxy, 1, false)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("old probe did not reach origin")
	}
	f.put(t, "providers.put", map[string]any{"id": "proxied-provider", "base_url": "http://origin.invalid/v1", "secret_ref": "env:HEALTH_PROXY_FIXTURE", "proxy_url": newProxy.URL()})
	newID := f.identity(t, "proxied")
	if newID == oldID {
		t.Fatal("proxy rotation reused old health identity")
	}
	result, err := f.h.test(f.ctx, "proxied", false)
	assertProxyHealthResult(t, result, err, true, before.Version+1)
	newHealthy := f.requireState(t, newID, health.Healthy)
	waitHealthProxy(t, newProxy, 1, true)
	if !f.h.probes.Active(oldID) {
		t.Fatal("new check released the old probe's slot")
	}
	select {
	case <-oldProbe:
		t.Fatal("old probe completed before its held response was released")
	default:
	}
	release()
	oldResult := awaitProxyHealthProbe(t, oldProbe)
	assertProxyHealthResult(t, oldResult, nil, false, before.Version)
	if oldResult.Health.State != health.Isolated {
		t.Fatalf("old probe reported wrong health generation: %+v", oldResult)
	}
	waitHealthProxy(t, oldProxy, 1, true)
	oldFailed := f.requireState(t, oldID, health.Isolated)
	if got := f.requireState(t, newID, health.Healthy); !reflect.DeepEqual(got, newHealthy) || oldFailed.AppliedSequence >= got.AppliedSequence {
		t.Fatal("late old failure overwrote the new healthy observation")
	}
	assertHealthProbeReleased(t, f.h, oldID)
	assertHealthProbeReleased(t, f.h, newID)
	if len(oldProxy.Requests()) != 1 || len(newProxy.Requests()) != 1 {
		t.Fatal("rotation rerouted or duplicated an in-flight probe")
	}
	if after := f.snapshot(t); after.Version != before.Version+1 || !reflect.DeepEqual(before.Models, after.Models) {
		t.Fatal("probe completion changed model enablement or configuration version")
	}
}

type proxyHealthHarness struct {
	ctx   context.Context
	store *state.Store
	h     *healthRuntime
}

func newProxyHealthHarness(t *testing.T, proxyURL, directURL string) *proxyHealthHarness {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "health.db"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	t.Cleanup(cancel)
	f := &proxyHealthHarness{ctx: ctx, store: store}
	for id, endpoint := range map[string]string{"proxied-provider": "http://origin.invalid/v1", "direct-provider": directURL} {
		input := map[string]any{"id": id, "base_url": endpoint, "secret_ref": "env:HEALTH_PROXY_FIXTURE"}
		if id == "proxied-provider" {
			input["proxy_url"] = proxyURL
		}
		f.put(t, "providers.put", input)
	}
	for _, id := range []string{"proxied", "direct", "disabled"} {
		providerID := "proxied-provider"
		if id == "direct" {
			providerID = "direct-provider"
		}
		f.put(t, "models.put", routing.Model{ID: id, ProviderID: providerID, UpstreamName: "fixture", Description: "health proxy fixture", Enabled: id != "disabled", Location: "cloud", Capabilities: routing.Capabilities{ContextLimit: 8192}})
	}
	g, err := provider.New(func(ref string) ([]byte, error) {
		if ref != "env:HEALTH_PROXY_FIXTURE" {
			return nil, fmt.Errorf("unexpected fixture credential reference")
		}
		return []byte("fixture-key"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		done := make(chan error, 1)
		go func() { done <- g.(io.Closer).Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("health provider shutdown did not finish")
		}
	})
	limits := health.DefaultConfig()
	limits.Policy.Threshold = 1
	limits.Timeout = time.Second
	past := time.Now().Add(-time.Hour)
	service := health.New(store, limits.Policy, func() time.Time { return past })
	key, err := service.Key()
	if err != nil {
		t.Fatal(err)
	}
	prepared := g.(interface {
		SetHealth(*health.Service)
		Preparer([32]byte) func(context.Context, routing.Target) (routing.Target, error)
	})
	prepared.SetHealth(service)
	f.h = &healthRuntime{store: store, generator: g, gate: &routing.HealthGate{Service: service, Prepare: prepared.Preparer(key)}, limits: limits, probes: health.NewProbeLimiter(limits.Concurrency)}
	t.Cleanup(func() { cancel(); waitProxyHealthWorkers(t, f.h) })
	return f
}

func (f *proxyHealthHarness) snapshot(t *testing.T) routing.Snapshot {
	t.Helper()
	snapshot, err := f.store.Snapshot(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f *proxyHealthHarness) put(t *testing.T, capability string, input any) {
	t.Helper()
	snapshot := f.snapshot(t)
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.store.Apply(f.ctx, "fixture", management.Call{CapabilityID: capability, Input: body, ExpectedVersion: &snapshot.Version, IdempotencyKey: fmt.Sprintf("health-fixture-%d", snapshot.Version)}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func (f *proxyHealthHarness) identity(t *testing.T, model string) health.TargetID {
	t.Helper()
	target, _, err := f.h.target(f.ctx, model)
	if err != nil {
		t.Fatal(err)
	}
	target, err = f.h.gate.PrepareTarget(f.ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Prepared.Close()
	return target.HealthIdentity()
}

func (f *proxyHealthHarness) requireState(t *testing.T, id health.TargetID, want health.State) health.Record {
	t.Helper()
	record, err := f.h.gate.Service.Get(id)
	if err != nil || record.State != want {
		t.Fatalf("health state=%s want=%s error=%v", record.State, want, err)
	}
	if want == health.Isolated && (record.NextProbe == nil || record.NextProbe.After(time.Now())) {
		t.Fatal("test clock did not make isolated probe due")
	}
	if err := f.h.gate.Service.Wait(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.LoadHealth(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == id {
			if row.State != want || row.AppliedSequence != record.AppliedSequence {
				t.Fatal("persisted health differs from observed health")
			}
			return record
		}
	}
	t.Fatal("health state was not persisted")
	return record
}

func newHealthProxy(t *testing.T, protocol string, origin *httptest.Server) *proxytest.Proxy {
	t.Helper()
	return proxytest.Start(t, proxytest.Options{Protocol: protocol, HTTPResponsePrefix: "HTTP/1.1 103 Early Hints\r\n\r\n", Dial: func(ctx context.Context, network, authority string) (net.Conn, error) {
		if authority != "origin.invalid:80" {
			return nil, fmt.Errorf("unexpected fixture target %q", authority)
		}
		return (&net.Dialer{}).DialContext(ctx, network, origin.Listener.Addr().String())
	}})
}

type proxyHealthProbe struct {
	result management.TestResult
	err    error
}

func startProxyHealthProbe(h *healthRuntime, ctx context.Context, model string) <-chan proxyHealthProbe {
	done := make(chan proxyHealthProbe, 1)
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		result, err := h.test(ctx, model, false)
		done <- proxyHealthProbe{result, err}
	}()
	return done
}

func awaitProxyHealthProbe(t *testing.T, done <-chan proxyHealthProbe) management.TestResult {
	t.Helper()
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatal(out.err)
		}
		return out.result
	case <-time.After(2 * time.Second):
		t.Fatal("health probe did not return within its bound")
		return management.TestResult{}
	}
}

func assertProxyHealthResult(t *testing.T, result management.TestResult, err error, success bool, version int64) {
	t.Helper()
	if err != nil || result.OK != success || (result.Error == nil) != success || result.Health == nil || result.Persisted == nil || !*result.Persisted || result.ConfigVersion != version {
		t.Fatalf("probe result=%+v error=%v want success=%v version=%d", result, err, success, version)
	}
}

func assertHealthProbeReleased(t *testing.T, h *healthRuntime, id health.TargetID) {
	t.Helper()
	release, err := h.probes.Acquire(id)
	if err != nil {
		t.Fatalf("completed probe retained limiter slot: %v", err)
	}
	release()
}

func waitHealthProxy(t *testing.T, p *proxytest.Proxy, count int, closed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.WaitForHandshakes(ctx, count); err != nil {
		t.Fatal(err)
	}
	if closed {
		if err := p.WaitForClosedConnections(ctx, count); err != nil || p.ActiveConnections() != 0 {
			t.Fatalf("probe retained proxy sockets: %v active=%d", err, p.ActiveConnections())
		}
	}
}

func waitProxyHealthWorkers(t *testing.T, h *healthRuntime) {
	t.Helper()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("background health work did not finish")
	}
}
