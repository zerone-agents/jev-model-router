package health

import (
	"context"
	"sync"
	"time"
)

const maxPending = 256

// AttemptWrite orders one generation's health write after its routing record
// without tying up the worker or holding a copy of the health record.
type AttemptWrite struct {
	mu       sync.Mutex
	released bool
	service  *Service
	id       TargetID
	seq      uint64
}

func (w *AttemptWrite) hold(s *Service, id TargetID, seq uint64) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released || w.service != nil {
		return false
	}
	w.service, w.id, w.seq = s, id, seq
	return true
}

func (w *AttemptWrite) Release() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.released = true
	s, id, seq := w.service, w.id, w.seq
	w.service = nil
	w.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A later observation may already have persisted or retired this target.
	if s.records[id].AppliedSequence == seq {
		s.enqueueLocked(id, false)
	}
}

type pendingWrite struct {
	done   chan struct{}
	remove bool
	again  bool
}

// All fields are guarded by Service.mu. One worker serializes saves and
// retirement. Only the in-flight operation holds a snapshot of a record.
type persistence struct {
	pending map[TargetID]*pendingWrite
	queue   []TargetID
	idle    chan struct{}
	cancel  context.CancelFunc
	stopped bool
}

func (s *Service) enqueueLocked(id TargetID, remove bool) {
	if s.stopped {
		s.dirty[id] = true
		return
	}
	if p := s.pending[id]; p != nil {
		if !remove {
			p.remove = false
			p.again = true
		}
		return
	}
	if len(s.pending) >= maxPending {
		if !remove {
			s.dirty[id] = true
		}
		return
	}
	s.pending[id] = &pendingWrite{done: make(chan struct{}), remove: remove}
	s.queue = append(s.queue, id)
	if s.idle == nil {
		s.idle = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		go s.drain(ctx)
	}
}

type remover interface {
	DeleteHealth(context.Context, TargetID) error
}

func (s *Service) drain(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.cancel(); close(s.idle); s.idle = nil }()
	for len(s.queue) > 0 && ctx.Err() == nil {
		id := s.queue[0]
		s.queue = s.queue[1:]
		p := s.pending[id]
		p.again = false
		remove := p.remove
		record := clone(s.records[id])
		s.mu.Unlock()

		op, cancel := context.WithTimeout(ctx, time.Second)
		var err error
		if remove {
			err = s.store.(remover).DeleteHealth(op, id)
		} else {
			err = s.store.SaveHealth(op, record)
		}
		cancel()

		s.mu.Lock()
		if err != nil && !remove {
			s.dirty[id] = true
		}
		if p.again {
			// Includes reactivation during retirement and backoff changes that
			// reuse the same applied sequence. Never acknowledge the newer state.
			s.queue = append(s.queue, id)
			continue
		}
		if err == nil {
			delete(s.dirty, id)
			if remove {
				delete(s.records, id)
				delete(s.active, id)
			}
		}
		delete(s.pending, id)
		close(p.done)
	}
	for id, p := range s.pending {
		s.dirty[id] = true
		close(p.done)
		delete(s.pending, id)
	}
	s.queue = nil
}

// Wait is for explicit persistence acknowledgements, never inference.
func (s *Service) Wait(ctx context.Context, id TargetID) error {
	s.mu.Lock()
	p := s.pending[id]
	s.mu.Unlock()
	if p != nil {
		select {
		case <-p.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || s.dirty[id] {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) Retry() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryLocked()
}
func (s *Service) retryLocked() {
	for id := range s.dirty {
		if len(s.pending) >= maxPending {
			break
		}
		if s.pending[id] == nil {
			s.enqueueLocked(id, false)
		}
	}
}

// Maintain schedules retirement only for inactive, durably saved generations.
func (s *Service) Maintain(ctx context.Context, current map[TargetID]bool) {
	if _, ok := s.store.(remover); !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().Add(-7 * 24 * time.Hour)
	for id, r := range s.records {
		if ctx.Err() != nil || len(s.pending) >= maxPending || s.stopped {
			return
		}
		if !current[id] && s.active[id] == 0 && !s.dirty[id] && s.pending[id] == nil && r.UpdatedAt.Before(cutoff) {
			s.enqueueLocked(id, true)
		}
	}
}

func (s *Service) Shutdown(ctx context.Context) {
	s.mu.Lock()
	if !s.stopped {
		s.retryLocked()
		s.stopped = true
	}
	idle, cancel := s.idle, s.cancel
	s.mu.Unlock()
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			cancel()
		}
	}
}
