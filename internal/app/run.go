package app

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/zerone-agents/jev-model-router/internal/decision"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/inference"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/playground"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/session"
	"github.com/zerone-agents/jev-model-router/internal/state"
	httptransport "github.com/zerone-agents/jev-model-router/internal/transport/http"
	"github.com/zerone-agents/jev-model-router/web"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Handler wires one instance. The returned close function releases its resources.
func Handler(cfg Config) (http.Handler, func(), error) {
	origin, e := httptransport.NormalizeDashboardOrigin(cfg.DashboardOrigin)
	if e != nil {
		return nil, nil, e
	}
	creds, e := LoadCredentials(cfg, os.LookupEnv, os.ReadFile)
	if e != nil {
		return nil, nil, e
	}
	cipher, e := loadEncryptionCipher(cfg.EncryptionKeyRef)
	if e != nil {
		return nil, nil, e
	}
	store, e := state.OpenWithCipher(cfg.Database, time.Now, cipher)
	if e != nil {
		return nil, nil, e
	}
	if e = store.ConfigureRecordLimit(context.Background(), cfg.RecordMaxCount); e != nil {
		store.Close()
		return nil, nil, e
	}
	sessions, e := session.New(context.Background(), store, creds.settings, origin, time.Now)
	if e != nil {
		store.Close()
		return nil, nil, e
	}
	externalResolve := func(ref string) ([]byte, error) { return ResolveSecret(ref, os.LookupEnv, os.ReadFile) }
	resolve := func(ref string) ([]byte, error) {
		if strings.HasPrefix(ref, "managed:") {
			return store.ResolveManaged(ref)
		}
		return externalResolve(ref)
	}
	gen, e := provider.New(resolve)
	if e != nil {
		store.Close()
		return nil, nil, e
	}
	if cfg.Health.Concurrency == 0 {
		cfg.Health = health.DefaultConfig()
	}
	healthService := health.New(store, cfg.Health.Policy, time.Now)
	healthKey, keyErr := healthService.Key()
	preparer := gen.(interface {
		Preparer([32]byte) func(context.Context, routing.Target) (routing.Target, error)
	})
	prepare := preparer.Preparer(healthKey)
	if keyErr != nil {
		prepare = func(ctx context.Context, t routing.Target) (routing.Target, error) { return t, nil }
	}
	gen.(interface{ SetHealth(*health.Service) }).SetHealth(healthService)
	gate := &routing.HealthGate{Service: healthService, Prepare: prepare}
	runtime := &healthRuntime{store: store, gate: gate, generator: gen, limits: cfg.Health, probes: health.NewProbeLimiter(cfg.Health.Concurrency)}
	healthCtx, healthCancel := context.WithCancel(context.Background())
	healthDone := make(chan struct{})
	go func() { defer close(healthDone); health.RunScheduler(healthCtx, cfg.Health.Interval, runtime.tick) }()
	recordCtx, recordCancel := context.WithCancel(context.Background())
	recordDone := make(chan struct{})
	recorder := &routing.Recorder{Sink: store, Timeout: cfg.RecordTimeout}
	prune := func() {
		maintainRecords(recordCtx, recorder, cfg.RecordMaintenanceTimeout, func(ctx context.Context) error {
			return store.Prune(ctx, time.Now(), cfg.RetentionDays)
		})
	}
	prune()
	go func() {
		defer close(recordDone)
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			select {
			case <-recordCtx.Done():
				return
			case <-tick.C:
				prune()
			}
		}
	}()
	close := func() {
		healthCancel()
		<-healthDone
		runtime.wg.Wait()
		recordCancel()
		<-recordDone
		if c, ok := gen.(io.Closer); ok {
			c.Close()
		}
		drain, stop := context.WithTimeout(context.Background(), 2*time.Second)
		healthService.Shutdown(drain)
		stop()
		store.Close()
	}
	service := management.New(store, func(s routing.Snapshot) error {
		for _, p := range s.Providers {
			// State validates managed revisions using its active transaction.
			if strings.HasPrefix(p.SecretRef, "managed:") {
				continue
			}
			if _, e := externalResolve(p.SecretRef); e != nil {
				return routing.Fail("config_missing", "provider credential unavailable")
			}
		}
		if s.Decision.Model != "" && !strings.HasPrefix(s.Decision.SecretRef, "managed:") {
			if _, e := externalResolve(s.Decision.SecretRef); e != nil {
				return routing.Fail("config_missing", "decision credential unavailable")
			}
		}
		return nil
	})
	service.ResolveSecret = resolve
	service.Fallback = cfg.Fallback.Status()
	service.Health = gate
	budget := decision.DefaultBudget()
	budget.MaxBytes = cfg.DecisionMaxBytes
	dynamic := store.StartCalibration(cfg.DynamicCalibration)
	service.RegisterCalibration(dynamic)
	planner := &routing.Planner{Calibration: dynamic, Reuse: reuse.New(cfg.Reuse).Scope(creds.inference, cfg.MaxBodyBytes), Health: gate, Decider: decision.New(nil, resolve, budget), PrivacyClassifier: decision.NewPrivacyClassifier(nil, resolve, budget), PrepareCheck: provider.PrepareCheck}
	checks := management.Checks{Test: func(ctx context.Context, id string) (management.TestResult, error) {
		return runtime.test(ctx, id, false)
	}, Store: store, Planner: planner, Generator: gen, DecisionTimeout: cfg.DecisionTimeout, FirstEventTimeout: cfg.FirstEventTimeout}
	checks.Register(service)
	service.Reuse = planner.Reuse.Cache
	service.Register("reuse.clear", func(_ context.Context, _ string, _ management.Call) (management.Result, error) {
		return management.Success(service.Reuse.Clear(), time.Now()), nil
	})
	service.RecordsDegraded = recorder.Degraded
	service.RecordStorageStatus = recorder.StorageStatus
	service.FailureCaptureDegraded = store.FailureCaptureDegraded
	registerFailureCaptures(service, store)
	service.Register("records.list", func(ctx context.Context, _ string, call management.Call) (management.Result, error) {
		var in struct {
			Cursor string
			Limit  int
			Offset int
			state.RecordFilter
		}
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return management.Result{}, routing.Fail("invalid_request", "invalid record pagination")
		}
		page, e := store.FilterRecords(ctx, in.Cursor, in.Limit, in.Offset, in.RecordFilter)
		if e != nil {
			return management.Result{}, e
		}
		return management.Success(page, time.Now()), nil
	})
	auth := func(h string) (management.Principal, error) { return Authenticate(h, creds) }
	api := httptransport.NewHandler(service, store, planner, &routing.Executor{Generator: gen}, auth, httptransport.Limits{Fallback: cfg.Fallback, Recorder: recorder, DecisionTimeout: cfg.DecisionTimeout, FirstEventTimeout: cfg.FirstEventTimeout, IdleTimeout: cfg.IdleTimeout, MaxBodyBytes: cfg.MaxBodyBytes, StreamBuffer: cfg.StreamBuffer})
	sessionHTTP, e := httptransport.NewSessionHTTP(sessions, origin, auth)
	if e != nil {
		close()
		return nil, nil, e
	}
	admin := httptransport.NewSessionManagementHandler(service, sessionHTTP)
	pg := httptransport.NewPlaygroundHandler(sessionHTTP, playground.NewService(store, cfg.Playground, time.Now), &inference.Service{Store: store, Planner: planner, Recorder: recorder, DecisionTimeout: cfg.DecisionTimeout, Fallback: cfg.Fallback}, &routing.Executor{Generator: gen}, cfg.Playground)
	dashboard := web.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/dashboard" || strings.HasPrefix(r.URL.Path, "/dashboard/") {
			dashboard.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/admin/v1/playground" || strings.HasPrefix(r.URL.Path, "/admin/v1/playground/") {
			pg.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/admin/") {
			admin.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	}), close, nil
}
func Run(ctx context.Context, cfg Config) error {
	h, close, e := Handler(cfg)
	if e != nil {
		return e
	}
	defer close()
	s := &http.Server{Addr: cfg.Listen, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer closeChan(stopped)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if s.Shutdown(shutdown) != nil {
				s.Close()
			}
		case <-done:
		}
	}()
	e = s.ListenAndServe()
	closeChan(done)
	<-stopped
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return errors.New("server stopped unexpectedly")
}
func closeChan(ch chan struct{}) { close(ch) }
