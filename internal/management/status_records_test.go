package management_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestStatusGetSeparatesRecordWritesAndMaintenance(t *testing.T) {
	failedAt := time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	succeededAt := failedAt.Add(time.Minute)
	for _, tc := range []struct {
		name     string
		status   routing.RecordStorageStatus
		warnings []string
	}{
		{name: "unobserved"},
		{
			name: "maintenance failure without record loss",
			status: routing.RecordStorageStatus{Maintenance: routing.RecordOperationStatus{
				Degraded: true, LastFailureAt: &failedAt, LastFailureReason: "timeout",
			}},
			warnings: []string{"record_maintenance_degraded"},
		},
		{
			name: "write loss remains visible after successful write",
			status: routing.RecordStorageStatus{Writes: routing.RecordOperationStatus{
				Degraded: true, LastFailureAt: &failedAt, LastFailureReason: "storage_error", LastSuccessAt: &succeededAt,
			}},
			warnings: []string{"records_degraded"},
		},
		{
			name: "maintenance recovery retains failure history without warning",
			status: routing.RecordStorageStatus{Maintenance: routing.RecordOperationStatus{
				LastFailureAt: &failedAt, LastFailureReason: "cancelled", LastSuccessAt: &succeededAt,
			}},
		},
		{
			name:     "independent failures",
			status:   routing.RecordStorageStatus{Writes: routing.RecordOperationStatus{Degraded: true}, Maintenance: routing.RecordOperationStatus{Degraded: true}},
			warnings: []string{"records_degraded", "record_maintenance_degraded"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := management.New(&memoryStore{s: routing.Snapshot{Version: 1}}, nil)
			calls := 0
			svc.RecordStorageStatus = func() routing.RecordStorageStatus { calls++; return tc.status }
			svc.RecordsDegraded = func() bool {
				t.Fatal("legacy callback must not be read separately from the status snapshot")
				return false
			}
			result, err := svc.Execute(context.Background(), "settings", management.Call{CapabilityID: "status.get", Input: json.RawMessage(`{}`)})
			if err != nil || !result.OK {
				t.Fatalf("status failed: %v %+v", err, result)
			}
			var data struct {
				Degraded bool                        `json:"records_degraded"`
				Storage  routing.RecordStorageStatus `json:"record_storage"`
			}
			if err := json.Unmarshal(result.Data, &data); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || data.Degraded != tc.status.Writes.Degraded || !reflect.DeepEqual(data.Storage, tc.status) || !slices.Equal(result.Warnings, tc.warnings) {
				t.Fatalf("status=%s warnings=%v snapshot calls=%d", result.Data, result.Warnings, calls)
			}
			var value any
			if err := json.Unmarshal(result.Data, &value); err != nil {
				t.Fatal(err)
			}
			if err := recordStatusSchema(t).Validate(value); err != nil {
				t.Fatalf("status does not satisfy its discovered schema: %v", err)
			}
		})
	}
}

func TestStatusGetRecordDiagnosticsCompatibilityAndSafety(t *testing.T) {
	svc := management.New(&memoryStore{s: routing.Snapshot{Version: 1}}, nil)
	svc.RecordsDegraded = func() bool { return true }
	result, err := svc.Execute(context.Background(), "settings", management.Call{CapabilityID: "status.get", Input: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	if _, ok := data["record_storage"]; ok || data["records_degraded"] != true || !slices.Equal(result.Warnings, []string{"records_degraded"}) {
		t.Fatalf("legacy status changed: %s warnings=%v", result.Data, result.Warnings)
	}
	schema := recordStatusSchema(t)
	if err := schema.Validate(data); err != nil {
		t.Fatal(err)
	}
	operation := map[string]any{"degraded": true, "last_failure_reason": "driver error containing SECRET"}
	data["record_storage"] = map[string]any{"writes": operation, "maintenance": map[string]any{"degraded": false}}
	if schema.Validate(data) == nil {
		t.Fatal("schema allowed a raw error instead of the safe classification")
	}
	operation["last_failure_reason"] = "sqlite_busy"
	if err := schema.Validate(data); err != nil {
		t.Fatal(err)
	}
	operation["last_failure_reason"] = "storage_error"
	operation["raw_error"] = "SECRET"
	if schema.Validate(data) == nil {
		t.Fatal("schema allowed uncontracted error details")
	}
}

func recordStatusSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	for _, capability := range contracts.Catalog() {
		if capability.ID != "status.get" {
			continue
		}
		var raw any
		if err := json.Unmarshal(capability.OutputSchema, &raw); err != nil {
			t.Fatal(err)
		}
		compiler := jsonschema.NewCompiler()
		const url = "https://router.invalid/status-output"
		if err := compiler.AddResource(url, raw); err != nil {
			t.Fatal(err)
		}
		schema, err := compiler.Compile(url)
		if err != nil {
			t.Fatal(err)
		}
		return schema
	}
	t.Fatal("status.get is absent from discovery")
	return nil
}
