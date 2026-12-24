package calibration

import (
	"testing"
	"time"
)

func TestSaturatedEmergencyFenceSurvivesEdit(t *testing.T) {
	now := time.Now()
	k := Key{Model: "m"}
	leaf := Leaf(220000, true, nil)
	b := NewBook(256000, 13000)
	b.Leaves[leaf.Key()] = &Destination{Leaf: leaf, Winner: Policy{Generation: 3, Level: 3, Deadline: now.Add(time.Hour), Factor: 10500, Reference: Reference{Manual: 13000, Incumbent: 13000}}}
	r := NewRuntime(true, map[Key]*Book{k: b}, true)
	f := Feedback{Key: k, Epoch: 1, Limit: b.Limit, Observation: Observation{Leaf: leaf, Generation: 3, Measurement: Measurement{Input: 220000, Reserve: 8000, Overflow: true}}}
	f.Fallback = true
	for range 1024 {
		r.Submit(f)
	}
	if r.Lookup(r.View(), k, leaf, now).Generation == 0 {
		t.Fatal("fallback fenced")
	}
	next := &Snapshot{Epoch: 2, Data: map[Key]*Book{k: b}}
	r.ApplyFences(next)
	f.Fallback = false
	r.Submit(f)
	if r.Lookup(r.View(), k, leaf, now).Generation != 0 || r.drops.Load() != 1 {
		t.Fatal("saturated fence")
	}
	r.Publish(next, now)
	if r.Lookup(next, k, leaf, now).Generation != 0 {
		t.Fatal("settings edit resurrected suspended policy")
	}
	r.ApplyFences(next)
	if next.Data[k].Active(leaf).Generation != 0 {
		t.Fatal("missing durable suspension")
	}
}
func TestDisabledLookup(t *testing.T) {
	r := NewRuntime(false, nil, true)
	if r.Lookup(r.State(), Key{}, Leaf(220000, true, nil), time.Now()).Generation != 0 {
		t.Fatal("disabled")
	}
}
