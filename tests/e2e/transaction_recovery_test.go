package e2e

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestCLIConfigCommitBusyRecovery(t *testing.T) {
	i := newInstance(t)
	version := i.version()
	input := map[string]any{"id": "p", "base_url": i.upstream.URL + "/v1", "secret_ref": "env:TEST_PROVIDER_KEY"}
	reader, err := sql.Open("sqlite", i.cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var stored int64
	if err := tx.QueryRow("SELECT version FROM config_meta WHERE id=1").Scan(&stored); err != nil || stored != version {
		t.Fatalf("read version: %d %v", stored, err)
	}
	failed := i.call("providers.put", input, version, "blocked-commit")
	if failed.OK || failed.Error == nil || failed.Error.Code != "storage_error" {
		t.Fatalf("expected safe storage failure: %+v", failed.Error)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if i.version() != version {
		t.Fatal("failed write changed configuration")
	}
	if r := i.call("records.list", map[string]any{}, 0, ""); !r.OK {
		t.Fatalf("record reads failed after a configuration conflict: %+v", r.Error)
	}
	saved := i.call("providers.put", input, version, "blocked-commit")
	replay := i.call("providers.put", input, version, "blocked-commit")
	if !saved.OK || !replay.OK || replay.Meta.OperationID != saved.Meta.OperationID || i.version() != version+1 {
		t.Fatal("retry did not commit exactly once")
	}
}

func TestCLIRecordTimeoutRecovery(t *testing.T) {
	i := newInstance(t)
	i.provider()
	i.put("models.put", model("fast", true))
	reader, err := sql.Open("sqlite", i.cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM routing_records").Scan(&count); err != nil {
		t.Fatal(err)
	}

	infer := func(query string) {
		t.Helper()
		code, body := i.request("POST", "/v1/chat/completions", "inference-secret",
			`{"model":"fast","messages":[{"role":"user","content":"`+query+`"}]}`)
		if code != 200 || !strings.Contains(string(body), "OK") {
			t.Fatalf("inference: %d %s", code, body)
		}
	}
	infer("blocked")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	infer("next")
	records := i.call("records.list", map[string]any{}, 0, "")
	var page struct {
		Total   int
		Records []struct {
			Summary string `json:"request_summary"`
		}
	}
	if !records.OK || json.Unmarshal(records.Data, &page) != nil || page.Total != 1 || len(page.Records) != 1 || page.Records[0].Summary != "next" {
		t.Fatalf("unexpected records after recovery: %s", records.Data)
	}
	checkWarnings := func(degraded bool) {
		t.Helper()
		status := i.call("status.get", map[string]any{}, 0, "")
		if !status.OK || slices.Contains(status.Warnings, "records_degraded") != degraded || slices.Contains(status.Warnings, "record_maintenance_degraded") {
			t.Fatalf("unexpected status: %+v", status.Warnings)
		}
	}
	checkWarnings(true)
	i.server.Close()
	i.close()
	i.start()
	checkWarnings(false)
}
