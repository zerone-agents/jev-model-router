package calibration

import (
	"fmt"
	"testing"
	"time"
)

func sample(i int, actual int64) Observation {
	return Observation{Query: fmt.Sprint(i), Turn: fmt.Sprint(i), Leaf: Leaf(210000, true, nil), Measurement: Measurement{Input: 210000, Actual: actual, Reserve: int64(4000 + i%2)}}
}
func TestBookValidation(t *testing.T) {
	b := NewBook(256000, Base)
	now := time.Unix(1800000000, 0)
	for i := range 50 {
		b.Add(now, sample(i, 252000))
	}
	leaf := sample(0, 0).Leaf
	p := b.Active(leaf)
	if p.Factor != 12000 || p.Generation == 0 {
		t.Fatalf("policy %+v", p)
	}
	for i := 50; i < 53; i++ {
		o := sample(i, 290000)
		o.Generation = p.Generation
		b.Add(now, o)
	}
	if b.Active(leaf).Factor != Base {
		t.Fatal("drift did not suspend")
	}
}
func TestBookQueryVote(t *testing.T) {
	b := NewBook(256000, Base)
	now := time.Unix(1800000000, 0)
	for i := range 1024 {
		o := sample(1, 252000)
		o.Turn = fmt.Sprint(i)
		b.Add(now, o)
		b.Add(now, o)
	}
	if got := b.Ratios(Scope{}); len(got) != 1 || got[0] != 1.2 {
		t.Fatal(got)
	}
	o := sample(1, 250000)
	o.Turn = "extra"
	b.Add(now, o)
	if len(b.Ratios(Scope{})) != 0 {
		t.Fatal("truncated query used")
	}
}
func TestBookStrict(t *testing.T) {
	b := NewBook(256000, 13000)
	now := time.Unix(1800000000, 0)
	for i := range 120 {
		o := sample(i, 252000)
		o.Input = 252000
		if i >= 60 {
			o.Actual = 252000
			o.Input = 240000
		}
		b.Add(now, o)
		if i < 119 && b.Active(o.Leaf).Generation != 0 {
			t.Fatal("premature", i)
		}
	}
	p := b.Active(sample(0, 0).Leaf)
	if p.Factor != 10500 || p.Level != 3 {
		t.Fatal(p)
	}
}

func TestCrossBucketLearningAndExpiry(t *testing.T) {
	b := NewBook(256000, Base)
	now := time.Unix(1800000000, 0)
	for i := range 30 {
		b.Add(now, sample(i, 252000))
	}
	short := sample(31, 4800)
	short.Leaf = Leaf(4000, true, nil)
	short.Input = 4000
	b.Add(now, short)
	turn := sample(1, 252000)
	turn.Turn = "late"
	b.Add(now, turn)
	for i := 32; i < 51; i++ {
		b.Add(now, sample(i, 252000))
	}
	long := turn.Leaf
	if b.Active(long).Generation != 0 {
		t.Fatal("learning Query validated itself")
	}
	b.Add(now, sample(51, 252000))
	if b.Active(long).Factor != 12000 || b.Active(short.Leaf).Generation != 0 {
		t.Fatal("independent publication")
	}
	b.Expire(now.Add(Lifetime))
	if b.Active(long).Generation != 0 || len(b.Ratios(Scope{})) != 0 {
		t.Fatal("expired")
	}
}
func TestRejectionAndStrictBoundary(t *testing.T) {
	now := time.Unix(1800000000, 0)
	ref := Reference{Incumbent: 13000, Manual: 13000}
	e := NewEvaluation(now, 10500, ref)
	for i := range 60 {
		e.Observe(fmt.Sprint(i), Measurement{Input: 240000, Actual: 252000, Reserve: int64(4000 + i%2)}, 256000)
		if i < 59 && e.Result(now, ref) != "validating" {
			t.Fatal(i)
		}
	}
	if e.Result(now, ref) != "passed" {
		t.Fatal(e.Metrics())
	}
	e.Observe("missing", Measurement{Input: 220000, Reserve: 8000, Overflow: true}, 256000)
	if e.Result(now, ref) != "rejected" || e.Metrics().Queries != 60 {
		t.Fatal("unmeasured overflow")
	}
}

func TestShadowUsesOnlyFrozenSuccessfulReserves(t *testing.T) {
	b := NewBook(256000, Base)
	now := time.Unix(1800000000, 0)
	for i := range 120 {
		o := sample(i, 252000)
		o.Reserve = 32
		if i < 30 {
			o.Input = 200000
			o.Actual = 240000
			o.Reserve = 8192
			o.ExplicitReserve = true
		}
		b.Add(now, o)
	}
	p := b.Active(sample(0, 0).Leaf)
	if p.Factor != 12000 || p.Metrics.SimulatedOvers < 10 {
		t.Fatal(p)
	}
}

func TestUpwardFactorDrift(t *testing.T) {
	b := NewBook(256000, Base)
	now := time.Unix(1800000000, 0)
	for i := range 50 {
		b.Add(now, sample(i, 252000))
	}
	p := b.Active(sample(0, 0).Leaf)
	for i := range 20 {
		o := sample(100+i, 178500)
		o.Generation = p.Generation
		b.Add(now, o)
	}
	if b.Active(sample(0, 0).Leaf).Generation != 0 {
		t.Fatal("retained factor after sustained overestimation worse than base")
	}
}

func TestResetRetainsIncompleteQueries(t *testing.T) {
	b := NewBook(256000, Base)
	now := time.Now()
	o := sample(0, 240000)
	o.Leaf.Profile = "tools"
	short := o
	short.Leaf.Bucket = "short"
	short.Input, short.Actual = 2000, 2200
	b.Add(now, short)
	for i := range MaxTurns + 1 {
		o.Turn = fmt.Sprintf("long-%d", i)
		b.Add(now, o)
	}
	for i := 1; i <= 29; i++ {
		o = sample(i, 240000)
		o.Leaf.Profile = "tools"
		b.Add(now, o)
	}
	b.Reset(Scope{Profile: "text"})
	for _, s := range []Scope{{}, {Profile: "tools"}} {
		if len(b.Ratios(s)) != 29 || !b.Nodes[s.Key()].Queries["0"].Incomplete {
			t.Errorf("%v restored incomplete query", s)
		}
	}
}
