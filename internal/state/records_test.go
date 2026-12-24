package state

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultRetentionSevenDays(t *testing.T) {
	now := time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC)
	s, e := Open(filepath.Join(t.TempDir(), "db"), func() time.Time { return now })
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for i, age := range []time.Duration{8 * 24 * time.Hour, 6 * 24 * time.Hour} {
		if e = s.Append(context.Background(), routing.Record{RequestID: fmt.Sprint(i), CreatedAt: now.Add(-age)}); e != nil {
			t.Fatal(e)
		}
	}
	if e = s.Prune(context.Background(), now, 0); e != nil {
		t.Fatal(e)
	}
	p, e := s.ListRecords(context.Background(), "", 50)
	if e != nil || len(p.Records) != 1 || p.Records[0].RequestID != "1" {
		t.Fatalf("%+v %v", p, e)
	}
}
func TestRecordPaginationBounded(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "db"), time.Now)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for i := 0; i < 3; i++ {
		if e = s.Append(context.Background(), routing.Record{RequestID: fmt.Sprint(i), CreatedAt: time.Now()}); e != nil {
			t.Fatal(e)
		}
	}
	a, e := s.ListRecords(context.Background(), "", 2)
	if e != nil || len(a.Records) != 2 || a.NextCursor == "" {
		t.Fatalf("%+v %v", a, e)
	}
	b, e := s.ListRecords(context.Background(), a.NextCursor, 2)
	if e != nil || len(b.Records) != 1 || b.Records[0].RequestID == a.Records[0].RequestID {
		t.Fatalf("%+v %v", b, e)
	}
	if _, e = s.ListRecords(context.Background(), "", 201); e == nil {
		t.Fatal("unbounded limit")
	}
}

func TestRecordCountRetentionAndOffset(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "db")
	s, e := Open(path, func() time.Time { return now })
	if e != nil {
		t.Fatal(e)
	}
	if e = s.ConfigureRecordLimit(ctx, 3); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 8; i++ {
		if e = s.Append(ctx, routing.Record{RequestID: fmt.Sprint(i), CreatedAt: now}); e != nil {
			t.Fatal(e)
		}
	}
	p, e := s.ListRecords(ctx, "", 2, 1)
	if e != nil || p.Total != 3 || len(p.Records) != 2 || p.Records[0].RequestID != "6" || p.Records[1].RequestID != "5" {
		t.Fatalf("page: %+v %v", p, e)
	}
	for _, v := range []struct {
		cursor string
		offset int
	}{{"", -1}, {"3", 1}} {
		if _, e = s.ListRecords(ctx, v.cursor, 2, v.offset); e == nil {
			t.Fatal("invalid pagination accepted")
		}
	}
	p, e = s.ListRecords(ctx, "", 2, 99)
	if e != nil || p.Total != 3 || len(p.Records) != 0 {
		t.Fatalf("past end %+v %v", p, e)
	}
	s.Close()
	s, e = Open(path, func() time.Time { return now })
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.ConfigureRecordLimit(ctx, 2); e != nil {
		t.Fatal(e)
	}
	p, e = s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 2 || p.Records[1].RequestID != "6" {
		t.Fatalf("restart %+v %v", p, e)
	}
	if e = s.Prune(ctx, now.Add(8*24*time.Hour), 7); e != nil {
		t.Fatal(e)
	}
	p, e = s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 0 || len(p.Records) != 0 {
		t.Fatalf("pruned count %+v %v", p, e)
	}
	if e = s.Append(ctx, routing.Record{RequestID: "new", CreatedAt: now}); e != nil {
		t.Fatal(e)
	}
	p, e = s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 1 {
		t.Fatalf("after prune %+v %v", p, e)
	}
}

func TestRecordRetentionBatchesAndLegacy(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	s, e := Open(filepath.Join(t.TempDir(), "db"), time.Now)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	// Seed an upgraded database with more rows than one cleanup batch.
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < recordPruneBatch+5; i++ {
		if _, e = tx.Exec(`INSERT INTO routing_records(request_id,created_ns,body) VALUES(?,?,?)`, fmt.Sprint(i), now.Add(-8*24*time.Hour).UnixNano(), `{"request_id":"old","generation_ms":900,"decision_ms":3}`); e != nil {
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if e = s.ConfigureRecordLimit(ctx, 2); e != nil {
		t.Fatal(e)
	}
	p, e := s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 2 || p.Records[0].RequestSummary != "" || p.Records[0].DecisionMillis != 3 {
		t.Fatalf("legacy %+v %v", p, e)
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "generation_ms") {
		t.Fatal("legacy generation timing leaked")
	}
	if e = s.Prune(ctx, now, 7); e != nil {
		t.Fatal(e)
	}
	p, e = s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 0 {
		t.Fatalf("expiry %+v %v", p, e)
	}
}

func TestRecordCountMigrationAndRollback(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db")
	s, e := Open(path, time.Now)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Append(ctx, routing.Record{RequestID: "old", CreatedAt: time.Now()}); e != nil {
		t.Fatal(e)
	}
	// Recreate the pre-counter schema with an existing record, then reopen.
	for _, q := range []string{`DROP TRIGGER routing_record_added`, `DROP TRIGGER routing_record_removed`, `DROP TABLE routing_record_count`, `DELETE FROM schema_migrations WHERE name='004_record_count.sql'`} {
		if _, e = s.db.Exec(q); e != nil {
			t.Fatal(e)
		}
	}
	s.Close()
	s, e = Open(path, time.Now)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	p, e := s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 1 {
		t.Fatalf("migration %+v %v", p, e)
	}
	if e = s.ConfigureRecordLimit(ctx, 1); e != nil {
		t.Fatal(e)
	}
	if _, e = s.db.Exec(`CREATE TRIGGER reject_record_removal BEFORE DELETE ON routing_records BEGIN SELECT RAISE(ABORT,'test'); END`); e != nil {
		t.Fatal(e)
	}
	if e = s.Append(ctx, routing.Record{RequestID: "new", CreatedAt: time.Now()}); e == nil {
		t.Fatal("expected rollback")
	}
	p, e = s.ListRecords(ctx, "", 20)
	if e != nil || p.Total != 1 || len(p.Records) != 1 || p.Records[0].RequestID != "old" {
		t.Fatalf("rollback %+v %v", p, e)
	}
}

func TestRecordEffortPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []routing.Record{
		{RequestID: "legacy", CreatedAt: time.Now()},
		{RequestID: "effort", CreatedAt: time.Now(), EffectiveEffort: "low", Attempts: []routing.AttemptSummary{{Index: 1, EffectiveEffort: "high"}, {Index: 2, EffectiveEffort: "low"}}},
	} {
		if err := s.Append(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s, err = Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	page, err := s.ListRecords(ctx, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 2 {
		t.Fatal(page)
	}
	for _, r := range page.Records {
		if r.RequestID == "legacy" {
			b, _ := json.Marshal(r)
			if strings.Contains(string(b), "effective_effort") {
				t.Fatal(string(b))
			}
		} else if r.EffectiveEffort != "low" || len(r.Attempts) != 2 || r.Attempts[0].EffectiveEffort != "high" || r.Attempts[1].EffectiveEffort != "low" {
			t.Fatal(r)
		}
	}
}

func TestPrivacyRecordsFilterBeforePagination(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "db"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	zero := int64(0)
	records := []routing.Record{
		{RequestID: "ordinary"},
		{RequestID: "classified", PrivacyOutcome: routing.PrivacyNonSensitive},
		{RequestID: "ordinary-between"},
		{RequestID: "failure", PrivacyFailure: "classification_unavailable"},
		{RequestID: "restricted", PrivacyRestriction: "local_only"},
		{RequestID: "zero-duration", PrivacyDurationMillis: &zero},
		{RequestID: "ordinary-latest"},
	}
	for _, r := range records {
		r.CreatedAt = time.Now()
		if err := s.Append(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.ListPrivacyRecords(ctx, "", 2)
	if err != nil || first.Total != 4 || len(first.Records) != 2 || first.Records[0].RequestID != "zero-duration" || first.Records[1].RequestID != "restricted" || first.NextCursor == "" {
		t.Fatalf("first %+v %v", first, err)
	}
	next, err := s.ListPrivacyRecords(ctx, first.NextCursor, 2)
	if err != nil || next.Total != 4 || len(next.Records) != 2 || next.Records[0].RequestID != "failure" || next.Records[1].RequestID != "classified" || next.NextCursor != "" {
		t.Fatalf("next %+v %v", next, err)
	}
	offset, err := s.ListPrivacyRecords(ctx, "", 2, 2)
	if err != nil || offset.Total != 4 || len(offset.Records) != 2 || offset.Records[0].RequestID != "failure" {
		t.Fatalf("offset %+v %v", offset, err)
	}
	empty, err := s.ListPrivacyRecords(ctx, "", 2, 99)
	if err != nil || empty.Total != 4 || len(empty.Records) != 0 {
		t.Fatalf("empty %+v %v", empty, err)
	}
	all, err := s.ListRecords(ctx, "", 20)
	if err != nil || all.Total != len(records) {
		t.Fatalf("all %+v %v", all, err)
	}
}

func TestRecordQueryPagination(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for n, q := range []string{"first", "other", "first", "", "first"} {
		if e := s.Append(ctx, routing.Record{RequestID: fmt.Sprint(n), CreatedAt: time.Now(), QueryID: q, RequestSummary: "same"}); e != nil {
			t.Fatal(e)
		}
	}
	page := func(cursor string, f RecordFilter) RecordPage {
		p, e := s.FilterRecords(ctx, cursor, 1, 0, f)
		if e != nil || len(p.Records) != 1 {
			t.Fatalf("%+v %v", p, e)
		}
		return p
	}
	groups := RecordFilter{GroupBy: "query"}
	p := page("", groups)
	if p.Total != 3 || p.Records[0].TurnCount != 3 || p.Records[0].RequestID != "4" {
		t.Fatal(p)
	}
	p = page(p.NextCursor, groups)
	if p.Records[0].QueryID != "3" {
		t.Fatal(p)
	}
	p = page(p.NextCursor, groups)
	if p.Records[0].QueryID != "other" || p.NextCursor != "" {
		t.Fatal(p)
	}
	cursor := ""
	for _, id := range []string{"0", "2", "4"} {
		p = page(cursor, RecordFilter{QueryID: "first"})
		if p.Total != 3 || p.Records[0].RequestID != id {
			t.Fatal(p)
		}
		cursor = p.NextCursor
	}
	if cursor != "" {
		t.Fatal(cursor)
	}
}
