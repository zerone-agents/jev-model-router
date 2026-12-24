package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"strconv"
	"time"
)

const DefaultRecordLimit = 100000
const recordPruneBatch = 1000

type RecordPage struct {
	Total      int              `json:"total"`
	Records    []routing.Record `json:"records"`
	NextCursor string           `json:"next_cursor"`
}

func (s *Store) Append(ctx context.Context, r routing.Record) error {
	b, e := json.Marshal(r)
	if e != nil {
		return storageError()
	}
	// busy_timeout belongs to the connection, not the transaction. Pin it
	// through cleanup so other operations never inherit the record budget.
	conn, e := s.db.Conn(ctx)
	if e != nil {
		return recordStorageError(e)
	}
	defer conn.Close()
	deadline, bounded := ctx.Deadline()
	var original int64
	if bounded {
		if e := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&original); e != nil {
			return recordStorageError(e)
		}
		defer restoreBusyTimeout(conn, original)
	}
	tx, e := conn.BeginTx(ctx, nil)
	if e != nil {
		return recordStorageError(e)
	}
	defer tx.Rollback()

	// SQLite's busy handler can outlive context cancellation, and the
	// driver commits with a background context. Charge each lock wait to
	// the same deadline, including time already spent acquiring the pool.
	limitWait := func() error {
		if !bounded {
			return nil
		}
		left := time.Until(deadline)
		if left <= 0 {
			return context.DeadlineExceeded
		}
		ms := min(original, left.Milliseconds())
		_, err := tx.ExecContext(ctx, "PRAGMA busy_timeout="+strconv.FormatInt(ms, 10))
		return err
	}
	if e := limitWait(); e != nil {
		return recordStorageError(e)
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO routing_records(request_id,created_ns,body,query_id) VALUES(?,?,?,NULLIF(?,''))`, r.RequestID, r.CreatedAt.UnixNano(), string(b), r.QueryID)
	if e != nil {
		return recordStorageError(e)
	}

	// The counter and insert/delete triggers run inside this transaction. Usually
	// this removes zero or one row, with no full-table count or deep offset scan.
	if e := limitWait(); e != nil {
		return recordStorageError(e)
	}
	_, e = tx.ExecContext(ctx, `DELETE FROM routing_records WHERE sequence IN
 (SELECT sequence FROM routing_records ORDER BY sequence LIMIT
 MAX(0,(SELECT total FROM routing_record_count WHERE id=1)-?))`, s.recordLimit)
	if e != nil {
		return recordStorageError(e)
	}
	if e := limitWait(); e != nil {
		return recordStorageError(e)
	}
	if e = tx.Commit(); e != nil {
		return recordStorageError(e)
	}
	return nil
}

func restoreBusyTimeout(conn *sql.Conn, ms int64) {
	// Cleanup must run even when the recording context expired. Discard
	// the connection on failure without retrying an already committed write.
	if _, err := conn.ExecContext(context.Background(), "PRAGMA busy_timeout="+strconv.FormatInt(ms, 10)); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// ConfigureRecordLimit is called once before serving requests. Existing excess
// records are removed in short transactions, so startup never needs a giant DELETE.
func (s *Store) ConfigureRecordLimit(ctx context.Context, max int) error {
	if max == 0 {
		max = DefaultRecordLimit
	}
	if max < 1 || max > 10000000 {
		return routing.Fail("invalid_request", "invalid record count limit")
	}
	for {
		result, err := s.db.ExecContext(ctx, `DELETE FROM routing_records WHERE sequence IN
   (SELECT sequence FROM routing_records ORDER BY sequence LIMIT
    MIN(?,MAX(0,(SELECT total FROM routing_record_count WHERE id=1)-?)))`, recordPruneBatch, max)
		if err != nil {
			return storageError()
		}
		n, err := result.RowsAffected()
		if err != nil {
			return storageError()
		}
		if n == 0 {
			break
		}
	}
	s.recordLimit = max
	return nil
}
func (s *Store) ListRecords(ctx context.Context, cursor string, limit int, offsets ...int) (RecordPage, error) {
	return s.listRecords(ctx, cursor, limit, RecordFilter{}, offsets...)
}

// ListPrivacyRecords filters before counting and pagination, including failed
// classifications and restriction-only records.
func (s *Store) ListPrivacyRecords(ctx context.Context, cursor string, limit int, offsets ...int) (RecordPage, error) {
	return s.listRecords(ctx, cursor, limit, RecordFilter{PrivacyOnly: true}, offsets...)
}

type RecordFilter struct {
	PrivacyOnly bool   `json:"privacy_only"`
	GroupBy     string `json:"group_by"`
	QueryID     string `json:"query_id"`
}

func (s *Store) FilterRecords(ctx context.Context, cursor string, limit, offset int, f RecordFilter) (RecordPage, error) {
	if f.GroupBy != "" && (f.GroupBy != "query" || f.QueryID != "") {
		return RecordPage{}, routing.Fail("invalid_request", "invalid query grouping")
	}
	return s.listRecords(ctx, cursor, limit, f, offset)
}
func (s *Store) listRecords(ctx context.Context, cursor string, limit int, f RecordFilter, offsets ...int) (RecordPage, error) {
	out := RecordPage{Records: []routing.Record{}}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return out, routing.Fail("invalid_request", "record limit out of range")
	}
	offset := 0
	if len(offsets) > 1 {
		return out, routing.Fail("invalid_request", "invalid record offset")
	}
	if len(offsets) == 1 {
		offset = offsets[0]
	}
	if offset < 0 || (offset > 0 && cursor != "") {
		return out, routing.Fail("invalid_request", "invalid record pagination")
	}
	before := int64(1<<63 - 1)
	if cursor != "" {
		v, e := strconv.ParseInt(cursor, 10, 64)
		if e != nil || v < 1 {
			return out, routing.Fail("invalid_request", "invalid record cursor")
		}
		before = v
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return out, storageError()
	}
	defer tx.Rollback()
	filter := ""
	countQuery := `SELECT total FROM routing_record_count WHERE id=1`
	if f.PrivacyOnly {
		filter = ` AND (COALESCE(json_extract(body,'$.privacy_outcome'),'') != ''
 OR json_extract(body,'$.privacy_duration_ms') IS NOT NULL
 OR COALESCE(json_extract(body,'$.privacy_restriction'),'') != ''
 OR COALESCE(json_extract(body,'$.privacy_failure'),'') != '')`
		countQuery = `SELECT COUNT(*) FROM routing_records WHERE 1=1` + filter
	}
	const key = "COALESCE(query_id,request_id)"
	var args []any
	if f.QueryID != "" {
		filter += " AND " + key + "=?"
		args = append(args, f.QueryID)
		countQuery = "SELECT COUNT(*) FROM routing_records WHERE 1=1" + filter
	}
	// Select representative rows before loading bodies. The group index keeps
	// aggregate scans independent of the size of JSON diagnostics.
	pageSQL := "SELECT sequence,0 AS turns FROM routing_records WHERE 1=1" + filter + " AND sequence<? ORDER BY sequence DESC"
	order := "DESC"
	if f.GroupBy == "query" {
		groups := " FROM routing_records WHERE 1=1" + filter + " GROUP BY " + key
		countQuery = "SELECT COUNT(*) FROM (SELECT 1" + groups + ")"
		pageSQL = "SELECT MAX(sequence) AS sequence,COUNT(*) AS turns" + groups + " HAVING MAX(sequence)<? ORDER BY MAX(sequence) DESC"
	} else if f.QueryID != "" {
		if cursor == "" {
			before = 0
		}
		pageSQL = "SELECT sequence,0 AS turns FROM routing_records WHERE 1=1" + filter + " AND sequence>? ORDER BY sequence ASC"
		order = "ASC"
	}
	if e = tx.QueryRowContext(ctx, countQuery, args...).Scan(&out.Total); e != nil {
		return out, storageError()
	}
	rows, e := tx.QueryContext(ctx, `WITH page AS (`+pageSQL+` LIMIT ? OFFSET ?)
 SELECT r.sequence,r.body,EXISTS (SELECT 1 FROM failure_captures WHERE request_id=r.request_id AND created_ns>?),COALESCE(r.query_id,r.request_id),page.turns
 FROM page JOIN routing_records r ON r.sequence=page.sequence ORDER BY r.sequence `+order, append(args, before, limit+1, offset, s.now().Add(-captureRetention).UnixNano())...)
	if e != nil {
		return out, storageError()
	}
	defer rows.Close()
	last := int64(0)
	for rows.Next() {
		var seq int64
		var b []byte
		var captureAvailable bool
		var queryID string
		var turns int
		if rows.Scan(&seq, &b, &captureAvailable, &queryID, &turns) != nil {
			return out, storageError()
		}
		if len(out.Records) == limit {
			out.NextCursor = strconv.FormatInt(last, 10)
			break
		}
		var r routing.Record
		if json.Unmarshal(b, &r) != nil {
			return out, storageError()
		}
		r.QueryID = queryID
		r.TurnCount = turns
		r.FailureCaptureAvailable = captureAvailable
		out.Records = append(out.Records, r)
		last = seq
	}
	if rows.Err() != nil {
		return out, storageError()
	}
	return out, nil
}
func (s *Store) Prune(ctx context.Context, now time.Time, days int) error {
	if days == 0 {
		days = 7
	}
	if days < 1 || days > 3650 {
		return routing.Fail("invalid_request", "invalid retention")
	}
	for {
		result, e := s.db.ExecContext(ctx, `DELETE FROM routing_records WHERE sequence IN
   (SELECT sequence FROM routing_records WHERE created_ns<? ORDER BY created_ns LIMIT ?)`, now.Add(-time.Duration(days)*24*time.Hour).UnixNano(), recordPruneBatch)
		if e != nil {
			return recordStorageError(e)
		}
		n, e := result.RowsAffected()
		if e != nil {
			return recordStorageError(e)
		}
		if n < recordPruneBatch {
			return s.pruneFailureCaptures(ctx, now)
		}
	}
}

// Only expose a stable classification. SQLite extended result codes carry the
// primary result code in their low byte.
func recordStorageError(err error) error {
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return routing.ErrRecordStorageBusy
		}
	}
	return storageError()
}
