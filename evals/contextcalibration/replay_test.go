package main

import (
	"reflect"
	"testing"
)

func TestReplayGolden(t *testing.T) {
	x := []replayQuery{{key: "x", turns: []point{{input: 92, actual: 96, reserve: 4, limit: 100}, {input: 94, actual: 97, reserve: 4, limit: 100}}}, {key: "y", turns: []point{{input: 99, actual: 94, reserve: 2, limit: 100}}}}
	s := score(x, func(replayQuery, point) int64 { return 10000 })
	if s.Queries != 2 || s.FalseAdmissions != 1 || s.FalseExclusions != 1 || s.Under != 1 || s.Fitting != 2 || s.Overflow != 1 {
		t.Fatal(s)
	}
	a := simulate("drift", 1000)
	if !reflect.DeepEqual(a, simulate("drift", 1000)) {
		t.Fatal("non-deterministic")
	}
}
