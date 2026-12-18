package routing

import (
	"context"
	"errors"
	"time"
)

var ErrRecordStorageBusy = errors.New("record storage busy")

// RecordStorageStatus separates missing records from delayed retention work.
// Observations are local to one running process and contain no storage error text.
type RecordStorageStatus struct {
	Writes      RecordOperationStatus `json:"writes"`
	Maintenance RecordOperationStatus `json:"maintenance"`
}

type RecordOperationStatus struct {
	Degraded          bool       `json:"degraded"`
	LastSuccessAt     *time.Time `json:"last_success_at,omitempty"`
	LastFailureAt     *time.Time `json:"last_failure_at,omitempty"`
	LastFailureReason string     `json:"last_failure_reason,omitempty"`
}

func (s *RecordOperationStatus) observe(ctx context.Context, err error, recoverable bool) {
	now := time.Now().UTC()
	if err == nil {
		s.LastSuccessAt = &now
		if recoverable {
			s.Degraded = false
		}
		return
	}
	s.Degraded = true
	s.LastFailureAt = &now
	s.LastFailureReason = "storage_error"
	switch {
	case errors.Is(err, ErrRecordStorageBusy):
		s.LastFailureReason = "sqlite_busy"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		s.LastFailureReason = "timeout"
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		s.LastFailureReason = "cancelled"
	}
}

func (s RecordOperationStatus) snapshot() RecordOperationStatus {
	if s.LastSuccessAt != nil {
		at := *s.LastSuccessAt
		s.LastSuccessAt = &at
	}
	if s.LastFailureAt != nil {
		at := *s.LastFailureAt
		s.LastFailureAt = &at
	}
	return s
}

func (r *Recorder) StorageStatus() RecordStorageStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return RecordStorageStatus{Writes: r.status.Writes.snapshot(), Maintenance: r.status.Maintenance.snapshot()}
}

// Maintenance can recover: successful cleanup catches up with retained entries.
// Successful writes cannot prove that an earlier missing record was recovered.
func (r *Recorder) ObserveMaintenance(ctx context.Context, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.Maintenance.observe(ctx, err, true)
}
