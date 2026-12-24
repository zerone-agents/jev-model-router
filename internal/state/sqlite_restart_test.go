package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"modernc.org/sqlite"
)

// A scheduler snapshot can be canceled while SQLite is producing its first
// row. Even if QueryContext returns no Rows to close, the driver must release
// the read lock before the next instance commits its startup migration.
func TestRestartAfterCanceledSnapshotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	var cancelRead context.CancelFunc
	d := new(sqlite.Driver)
	d.MustRegisterScalarFunction("cancel_read", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		cancelRead()
		// Give the driver's cancellation watcher a chance to interrupt the
		// in-flight statement before it hands ownership to database/sql.
		runtime.Gosched()
		return int64(1), nil
	})
	db := sql.OpenDB(sqliteConnector{source: d, dsn: path})
	// Cancellation and handing the row to database/sql can race. Exercise
	// both outcomes, and require a cancellation before the single reopen.
	canceled := 0
	for range 8 {
		ctx, cancel := context.WithCancel(t.Context())
		cancelRead = cancel
		rows, err := db.QueryContext(ctx, "SELECT cancel_read() FROM config_meta WHERE id=1")
		cancel()
		if errors.Is(err, context.Canceled) {
			canceled++
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if canceled == 0 {
		t.Fatal("no read was interrupted before returning rows")
	}
	reopened, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
}
