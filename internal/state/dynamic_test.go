package state

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestCalibrationQueueAndRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := s.StartCalibration(true)
	k := cal.Key{Model: "m", Method: "test", Binding: "binding"}
	scope := cal.Leaf(210000, true, nil)
	item := cal.Feedback{Key: k, Epoch: c.View().Epoch, Limit: 256000, Manual: 10000, Observation: cal.Observation{Query: "q", Turn: "r", Leaf: scope, Measurement: cal.Measurement{Input: 210000, Actual: 252000, Reserve: 4000}}}
	c.Submit(item)
	s.StopCalibration()
	s.Close()
	s, err = Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c = s.StartCalibration(true)
	defer s.StopCalibration()
	if c.View().Data[k] == nil || len(c.View().Data[k].Ratios(scope)) != 1 {
		t.Fatal("not restored", c.Status())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM calibration_samples").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestCalibrationContentionAndCorruption(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := s.StartCalibration(true)
	k := cal.Key{Model: "m", Method: "test", Binding: "binding"}
	leaf := cal.Leaf(210000, true, nil)
	f := cal.Feedback{Key: k, Epoch: r.State().Epoch, Limit: 256000, Manual: 10000, Observation: cal.Observation{Query: "q", Turn: "r", Leaf: leaf, Measurement: cal.Measurement{Input: 210000, Actual: 252000, Reserve: 4000}}}
	for _, write := range []bool{true, false} {
		tx, e := s.db.Begin()
		if e != nil {
			t.Fatal(e)
		}
		if write {
			_, e = tx.Exec("UPDATE calibration_states SET modified_ns=1")
		} else {
			var n int
			e = tx.QueryRow("SELECT count(*) FROM calibration_states").Scan(&n)
		}
		if e != nil {
			t.Fatal(e)
		}
		if e = s.flushCalibration([]cal.Feedback{f}, false); e == nil || r.State().Data[k] != nil {
			t.Fatal("uncommitted state", e)
		}
		if e = tx.Rollback(); e != nil {
			t.Fatal(e)
		}
	}
	if err = s.flushCalibration([]cal.Feedback{f, f}, false); err != nil || len(r.State().Data[k].Ratios(leaf)) != 1 {
		t.Fatal(err)
	}
	s.StopCalibration()
	if _, err = s.db.Exec("UPDATE calibration_states SET payload=CAST(replace(CAST(payload AS TEXT),'256000','255999') AS BLOB) WHERE id=?", calibrationID(k)); err != nil {
		t.Fatal(err)
	}
	r = s.StartCalibration(true)
	if r.Status()["restore_degraded"] != true || len(r.State().Data) != 0 {
		t.Fatal("accepted damaged header")
	}
}

func TestCalibrationOldestSampleBudget(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.Now()
	data := map[cal.Key]*cal.Book{}
	a, b := cal.Key{Model: "a", Binding: "a"}, cal.Key{Model: "b", Binding: "b"}
	for j, key := range []cal.Key{a, b, a} {
		if data[key] == nil {
			data[key] = cal.NewBook(256000, 10000)
		}
		id := []string{"one", "two", "three"}[j]
		data[key].Add(now.Add(time.Duration(j)*time.Second), cal.Observation{Leaf: cal.Leaf(210000, true, nil), Query: id, Turn: id, Measurement: cal.Measurement{Input: 210000, Actual: 245000}})
		if err = persistBook(ctx, tx, key, data[key], now.Add(time.Duration(j)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	var size int
	if err = tx.QueryRow("SELECT sum(length(s.payload)+length(q.payload)+256)+256 FROM calibration_states s JOIN calibration_samples q ON q.id=s.id").Scan(&size); err != nil {
		t.Fatal(err)
	}
	if err = enforceCalibrationLimit(ctx, tx, data, size-1); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	restored, err := loadCalibration(ctx, s.db, now)
	if err != nil || len(restored) != 2 || len(restored[a].Ratios(cal.Scope{})) != 1 || restored[a].Nodes["/"].Order[0] != "three" || len(restored[b].Ratios(cal.Scope{})) != 1 {
		t.Fatal("evicted the wrong observation", err)
	}
}

func TestIncompleteRestoreCannotAcknowledgeReset(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	cfg, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := routing.Target{Model: routing.Model{ID: "m", ProviderID: "p", Capabilities: routing.Capabilities{ContextLimit: 256000}}, Provider: routing.Provider{ID: "p", BaseURL: "https://example.com/v1"}}
	cfg.Models = []routing.Model{target.Model}
	cfg.Providers = []routing.Provider{target.Provider}
	key := routing.CalibrationKey(target, routing.ContextEstimatorVersion)
	leaf := cal.Leaf(220000, true, nil)
	book := cal.NewBook(256000, 13000)
	book.Leaves[leaf.Key()] = &cal.Destination{Leaf: leaf, Winner: cal.Policy{Generation: 1, Level: 3, Factor: 10500, Deadline: time.Now().Add(time.Hour), Reference: cal.Reference{Manual: 13000, Incumbent: 13000}}}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = save(ctx, tx, cfg); err != nil {
		t.Fatal(err)
	}
	if err = persistBook(ctx, tx, key, book, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("INSERT INTO calibration_states VALUES(?,X'01',0)", dirtyKey); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Fail startup reads deterministically, then release the exclusive lock before reset.
	if _, err = s.db.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	lock, err := s.calDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err = lock.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	runtime := s.StartCalibration(true)
	if _, err = lock.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if runtime.Restored() || runtime.View() != nil {
		t.Fatal("expected unavailable snapshot")
	}
	reset := management.Call{CapabilityID: "calibration.reset", Input: []byte(`{"model_id":"m"}`), ExpectedVersion: &cfg.Version, IdempotencyKey: "reset-restore"}
	if _, err = s.Apply(ctx, "settings", reset, nil); err == nil {
		t.Fatal("reset acknowledged without complete restore")
	}
	s.StopCalibration()
	var n int
	for sql, want := range map[string]int{"SELECT count(*) FROM calibration_states WHERE id='unclean'": 1, "SELECT count(*) FROM idempotency WHERE key='reset-restore'": 0} {
		if err = s.db.QueryRow(sql).Scan(&n); err != nil || n != want {
			t.Fatal(sql, n, err)
		}
	}
	runtime = s.StartCalibration(true)
	if !runtime.Restored() || runtime.State().Data[key] == nil || runtime.State().Data[key].Active(leaf).Generation != 0 {
		t.Fatal("unsafe restore")
	}
	if _, err = s.Apply(ctx, "settings", reset, nil); err != nil {
		t.Fatal(err)
	}
	s.StopCalibration()
	if restored := s.StartCalibration(true); !restored.Restored() || restored.State().Data[key] != nil {
		t.Fatal("reset lost after restart")
	}
}

func TestPromptEditKeepsPinnedCandidates(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	cfg, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := routing.Provider{ID: "p", BaseURL: "https://example.com/v1", SecretRef: "env:KEY"}
	a := routing.Model{ID: "a", ProviderID: "p", UpstreamName: "a", Description: "text", Location: "cloud", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 256000}}
	b := a
	b.ID, b.UpstreamName, b.Capabilities.ContextLimit = "b", "b", 1000000
	cfg.Models = []routing.Model{a, b}
	cfg.Providers = []routing.Provider{p}
	key := routing.CalibrationKey(routing.Target{Model: a, Provider: p}, routing.ContextEstimatorVersion)
	leaf := cal.Leaf(220000, true, nil)
	book := cal.NewBook(256000, cal.Base)
	book.Leaves[leaf.Key()] = &cal.Destination{Leaf: leaf, Winner: cal.Policy{Generation: 1, Level: 3, Deadline: time.Now().Add(time.Hour), Factor: 12000, Reference: cal.Reference{Manual: cal.Base, Incumbent: cal.Base}}}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = save(ctx, tx, cfg); err != nil {
		t.Fatal(err)
	}
	if err = persistBook(ctx, tx, key, book, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := s.StartCalibration(true)
	defer s.StopCalibration()
	pinned := r.View()
	planner := routing.Planner{Calibration: r}
	check := func() {
		t.Helper()
		req := routing.Request{Model: "auto", Messages: []routing.Message{{Role: "user", Content: []byte(`"hi"`)}}}
		plan, err := planner.PlanWithOptions(ctx, cfg, req, func(routing.Target) error { return nil }, func(routing.Target) (routing.ContextEstimate, bool, error) {
			return routing.ContextEstimate{InputTokens: 220000, OutputReserve: 8000, TotalTokens: 228000, Method: routing.ContextEstimatorVersion, CoverageKnown: true}, false, nil
		}, routing.PlanOptions{Calibration: pinned})
		if err != nil || len(plan.CandidateIDs) != 1 || plan.CandidateIDs[0] != "b" {
			t.Fatal(plan.CandidateIDs, plan.CapacityChecks, err)
		}
	}
	check()
	if _, err = s.Apply(ctx, "settings", management.Call{CapabilityID: "prompt.put", Input: []byte(`{"text":"new prompt"}`), ExpectedVersion: &cfg.Version, IdempotencyKey: "edit-prompt"}, nil); err != nil {
		t.Fatal(err)
	}
	if pinned.Epoch == r.View().Epoch {
		t.Fatal("expected configuration change")
	}
	check()
}

func TestResetPreservesSiblingWindow(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cfg, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := routing.Target{Provider: routing.Provider{ID: "p", BaseURL: "https://example.com/v1", SecretRef: "env:KEY"}, Model: routing.Model{ID: "a", ProviderID: "p", UpstreamName: "a", Description: "text", Location: "cloud", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 256000}}}
	cfg.Models = []routing.Model{target.Model}
	cfg.Providers = []routing.Provider{target.Provider}
	key := routing.CalibrationKey(target, routing.ContextEstimatorVersion)
	book := cal.NewBook(256000, cal.Base)
	now := time.Now()
	leaf := cal.Leaf(210000, true, []string{"tool_calls"})
	tools := cal.Scope{Profile: "tools"}
	add := func(b *cal.Book, i int) {
		id := strconv.Itoa(i)
		b.Add(now, cal.Observation{Query: id, Turn: id, Leaf: leaf, Measurement: cal.Measurement{Input: 210000, Actual: 240000, Reserve: 4000}})
	}
	for i := range 990 {
		add(book, i)
	}
	book.Leaves[leaf.Key()].Pairs[1] = cal.Pair{LastFreeze: 990}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = save(ctx, tx, cfg); err != nil {
		t.Fatal(err)
	}
	if err = persistBook(ctx, tx, key, book, now); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	s.StartCalibration(true)
	reset := management.Call{CapabilityID: "calibration.reset", Input: []byte(`{"model_id":"a","profile":"text"}`), ExpectedVersion: &cfg.Version, IdempotencyKey: "reset-text"}
	if _, err = s.Apply(ctx, "settings", reset, nil); err != nil {
		t.Fatal(err)
	}
	s.StopCalibration()
	restored := s.StartCalibration(true).View().Data[key]
	defer s.StopCalibration()
	if restored == nil {
		t.Fatal("missing restored book")
	}
	if n := restored.Nodes[tools.Key()]; n.Count != 990 || len(n.Order) != cal.Window {
		t.Fatal(n.Count, len(n.Order))
	}
	next := restored.Clone()
	for i := 990; i < 1010; i++ {
		add(next, i)
	}
	if pair := next.Leaves[leaf.Key()].Pairs[1]; pair.LastFreeze != 1010 {
		t.Fatalf("next validation delayed: %+v", pair)
	}
}

func TestResetExpiryAcrossRestart(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1800000000, 0)
	current := t0
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path, func() time.Time { return current })
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := routing.Target{
		Provider: routing.Provider{ID: "p", BaseURL: "https://example.com/v1", SecretRef: "env:KEY"},
		Model:    routing.Model{ID: "a", ProviderID: "p", UpstreamName: "a", Description: "text", Location: "cloud", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: 256000}},
	}
	cfg.Models = []routing.Model{target.Model}
	cfg.Providers = []routing.Provider{target.Provider}
	key := routing.CalibrationKey(target, routing.ContextEstimatorVersion)
	book := cal.NewBook(256000, cal.Base)
	textLeaf := cal.Scope{Profile: "text", Bucket: "long"}
	toolsLeaf := cal.Scope{Profile: "tools", Bucket: "long"}
	book.Add(t0, cal.Observation{Query: "A", Turn: "t1", Leaf: textLeaf, Measurement: cal.Measurement{Input: 100000, Actual: 110000, Reserve: 4000}})
	book.Add(t0.Add(time.Hour), cal.Observation{Query: "B", Turn: "t1", Leaf: toolsLeaf, Measurement: cal.Measurement{Input: 100000, Actual: 120000, Reserve: 4000}})
	book.Add(t0.Add(24*time.Hour), cal.Observation{Query: "A", Turn: "t2", Leaf: toolsLeaf, Measurement: cal.Measurement{Input: 100000, Actual: 130000, Reserve: 4000}})

	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = save(ctx, tx, cfg); err != nil {
		t.Fatal(err)
	}
	if err = persistBook(ctx, tx, key, book, t0.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	current = t0.Add(25 * time.Hour)
	s.StartCalibration(true)
	reset := management.Call{CapabilityID: "calibration.reset", Input: []byte(`{"model_id":"a","profile":"text"}`), ExpectedVersion: &cfg.Version, IdempotencyKey: "reset-text-expiry"}
	if _, err = s.Apply(ctx, "settings", reset, nil); err != nil {
		t.Fatal(err)
	}
	s.StopCalibration()
	s.Close()

	// Restart at 30 days + 2 hours: B must expire from model level while A remains.
	current = t0.Add(cal.Lifetime + 2*time.Hour)
	s, err = Open(path, func() time.Time { return current })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rt := s.StartCalibration(true)
	defer s.StopCalibration()
	restored := rt.View().Data[key]
	if restored == nil {
		t.Fatal("missing restored book")
	}
	if got := restored.Ratios(cal.Scope{}); len(got) != 1 {
		t.Fatalf("model-level votes=%d (%v), want 1", len(got), got)
	}
	if _, ok := restored.Nodes[cal.Scope{}.Key()].Queries["A"]; !ok {
		t.Fatal("expected query A to survive at model level")
	}
}
