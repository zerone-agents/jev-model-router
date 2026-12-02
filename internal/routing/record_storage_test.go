package routing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordSinkFunc func(context.Context, Record) error

func (f recordSinkFunc) Append(ctx context.Context, record Record) error { return f(ctx, record) }

func TestRecordStorageDiagnosticsSeparateFailuresAndRecovery(t *testing.T) {
	r := &Recorder{Sink: failedSink{}}
	r.Save(Record{})
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	r.ObserveMaintenance(ctx, errors.New("SECRET storage path and query"))
	failed := r.StorageStatus()
	if !failed.Writes.Degraded || failed.Writes.LastFailureReason != "storage_error" || failed.Writes.LastFailureAt == nil {
		t.Fatalf("missing write failure: %+v", failed.Writes)
	}
	if !failed.Maintenance.Degraded || failed.Maintenance.LastFailureReason != "timeout" || failed.Maintenance.LastFailureAt == nil {
		t.Fatalf("missing maintenance timeout: %+v", failed.Maintenance)
	}
	r.ObserveMaintenance(context.Background(), nil)
	recovered := r.StorageStatus()
	if recovered.Maintenance.Degraded || recovered.Maintenance.LastSuccessAt == nil || !recovered.Maintenance.LastFailureAt.Equal(*failed.Maintenance.LastFailureAt) {
		t.Fatalf("maintenance recovery lost history: %+v", recovered.Maintenance)
	}
	if !r.Degraded() || !recovered.Writes.Degraded {
		t.Fatal("cleanup recovery hid a failed record write")
	}
	b, err := json.Marshal(recovered)
	if err != nil || strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "storage path") {
		t.Fatalf("unsafe diagnostics: %s %v", b, err)
	}
	// Callers cannot alter a subsequent snapshot through retained time pointers.
	*recovered.Maintenance.LastFailureAt = time.Time{}
	*recovered.Maintenance.LastSuccessAt = time.Time{}
	if next := r.StorageStatus(); next.Maintenance.LastFailureAt.IsZero() || next.Maintenance.LastSuccessAt.IsZero() {
		t.Fatal("snapshot shares mutable timestamps")
	}
}

func TestRecorderTimeoutSurvivesMaskedStorageError(t *testing.T) {
	r := Recorder{Timeout: time.Millisecond, Sink: recordSinkFunc(func(ctx context.Context, _ Record) error {
		<-ctx.Done()
		return errors.New("masked database error")
	})}
	r.Save(Record{})
	status := r.StorageStatus()
	if !status.Writes.Degraded || status.Writes.LastFailureReason != "timeout" || status.Writes.LastSuccessAt != nil || status.Maintenance.Degraded {
		t.Fatalf("unexpected write timeout observation: %+v", status)
	}
}

func TestRecordStorageConcurrentSnapshots(t *testing.T) {
	r := Recorder{Sink: recordSinkFunc(func(context.Context, Record) error { return nil })}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var workers sync.WaitGroup
	for range 12 {
		workers.Go(func() {
			for range 10 {
				r.Save(Record{})
				r.ObserveMaintenance(ctx, context.Canceled)
				r.ObserveMaintenance(context.Background(), nil)
				_, err := json.Marshal(r.StorageStatus())
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	workers.Wait()
	status := r.StorageStatus()
	if status.Writes.Degraded || status.Writes.LastSuccessAt == nil || status.Maintenance.Degraded || status.Maintenance.LastFailureReason != "cancelled" {
		t.Fatalf("incorrect final observation: %+v", status)
	}
}
