package state

import (
	"context"
	"database/sql"
	"embed"
	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/credential"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/templates"
	_ "modernc.org/sqlite"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	dynamic                *cal.Runtime
	calMu                  sync.Mutex
	stopCal, doneCal       chan struct{}
	calDB                  *sql.DB
	captureKeyPath         string
	failureCaptureDegraded atomic.Bool
	recordLimit            int // Configured before serving requests.
	cipher                 *credential.Cipher
	db                     *sql.DB
	mu                     sync.Mutex
	now                    func() time.Time
}

func Open(path string, now func() time.Time) (*Store, error) {
	return OpenWithCipher(path, now, nil)
}

func OpenWithCipher(path string, now func() time.Time, cipher *credential.Cipher) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	absolute, e := filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(filepath.Dir(absolute), 0700); e != nil {
		return nil, e
	}
	u := url.URL{Scheme: "file", Path: absolute, RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(1000)"}
	registered, e := sql.Open("sqlite", u.String())
	if e != nil {
		return nil, storageError()
	}
	db := sql.OpenDB(sqliteConnector{source: registered.Driver(), dsn: u.String()})
	registered.Close()
	db.SetMaxOpenConns(1)
	s := &Store{captureKeyPath: absolute + ".capture-key", db: db, now: now, cipher: cipher, recordLimit: DefaultRecordLimit}
	if e = s.migrate(); e != nil {
		db.Close()
		return nil, e
	}
	if e = os.Chmod(absolute, 0600); e != nil {
		db.Close()
		return nil, e
	}
	if e = s.verifyCredentials(context.Background()); e != nil {
		db.Close()
		return nil, e
	}
	u.RawQuery = "_pragma=foreign_keys(1)&_pragma=busy_timeout(40)"
	s.calDB = sql.OpenDB(sqliteConnector{source: registered.Driver(), dsn: u.String()})
	s.calDB.SetMaxOpenConns(1)
	return s, nil
}
func (s *Store) migrate() error {
	ctx := context.Background()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return storageError()
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY)`); e != nil {
		return storageError()
	}
	entries, _ := migrations.ReadDir("migrations")
	for _, entry := range entries {
		var n int
		if e = tx.QueryRow(`SELECT count(*) FROM schema_migrations WHERE name=?`, entry.Name()).Scan(&n); e != nil {
			return storageError()
		}
		if n > 0 {
			continue
		}
		b, e := migrations.ReadFile("migrations/" + entry.Name())
		if e != nil {
			return e
		}
		if _, e = tx.Exec(string(b)); e != nil {
			return storageError()
		}
		if _, e = tx.Exec(`INSERT INTO schema_migrations(name) VALUES(?)`, entry.Name()); e != nil {
			return storageError()
		}
	}
	if _, e = tx.Exec(`INSERT OR IGNORE INTO config_meta(id,version,prompt,decision) VALUES(1,1,?,'{}')`, templates.Balanced()); e != nil {
		return storageError()
	}
	if e = tx.Commit(); e != nil {
		return storageError()
	}
	return nil
}
func (s *Store) Close() error {
	s.StopCalibration()
	if s.calDB != nil {
		_ = s.calDB.Close()
	}
	return s.db.Close()
}
func storageError() error { return routing.Fail("storage_error", "configuration storage unavailable") }
