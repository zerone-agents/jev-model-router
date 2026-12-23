package inference

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type orderedStore struct {
	writes  chan health.TargetID
	service *health.Service
}

func (*orderedStore) LoadHealthKey(context.Context) ([32]byte, error)     { return [32]byte{}, nil }
func (*orderedStore) LoadHealth(context.Context) ([]health.Record, error) { return nil, nil }
func (m *orderedStore) SaveHealth(_ context.Context, r health.Record) error {
	m.writes <- r.ID
	return nil
}
func (m *orderedStore) Append(ctx context.Context, _ routing.Record) error {
	// Drain anything already enqueued so a premature write cannot pass by chance.
	if err := m.service.Wait(ctx, "b"); err != nil {
		return err
	}
	m.writes <- "record"
	return nil
}

func TestRecordPrecedesFinalHealthWrite(t *testing.T) {
	ctx := context.Background()
	store := &orderedStore{writes: make(chan health.TargetID, 5)}
	h := health.New(store, health.DefaultPolicy(), nil)
	store.service = h
	svc := Service{Store: &snapshotCounter{}, Planner: &routing.Planner{Decider: firstDecider{}}, DecisionTimeout: time.Second, Fallback: DefaultFallbackConfig(), Recorder: &routing.Recorder{Sink: store}}
	r := svc.Begin(ctx, "r")
	req := routing.Request{Model: "auto", Messages: []routing.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}}
	err := r.Execute(req, nil, nil, "hi", func(_ context.Context, p routing.Plan, n int) AttemptResult {
		id := health.TargetID(p.ModelID)
		if n == 1 {
			h.ObserveAttempt(id, h.Begin(id), health.Outcome{Kind: health.Permanent}, p.Target.HealthWrite)
			return AttemptResult{Err: routing.Fail("upstream_error", "unavailable"), RetryableGenerationFailure: true}
		}
		if err := h.Wait(ctx, "a"); err != nil || len(store.writes) != 1 {
			t.Fatal("fallback deferred the failed target until request completion")
		}
		h.ObserveAttempt(id, h.Begin(id), health.Outcome{Success: true}, p.Target.HealthWrite)
		if got, _ := h.Get(id); got.State != health.Healthy {
			t.Fatal("in-memory health not applied immediately")
		}
		return AttemptResult{}
	})
	r.Finish(err)
	h.Shutdown(ctx)
	close(store.writes)
	if err != nil || len(store.writes) != 3 || <-store.writes != "a" || <-store.writes != "record" || <-store.writes != "b" {
		t.Fatalf("expected failed target, record, successful target in that order: %v", err)
	}
}
