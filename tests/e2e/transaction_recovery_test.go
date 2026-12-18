package e2e

import (
	"database/sql"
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
