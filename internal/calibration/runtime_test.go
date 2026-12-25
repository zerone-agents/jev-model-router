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

func TestPolicyReplacementKeepsPinnedAdmission(t *testing.T) {
	now := time.Now()
	k := Key{Model: "a"}
	leaf := Leaf(220000, true, nil)
	b := NewBook(256000, Base)
	b.Leaves[leaf.Key()] = &Destination{Leaf: leaf, Winner: Policy{Level: 3, Generation: 1, Deadline: now.Add(time.Hour), Factor: 12000, Reference: Reference{Incumbent: Base, Manual: Base}}}
	r := NewRuntime(true, map[Key]*Book{k: b}, true)
	pinned := r.View()
	next := b.Clone()
	next.Leaves[leaf.Key()].Winner.Generation = 2
	next.Leaves[leaf.Key()].Winner.Factor = 14000
	r.Publish(&Snapshot{Epoch: 1, Data: map[Key]*Book{k: next}}, now)
	if got := r.Lookup(pinned, k, leaf, now); got.Factor != 12000 || Total(220000, got.Factor, 8000) != 272000 {
		t.Fatalf("replacement lost old policy: %+v", got)
	}
	if r.Lookup(r.View(), k, leaf, now).Factor != 14000 {
		t.Fatal("new request missed replacement")
	}
	suspended := next.Clone()
	suspended.Leaves[leaf.Key()].suspend()
	r.Publish(&Snapshot{Epoch: 1, Data: map[Key]*Book{k: suspended}}, now)
	if r.Lookup(pinned, k, leaf, now).Generation != 0 {
		t.Fatal("suspended policy revived")
	}
}
func TestManualChangeRechecksRelaxation(t *testing.T) {
	b := NewBook(256000, Base)
	s := Leaf(220000, true, nil)
	d := &Destination{Leaf: s, Winner: Policy{Level: 2, Generation: 1, Factor: 12000, Reference: Reference{Incumbent: Base, Manual: Base}}}
	d.Pairs[2].Evaluation = NewEvaluation(time.Now(), 14000, d.Winner.Reference)
	b.Leaves[s.Key()] = d
	b.Revalidate(256000, 11000)
	if b.Active(s).Factor != 12000 || d.Pairs[2].Evaluation != nil {
		t.Fatal("lost safe winner or kept stale challenger")
	}
	b.Revalidate(256000, 13000)
	if b.Active(s).Generation != 0 {
		t.Fatal("new relaxation retained")
	}
}

func TestPinnedAdmissionEpochAndEmergency(t *testing.T) {
	for _, order := range []string{"before", "during", "after"} {
		t.Run(order, func(t *testing.T) {
			now := time.Now()
			k := Key{Model: "a"}
			leaf := Leaf(220000, true, nil)
			b := NewBook(256000, 13000)
			b.Leaves[leaf.Key()] = &Destination{Leaf: leaf, Winner: Policy{Generation: 1, Level: 3, Deadline: now.Add(time.Hour), Factor: 10500, Reference: Reference{Manual: 13000, Incumbent: 13000}}}
			r := NewRuntime(true, map[Key]*Book{k: b}, true)
			pinned := r.View()
			r.Publish(&Snapshot{Epoch: 2, Data: pinned.Data}, now)
			if r.Lookup(pinned, k, leaf, now).Generation != 1 {
				t.Error("unrelated edit unpinned the request")
			}
			f := Feedback{Key: k, Epoch: 1, Limit: b.Limit, Observation: Observation{Leaf: leaf, Generation: 1, Measurement: Measurement{Input: 220000, Reserve: 8000, Overflow: true}}}
			f.Pin(pinned)
			newer := b.Clone()
			newer.Leaves[leaf.Key()].Winner = Policy{Generation: 2, Level: 3, Deadline: now.Add(time.Hour), Factor: 14000}
			next := &Snapshot{Epoch: 2, Data: map[Key]*Book{k: newer}}
			if order == "before" {
				r.Submit(f)
			}
			r.ApplyFences(next)
			if order == "during" {
				r.Submit(f)
			}
			r.Publish(next, now)
			if order == "after" {
				r.Submit(f)
			}
			if r.Lookup(pinned, k, leaf, now).Generation != 0 || r.Lookup(next, k, leaf, now).Generation != 2 {
				t.Fatal("overflow did not revoke G1 alone")
			}
			if len(r.Drain()) != 0 {
				t.Fatal("stale feedback trained")
			}
		})
	}
}
