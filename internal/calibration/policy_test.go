package calibration

import (
	"math"
	"testing"
	"time"
)

func TestRelativeDirection(t *testing.T) {
	for _, manual := range []int64{Base, 13000} {
		ref := Reference{Incumbent: 13000, Manual: manual, Generation: 2}
		f := Propose(1, ref)
		if f != 10500 || !ref.Strict(f) || ref.Allows(f, 2) || !ref.Allows(f, 3) {
			t.Fatal(f, ref)
		}
		if Total(220000, 13000, 8000) != 294000 || Total(220000, f, 8000) != 239000 || !ref.NewAdmission(220000, 8000, 256000, f) {
			t.Fatal("missed relaxation")
		}
	}
	if Propose(.8, Reference{Incumbent: Base, Manual: Base}) != 8400 {
		t.Fatal("uplift")
	}
	if Total(math.MaxInt64, 40000, 8000) != math.MaxInt64 || Total(1, 5000, 0) != 1 || Total(248000, 10000, 8000) != 256000 {
		t.Fatal("unsafe math")
	}
}
func TestLeafGroups(t *testing.T) {
	for n, b := range map[int64]string{1023: "", 1024: "short", 8191: "short", 8192: "medium", 65535: "medium", 65536: "long", 131071: "long", 131072: "extra_long"} {
		if Leaf(n, true, nil).Bucket != b {
			t.Fatal(n)
		}
	}
	if Leaf(5000, true, []string{"tool_calls", "images"}).Valid() || Leaf(5000, false, nil).Valid() || Leaf(5000, true, []string{"tool_results"}).Profile != "tools" {
		t.Fatal("coverage")
	}
}
func TestIndependentDeadlines(t *testing.T) {
	now := time.Unix(1800000000, 0)
	ref := Reference{Incumbent: Base, Manual: Base}
	short, long := NewEvaluation(now, 12000, ref), NewEvaluation(now, 12000, ref)
	for i := range 20 {
		short.Observe(string(rune('a'+i)), Measurement{Input: 4000, Actual: 4800, Reserve: 8000}, 256000)
		long.Observe(string(rune('a'+i)), Measurement{Input: 210000, Actual: 252000, Reserve: int64(4000 + i%2)}, 256000)
	}
	if short.Result(now, ref) != "validating" || long.Result(now, ref) != "passed" {
		t.Fatal(short, long)
	}
	if short.Result(now.Add(30*24*time.Hour), ref) != "insufficient_evidence" {
		t.Fatal("indefinite wait")
	}
	ref.Generation++
	if long.Result(now, ref) != "stale" {
		t.Fatal("stale proposal")
	}
}

func TestSimulatedReserve(t *testing.T) {
	now := time.Unix(1800000000, 0)
	ref := Reference{Incumbent: Base, Manual: Base}
	e := NewEvaluation(now, 12000, ref)
	e.MaxReserve = 8192
	for i := range 60 {
		id := string(rune(100 + i))
		e.Observe(id, Measurement{Input: 210000, Actual: 252000, Reserve: 100}, 256000)
	}
	m := e.Metrics()
	if m.SimulatedOvers == 0 || m.SimulatedOvers != m.NearOvers || m.NearOvers+m.NearFits != 60 || e.Result(now, ref) != "passed" {
		t.Fatal(m)
	}
	e.Observe("tiny", Measurement{Input: 2000, Actual: 2400, Reserve: 1}, 256000)
	if e.Metrics().NearOvers != m.NearOvers {
		t.Fatal("tiny prompt")
	}
}
