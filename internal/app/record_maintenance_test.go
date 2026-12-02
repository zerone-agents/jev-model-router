package app

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/state"
	sqlite "modernc.org/sqlite"
)

var registerRetentionDelay sync.Once
var retentionDelayError error

// Exercise the production startup path with an expired capture whose deletion
// takes longer than a request's record-write budget. No generation is involved.
func TestStartupRecordMaintenanceUsesIndependentBudget(t *testing.T) {
	registerRetentionDelay.Do(func() {
		retentionDelayError = sqlite.RegisterScalarFunction("test_record_retention_delay", 0,
			func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
				time.Sleep(200 * time.Millisecond)
				return int64(1), nil
			})
	})
	if retentionDelayError != nil {
		t.Fatal(retentionDelayError)
	}
	cfg := recordMaintenanceConfig(t)
	if cfg.RecordTimeout != 100*time.Millisecond {
		t.Fatalf("unexpected request record budget: %s", cfg.RecordTimeout)
	}
	seedExpiredCapture(t, cfg.Database, `CREATE TRIGGER slow_capture_retention
BEFORE DELETE ON failure_captures BEGIN SELECT test_record_retention_delay(); END`)

	h, closeHandler, err := Handler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHandler()
	status := readRecordMaintenanceStatus(t, h)
	if status.Data.RecordsDegraded {
		t.Fatal("startup retention exceeding 100ms reported lost routing records before any generation request")
	}
	if status.Data.Storage == nil || status.Data.Storage.Maintenance.Degraded || status.Data.Storage.Maintenance.LastSuccessAt == nil {
		t.Fatalf("successful startup maintenance not reported: %+v", status.Data.Storage)
	}
	db := openMaintenanceFixtureDB(t, cfg.Database)
	defer db.Close()
	var remaining int
	if err := db.QueryRow(`SELECT count(*) FROM failure_captures`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expired captures were not removed: %d", remaining)
	}
}

func TestCaptureMaintenanceFailureDoesNotReportRoutingWriteLoss(t *testing.T) {
	cfg := recordMaintenanceConfig(t)
	seedExpiredCapture(t, cfg.Database, `CREATE TRIGGER reject_capture_retention
BEFORE DELETE ON failure_captures BEGIN SELECT RAISE(ABORT,'retention fixture'); END`)
	h, closeHandler, err := Handler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHandler()
	status := readRecordMaintenanceStatus(t, h)
	if status.Data.RecordsDegraded {
		t.Fatal("capture retention failure was reported as routing record write loss")
	}
	if status.Data.Storage == nil {
		t.Fatal("record storage diagnostics missing")
	}
	if status.Data.Storage.Writes.Degraded || !status.Data.Storage.Maintenance.Degraded {
		t.Fatalf("maintenance and write status were conflated: %+v", status.Data.Storage)
	}
	if status.Data.Storage.Maintenance.LastFailureReason != "storage_error" || status.Data.Storage.Maintenance.LastFailureAt == nil {
		t.Fatalf("maintenance failure diagnostics missing: %+v", status.Data.Storage.Maintenance)
	}
	var warning bool
	for _, code := range status.Warnings {
		if code == "records_degraded" {
			t.Fatal("record-loss warning returned for maintenance failure")
		}
		warning = warning || code == "record_maintenance_degraded"
	}
	if !warning {
		t.Fatal("maintenance failure warning missing")
	}
}

func TestRecordMaintenanceRecoversWithoutHidingWriteLoss(t *testing.T) {
	cfg := recordMaintenanceConfig(t)
	seedExpiredCapture(t, cfg.Database, `CREATE TRIGGER reject_capture_retention
BEFORE DELETE ON failure_captures BEGIN SELECT RAISE(ABORT,'retention fixture'); END`)
	store, err := state.Open(cfg.Database, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recorder := &routing.Recorder{Sink: store, Timeout: cfg.RecordTimeout}
	prune := func(ctx context.Context) error { return store.Prune(ctx, time.Now(), cfg.RetentionDays) }
	maintainRecords(context.Background(), recorder, time.Second, prune)
	failed := recorder.StorageStatus().Maintenance
	if !failed.Degraded || failed.LastFailureAt == nil || failed.LastFailureReason != "storage_error" || recorder.Degraded() {
		t.Fatalf("retention failure observation: %+v", recorder.StorageStatus())
	}

	db := openMaintenanceFixtureDB(t, cfg.Database)
	if _, err := db.Exec(`DROP TRIGGER reject_capture_retention`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	maintainRecords(context.Background(), recorder, time.Second, prune)
	recovered := recorder.StorageStatus().Maintenance
	if recovered.Degraded || recovered.LastSuccessAt == nil || recovered.LastFailureAt == nil ||
		!recovered.LastFailureAt.Equal(*failed.LastFailureAt) || recovered.LastFailureReason != failed.LastFailureReason {
		t.Fatalf("recovery lost failure history or did not recover: %+v", recovered)
	}

	record := routing.Record{RequestID: "first", CreatedAt: time.Now(), Outcome: "success"}
	recorder.Save(record)
	if recorder.Degraded() {
		t.Fatal("successful routing record write marked degraded")
	}
	// A duplicate ID is rejected by the actual SQLite sink. Later successful
	// writes and retention work cannot recover that lost record.
	recorder.Save(record)
	writeFailure := recorder.StorageStatus().Writes
	if !writeFailure.Degraded || writeFailure.LastFailureAt == nil {
		t.Fatal("rejected routing record was not reported")
	}
	record.RequestID = "later"
	recorder.Save(record)
	maintainRecords(context.Background(), recorder, time.Second, prune)
	status := recorder.StorageStatus()
	if !status.Writes.Degraded || status.Writes.LastSuccessAt == nil || status.Writes.LastFailureAt == nil ||
		!status.Writes.LastFailureAt.Equal(*writeFailure.LastFailureAt) || status.Maintenance.Degraded {
		t.Fatalf("maintenance or later write cleared actual record loss: %+v", status)
	}
	page, err := store.ListRecords(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 {
		t.Fatalf("successful writes were not retained: %d", page.Total)
	}
}

func TestRecordMaintenanceDeadlineIsReported(t *testing.T) {
	recorder := &routing.Recorder{}
	maintainRecords(context.Background(), recorder, 5*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		// State intentionally returns a safe generic error; the caller's expired
		// context still supplies the timeout classification.
		return errors.New("storage unavailable")
	})
	status := recorder.StorageStatus()
	if recorder.Degraded() || !status.Maintenance.Degraded || status.Maintenance.LastFailureAt == nil ||
		status.Maintenance.LastFailureReason != "timeout" {
		t.Fatalf("maintenance deadline was not classified separately: %+v", status)
	}
}

func TestRecordMaintenanceShutdownPreservesObservations(t *testing.T) {
	for _, when := range []string{"before_prune", "during_prune"} {
		t.Run(when, func(t *testing.T) {
			recorder := &routing.Recorder{}
			recorder.ObserveMaintenance(context.Background(), errors.New("earlier storage failure"))
			before := recorder.StorageStatus()
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			if when == "before_prune" {
				cancel()
			}
			called := false
			maintainRecords(parent, recorder, time.Second, func(ctx context.Context) error {
				called = true
				cancel()
				<-ctx.Done()
				return errors.New("storage unavailable")
			})
			if called != (when == "during_prune") {
				t.Fatalf("unexpected cleanup invocation during %s: %v", when, called)
			}
			if after := recorder.StorageStatus(); !reflect.DeepEqual(after, before) {
				t.Fatalf("shutdown changed storage health: before=%+v after=%+v", before, after)
			}
		})
	}
}

type recordMaintenanceResponse struct {
	OK       bool     `json:"ok"`
	Warnings []string `json:"warnings"`
	Data     struct {
		RecordsDegraded bool `json:"records_degraded"`
		Storage         *struct {
			Writes      recordOperationView `json:"writes"`
			Maintenance recordOperationView `json:"maintenance"`
		} `json:"record_storage"`
	} `json:"data"`
}

type recordOperationView struct {
	Degraded          bool       `json:"degraded"`
	LastSuccessAt     *time.Time `json:"last_success_at"`
	LastFailureAt     *time.Time `json:"last_failure_at"`
	LastFailureReason string     `json:"last_failure_reason"`
}

func readRecordMaintenanceStatus(t *testing.T, h http.Handler) recordMaintenanceResponse {
	t.Helper()
	req := httptest.NewRequest("POST", "/admin/v1/call/status.get", strings.NewReader(`{"input":{}}`))
	req.Header.Set("Authorization", "Bearer settings-test")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var status recordMaintenanceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !status.OK {
		t.Fatalf("status.get failed: %d %s", w.Code, w.Body.String())
	}
	return status
}

func recordMaintenanceConfig(t *testing.T) Config {
	t.Helper()
	t.Setenv("JEV_ROUTER_SETTINGS_TOKEN", "settings-test")
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "inference-test")
	cfg, err := LoadConfig("", func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = filepath.Join(t.TempDir(), "router.sqlite")
	store, err := state.Open(cfg.Database, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func openMaintenanceFixtureDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func seedExpiredCapture(t *testing.T, path, trigger string) {
	t.Helper()
	db := openMaintenanceFixtureDB(t, path)
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO failure_captures(request_id,created_ns,body,charge) VALUES(?,?,?,?)`,
		"maintenance-fixture", time.Now().Add(-25*time.Hour).UnixNano(), `{}`, 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
}
