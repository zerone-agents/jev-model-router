package health

import (
	"context"
	"fmt"
	"testing"
	"time"
)

type heldStore struct {
	memoryStore
	entered chan struct{}
	release chan struct{}
	deleted chan struct{}
}

func (m *heldStore) SaveHealth(ctx context.Context, r Record) error {
	if len(m.records) == 0 {
		close(m.entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.release:
		}
	}
	m.records = append(m.records, r)
	return nil
}

func (m *heldStore) DeleteHealth(ctx context.Context, id TargetID) error {
	close(m.deleted)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.release:
	}
	m.records = nil
	return nil
}

func TestHealthBlockedWriteCoalesces(t *testing.T) {
	m := &heldStore{entered: make(chan struct{}), release: make(chan struct{})}
	s := New(m, DefaultPolicy(), nil)
	s.ObserveAsync("a", s.Begin("a"), Outcome{Success: true})
	<-m.entered
	start := time.Now()
	old := s.Begin("a")
	for range 100 {
		s.ObserveAsync("a", s.Begin("a"), Outcome{Success: true})
	}
	seq := s.Begin("a")
	s.ObserveAsync("a", seq, Outcome{Kind: Permanent})
	s.ObserveAsync("a", old, Outcome{Success: true})
	s.DeferProbe("a", seq)
	s.ObserveAsync("b", s.Begin("b"), Outcome{Success: true})
	a, _ := s.Get("a")
	all, _ := s.Snapshot()
	if time.Since(start) > 500*time.Millisecond || a.State != Isolated || all["b"].State != Healthy || s.Warning() {
		t.Fatal("pending persistence delayed or changed health")
	}
	close(m.release)
	s.Shutdown(context.Background())
	if len(m.records) != 3 || m.records[1].ID != "b" || m.records[2].AppliedSequence != seq || !m.records[2].NextProbe.Equal(*a.NextProbe) {
		t.Fatalf("unexpected writes: %+v", m.records)
	}
}

func TestHealthBoundedQueueAndRetry(t *testing.T) {
	m := &heldStore{entered: make(chan struct{}), release: make(chan struct{})}
	s := New(m, DefaultPolicy(), nil)
	s.ObserveAsync("a", s.Begin("a"), Outcome{Success: true})
	<-m.entered
	for n := 1; n < maxPending; n++ {
		id := TargetID(fmt.Sprint(n))
		s.ObserveAsync(id, s.Begin(id), Outcome{Success: true})
	}
	s.ObserveAsync("overflow", s.Begin("overflow"), Outcome{Kind: Permanent})
	s.ObserveAsync("overflow", s.Begin("overflow"), Outcome{Success: true})
	if !s.Warning() || s.Wait(context.Background(), "overflow") == nil {
		t.Fatal("overflow was acknowledged")
	}
	close(m.release)
	if err := s.Wait(context.Background(), TargetID(fmt.Sprint(maxPending-1))); err != nil {
		t.Fatal(err)
	}
	s.Retry()
	if err := s.Wait(context.Background(), "overflow"); err != nil || s.Warning() || len(m.records) != maxPending+1 || m.records[maxPending].State != Healthy {
		t.Fatal("retry did not persist the latest state")
	}
}

func TestHealthShutdownCancelsBlockedWrite(t *testing.T) {
	m := &heldStore{entered: make(chan struct{})}
	s := New(m, DefaultPolicy(), nil)
	s.ObserveAsync("a", s.Begin("a"), Outcome{Success: true})
	<-m.entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Shutdown(ctx)
	wait, stop := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer stop()
	if err := s.Wait(wait, "a"); err != ErrUnavailable || !s.Warning() {
		t.Fatalf("worker did not stop: %v", err)
	}
}

func TestHealthRetirementSerializesReactivation(t *testing.T) {
	for _, reactivate := range []bool{false, true} {
		m := &heldStore{memoryStore: memoryStore{records: []Record{{ID: "old", AppliedSequence: 2}}}, entered: make(chan struct{}), deleted: make(chan struct{}), release: make(chan struct{})}
		s := New(m, DefaultPolicy(), nil)
		s.Maintain(context.Background(), nil)
		<-m.deleted
		if reactivate {
			s.ObserveAsync("old", s.Begin("old"), Outcome{Kind: Permanent})
		}
		close(m.release)
		s.Shutdown(context.Background())
		r, _ := s.Get("old")
		if reactivate {
			if r.State != Isolated || len(m.records) != 1 || m.records[0].AppliedSequence != 3 {
				t.Fatal("reactivation lost")
			}
		} else if r.State != Unknown || len(m.records) != 0 {
			t.Fatal("retired generation resurrected")
		}
	}
}

func TestAttemptWriteLateRelease(t *testing.T) {
	m := &heldStore{entered: make(chan struct{}), release: make(chan struct{})}
	close(m.release)
	s := New(m, DefaultPolicy(), nil)
	old := &AttemptWrite{}
	s.ObserveAttempt("m", s.Begin("m"), Outcome{Kind: Permanent}, old)
	latest := &AttemptWrite{}
	latest.Release() // A late stream callback can arrive after Finish.
	s.ObserveAttempt("m", s.Begin("m"), Outcome{Success: true}, latest)
	if err := s.Wait(context.Background(), "m"); err != nil {
		t.Fatal(err)
	}
	old.Release()
	s.Shutdown(context.Background())
	if len(m.records) != 1 || m.records[0].State != Healthy {
		t.Fatalf("late release rewrote health: %+v", m.records)
	}
}
