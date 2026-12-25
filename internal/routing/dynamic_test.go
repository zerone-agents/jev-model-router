package routing

import (
	"context"
	"fmt"
	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"
)

func TestDynamicRelativeAdmission(t *testing.T) {
	s, _ := calibratedFixture()
	target := Target{Model: s.Models[0], Provider: s.Providers[0]}
	target.Model.ContextCalibration.FactorBPS = 13000
	e := ContextEstimate{Method: ContextEstimatorVersion, InputTokens: 220000, OutputReserve: 8000, TotalTokens: 228000, CoverageKnown: true}
	key := CalibrationKey(target, e.Method)
	leaf := cal.Leaf(e.InputTokens, true, nil)
	b := cal.NewBook(256000, 13000)
	b.Leaves[leaf.Key()] = &cal.Destination{Leaf: leaf, Winner: cal.Policy{Generation: 1, Factor: 10500, Level: 3, Reference: cal.Reference{Incumbent: 13000, Manual: 13000}, Deadline: time.Now().Add(time.Hour)}}
	rt := cal.NewRuntime(true, map[cal.Key]*cal.Book{key: b}, true)
	view := rt.View()
	p := Planner{Calibration: rt}
	check := p.screen(view, target, e, false)
	if check.TotalTokens != 239000 || check.Outcome != "admitted" || check.Source != "dynamic" {
		t.Fatal(check)
	}
	if v := p.screen(view, target, e, true); v.TotalTokens != 228000 || v.Source != "exact" {
		t.Fatal(v)
	}
	if v := p.screen(nil, target, e, false); v.TotalTokens != 294000 || v.Source != "manual" {
		t.Fatal(v)
	}
	rt.Submit(cal.Feedback{Key: key, Epoch: view.Epoch, Limit: 256000, Observation: cal.Observation{Leaf: leaf, Generation: 1, Measurement: cal.Measurement{Input: 220000, Reserve: 8000, Overflow: true}}})
	if v := p.screen(view, target, e, false); v.TotalTokens != 294000 {
		t.Fatal(v)
	}

}

func TestCalibrationLookupLatency(t *testing.T) {
	if os.Getenv("JEV_CALIBRATION_BENCH") != "1" {
		t.Skip("latency sample")
	}
	now := time.Now()
	const count = 10000
	s, _ := calibratedFixture()
	e := ContextEstimate{Method: ContextEstimatorVersion, InputTokens: 220000, OutputReserve: 8000, CoverageKnown: true}
	leaf := cal.Leaf(e.InputTokens, true, nil)
	for _, mode := range []string{"cold", "warm", "mixed", "publishing"} {
		targets := make([]Target, 40)
		data := map[cal.Key]*cal.Book{}
		for i := range targets {
			v := Target{Model: s.Models[0], Provider: s.Providers[0]}
			v.Model.ID = fmt.Sprint("model-", i)
			v.Model.ContextCalibration = nil
			targets[i] = v
			if mode == "cold" || mode == "mixed" && i%2 == 0 {
				continue
			}
			b := cal.NewBook(v.Model.Capabilities.ContextLimit, cal.Base)
			b.Leaves[leaf.Key()] = &cal.Destination{Leaf: leaf, Winner: cal.Policy{Level: 3, Generation: 1, Factor: 11000, Deadline: now.Add(time.Hour)}}
			data[CalibrationKey(v, e.Method)] = b
		}
		r := cal.NewRuntime(true, data, true)
		p := Planner{Calibration: r}
		done := make(chan struct{})
		if mode == "publishing" {
			go func() {
				for i := uint64(2); ; i++ {
					select {
					case <-done:
						return
					default:
					}
					v := data
					if i%2 == 0 {
						v = nil
					}
					r.Publish(&cal.Snapshot{Epoch: i, Data: v}, now)
					runtime.Gosched()
				}
			}()
		}
		times := make([]time.Duration, count)
		var applied int
		for i := range times {
			start := time.Now()
			view := r.View()
			for _, target := range targets {
				if p.screen(view, target, e, false).Source == "dynamic" {
					applied++
				}
			}
			times[i] = time.Since(start)
		}
		close(done)
		slices.Sort(times)
		if mode == "warm" && applied != 40*count {
			t.Fatal("missed active leaf", applied)
		}
		t.Logf("%s n=%d applied=%d p95=%s", mode, count, applied, times[9499])
	}
}

func TestDynamicPlannerExactBoundaries(t *testing.T) {
	s, r := calibratedFixture()
	s.Models = s.Models[:1]
	s.Models[0].ContextCalibration = nil
	for _, n := range []int64{244000, 248000, 248001, 260000} {
		calls := 0
		p := counterPlanner(&calls)
		p.Calibration = cal.NewRuntime(true, nil, true)
		prepared := func(Target) (ContextEstimate, bool, error) {
			return ContextEstimate{InputTokens: n, TotalTokens: n + 8000, OutputReserve: 8000, Method: ContextEstimatorVersion, CoverageKnown: true}, n != 244000, nil
		}
		got, err := p.PlanPreparedWithEstimate(context.Background(), s, r, func(Target) error { return nil }, prepared)
		if (err == nil) != (n <= 248000) || calls != 0 || len(got.CapacityChecks) != 1 || got.CapacityChecks[0].TotalTokens != n+8000 {
			t.Fatalf("boundary %d: %v %+v", n, err, got.CapacityChecks)
		}
	}
}
