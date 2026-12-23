package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestRecordCommitBusyRecovery(t *testing.T) {
	testRecordBusyRecovery(t, "commit", 3*time.Second, 25)
}

func TestRecordBusyDeadline(t *testing.T) {
	for _, lock := range []string{"commit", "insert"} {
		t.Run(lock, func(t *testing.T) { testRecordBusyRecovery(t, lock, 100*time.Millisecond, 1000) })
	}
}

func testRecordBusyRecovery(t *testing.T, lock string, budget time.Duration, busyMS int) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "router.sqlite")
	s, err := Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	if err := s.Append(ctx, routing.Record{RequestID: "expired", CreatedAt: now.Add(-8 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// A separate SQLite reader allows INSERT but prevents COMMIT in rollback journal mode.
	reader, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM routing_records").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if lock == "insert" {
		if _, err := tx.ExecContext(ctx, "UPDATE routing_record_count SET total=total"); err != nil {
			t.Fatal(err)
		}
	}
	if busyMS != 1000 {
		if _, err := s.db.ExecContext(ctx, "PRAGMA busy_timeout="+strconv.Itoa(busyMS)); err != nil {
			t.Fatal(err)
		}
	}
	rec := &routing.Recorder{Sink: s, Timeout: budget}
	start := time.Now()
	rec.Save(routing.Record{RequestID: "blocked", CreatedAt: now})
	elapsed := time.Since(start)
	t.Logf("blocked %s took %s with budget %s", lock, elapsed, budget)
	if elapsed > min(budget, time.Duration(busyMS)*time.Millisecond)+100*time.Millisecond {
		t.Errorf("blocked %s took %s with budget %s", lock, elapsed, rec.Timeout)
	}
	if !rec.Degraded() {
		t.Fatal("expected blocked record write to fail")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Maintenance can appear to succeed inside a leaked transaction.
	if err := s.Prune(ctx, now, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListRecords(ctx, "", 10); err != nil {
		t.Fatalf("list after lock release: %v", err)
	}
	rec.Save(routing.Record{RequestID: "new", CreatedAt: now})
	page, err := s.ListRecords(ctx, "", 10)
	if err != nil || page.Total != 1 || len(page.Records) != 1 || page.Records[0].RequestID != "new" {
		t.Fatalf("unexpected records after recovery: %+v %v", page, err)
	}
	var id string
	if err := reader.QueryRowContext(ctx, "SELECT count(*),min(request_id) FROM routing_records").Scan(&count, &id); err != nil || count != 1 || id != "new" {
		t.Fatalf("external read: %d %q %v", count, id, err)
	}
	var busy int
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 1000 {
		t.Fatalf("busy timeout after recovery: %d %v", busy, err)
	}
	status := rec.StorageStatus().Writes
	// At the request deadline either SQLite or context cancellation can win.
	timedOut := budget <= time.Duration(busyMS)*time.Millisecond && status.LastFailureReason == "timeout"
	if !status.Degraded || status.LastSuccessAt == nil || (status.LastFailureReason != "sqlite_busy" && !timedOut) {
		t.Fatalf("unexpected write status: %+v", status)
	}
}

func TestMaintenanceBusyRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "router.sqlite")
	s, err := Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.ExecContext(ctx, "PRAGMA busy_timeout=25"); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE routing_record_count SET total=total"); err != nil {
		t.Fatal(err)
	}
	rec := &routing.Recorder{Sink: s}
	rec.ObserveMaintenance(ctx, s.Prune(ctx, time.Now(), 7))
	status := rec.StorageStatus()
	if !status.Maintenance.Degraded || status.Maintenance.LastFailureReason != "sqlite_busy" || status.Writes.Degraded {
		t.Fatalf("unexpected maintenance failure: %+v", status)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	rec.ObserveMaintenance(ctx, s.Prune(ctx, time.Now(), 7))
	if rec.StorageStatus().Maintenance.Degraded {
		t.Fatal("maintenance did not recover")
	}
}

func TestFailedRollbackDiscardsSQLiteConnection(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "router.sqlite"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A connection-local marker distinguishes an actual reconnect from simple reuse.
	if _, err := s.db.Exec("CREATE TEMP TABLE marker (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// End the native transaction underneath database/sql to force Rollback to fail.
	if _, err := tx.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err == nil {
		t.Fatal("expected rollback failure")
	}
	var markers, fk, busy int
	if err := s.db.QueryRow("SELECT count(*) FROM sqlite_temp_master WHERE name='marker'").Scan(&markers); err != nil || markers != 0 {
		t.Fatalf("connection retained: %d %v", markers, err)
	}
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign keys: %d %v", fk, err)
	}
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 1000 {
		t.Fatalf("busy timeout: %d %v", busy, err)
	}
}
