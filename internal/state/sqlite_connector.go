package state

import (
	"context"
	"database/sql/driver"
	"errors"
)

// Use the registered SQLite driver so that connection hooks and SQL functions
// also apply to replacement connections.
type sqliteConnector struct {
	source driver.Driver
	dsn    string
}

func (c sqliteConnector) Driver() driver.Driver { return c.source }

func (c sqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := c.source.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	conn, ok := raw.(sqliteConnection)
	if !ok {
		raw.Close()
		return nil, errors.New("unsupported SQLite driver connection")
	}
	return &guardedConn{sqliteConnection: conn}, nil
}

// Preserve the driver's context-aware operations and pool checks.
type sqliteConnection interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type guardedConn struct {
	sqliteConnection
	discard bool
}

func (c *guardedConn) IsValid() bool { return !c.discard && c.sqliteConnection.IsValid() }

func (c *guardedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *guardedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.sqliteConnection.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &guardedTx{Tx: tx, conn: c}, nil
}

// SQLite can leave a transaction active when COMMIT fails with SQLITE_BUSY.
// database/sql has already finished the Tx, so deferred Rollback cannot help.
// Invalidate before returning to the pool, preserving the original error and
// never asking database/sql to retry a write with an uncertain outcome.
type guardedTx struct {
	driver.Tx
	conn *guardedConn
}

func (t *guardedTx) Commit() error {
	err := t.Tx.Commit()
	if err != nil {
		t.conn.discard = true
	}
	return err
}

func (t *guardedTx) Rollback() error {
	err := t.Tx.Rollback()
	if err != nil {
		t.conn.discard = true
	}
	return err
}
