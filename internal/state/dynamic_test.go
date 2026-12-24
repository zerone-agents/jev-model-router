package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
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
