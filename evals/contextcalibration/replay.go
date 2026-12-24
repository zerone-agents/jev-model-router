package main

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
)

type point struct {
	input, actual, reserve, limit int64
	scope                         cal.Scope
	visible                       bool
}
type replayQuery struct {
	key   string
	turns []point
}
type scores struct {
	Queries, Fitting, Overflow, FalseAdmissions, FalseExclusions, Under, Severe, Adjusted int
	MAPE, P95                                                                             float64
}

func score(qs []replayQuery, predict func(replayQuery, point) int64) scores {
	r := scores{Queries: len(qs)}
	errors := make([]float64, 0, len(qs))
	for _, q := range qs {
		var sum float64
		var fit, over, admit, exclude, low, severe, adjusted bool
		for _, p := range q.turns {
			f := predict(q, p)
			adjusted = adjusted || f != cal.Base
			est := cal.Total(p.input, f, 0)
			ok := cal.Total(p.actual, cal.Base, p.reserve) <= p.limit
			accepted := cal.Total(p.input, f, p.reserve) <= p.limit
			delta := float64(p.actual-est) / float64(p.actual)
			sum += math.Abs(delta)
			fit = fit || ok
			over = over || !ok
			admit = admit || (!ok && accepted)
			exclude = exclude || (ok && !accepted)
			low = low || delta > 0
			severe = severe || delta > .10
		}
		if fit {
			r.Fitting++
		}
		if over {
			r.Overflow++
		}
		if admit {
			r.FalseAdmissions++
		}
		if exclude {
			r.FalseExclusions++
		}
		if low {
			r.Under++
		}
		if severe {
			r.Severe++
		}
		if adjusted {
			r.Adjusted++
		}
		err := sum / float64(len(q.turns))
		errors = append(errors, err)
		r.MAPE += err
	}
	if r.Queries > 0 {
		r.MAPE /= float64(r.Queries)
	}
	r.P95 = cal.Percentile(errors, 95)
	return r
}
func simulate(regime string, count int) []replayQuery {
	g := rand.New(rand.NewPCG(40, 1))
	qs := make([]replayQuery, count)
	for i := range qs {
		q := replayQuery{key: strconv.Itoa(i)}
		tools := g.IntN(2) == 1
		input := int64(180000 + g.IntN(125000))
		if i%5 == 0 {
			input = int64(1200 + g.IntN(120000))
		}
		for range 1 + g.IntN(4) {
			input += int64(g.IntN(1024))
			scope := cal.Leaf(input, true, nil)
			if tools {
				scope.Profile = "tools"
			}
			ratio := 1.0
			switch regime {
			case "accurate":
			case "high":
				ratio = 1.2
			case "low":
				ratio = .75
			case "variable":
				ratio = .9 + g.Float64()*.4
			case "drift":
				ratio = 1.2
				if i >= count/2 {
					ratio = .85
				}
			case "profile":
				ratio = 1.25
				if tools {
					ratio = .9
				}
			case "length":
				ratio = 1.15
				if input < 65536 {
					ratio = .85
				}
			case "outliers":
				if g.IntN(100) == 0 {
					ratio = 3
				}
			default:
				panic("unknown regime")
			}
			actual := int64(math.Ceil(float64(input) * ratio))
			q.turns = append(q.turns, point{input: input, actual: actual, limit: 256000, reserve: 8000, scope: scope, visible: i%10 == 0 || (input <= 248000 && i%3 != 0)})
		}
		qs[i] = q
	}
	return qs
}
func statistic(values []float64, algo string) float64 {
	switch algo {
	case "mean":
		var sum float64
		for _, x := range values {
			sum += x
		}
		return sum / float64(len(values))
	case "ewma":
		avg := values[0]
		for _, x := range values[1:] {
			avg = avg*.85 + x*.15
		}
		return avg
	case "p90":
		return cal.Percentile(values, 90)
	default:
		return cal.Percentile(values, 95)
	}
}

type trial struct {
	SimulatedVotesAtActivation    int
	Regime, Visibility, Algorithm string
	Hierarchy                     bool
	Scores                        scores
	FirstAdjustment               int
	PostDriftLag                  *int
}

func replay(qs []replayQuery, regime, algo string, hierarchy, selected bool) trial {
	r := trial{Regime: regime, Visibility: "all", Hierarchy: hierarchy, Algorithm: algo}
	if selected {
		r.Visibility = "selected"
	}
	history := map[cal.Scope][]float64{}
	factors := map[cal.Scope]int64{}
	book := cal.NewBook(256000, cal.Base)
	var prev string
	var votes map[cal.Scope][]float64
	index := 0
	r.Scores = score(qs, func(q replayQuery, p point) int64 {
		if q.key != prev {
			for s, ratios := range votes {
				a := append(history[s], cal.Percentile(ratios, 95))
				history[s] = a[max(0, len(a)-cal.Window):]
			}
			votes = map[cal.Scope][]float64{}
			if index%20 == 0 && algo != "base" && algo != "gated" {
				for s, a := range history {
					if len(a) < 30 {
						continue
					}
					f := cal.Propose(statistic(a, algo), cal.Reference{Incumbent: cal.Base, Manual: cal.Base})
					if f < cal.Base && (!s.Valid() || len(a) < 60) {
						continue
					}
					factors[s] = f
				}
			}
			prev = q.key
			index++
		}
		f := cal.Base
		path := p.scope.Path()
		for i, s := range path {
			if v := factors[s]; v > 0 && (hierarchy || i == 2) {
				f = v
			}
		}
		visible := !selected || p.visible
		if algo == "gated" {
			policy := book.Active(p.scope)
			f = policy.Factor
			if visible {
				m := cal.Measurement{ExplicitReserve: true, Input: p.input, Actual: p.actual, Reserve: p.reserve}
				if selected && p.actual+p.reserve > p.limit {
					m.Actual = 0
					m.Overflow = true
				}
				book.Add(time.Unix(int64(index), 0), cal.Observation{Query: q.key, Turn: fmt.Sprint(book.Seq + 1), Leaf: p.scope, Generation: policy.Generation, Explicit: (index-1)%10 == 0, Measurement: m})
				if active := book.Active(p.scope); active.Generation != policy.Generation {
					r.SimulatedVotesAtActivation += active.Metrics.SimulatedOvers
				}
			}
		} else if visible && (!selected || p.actual+p.reserve <= p.limit) {
			for _, s := range path {
				votes[s] = append(votes[s], float64(p.actual)/float64(p.input))
			}
		}
		if f != cal.Base && r.FirstAdjustment == 0 {
			r.FirstAdjustment = index
		}
		if regime == "drift" && index > len(qs)/2 && f < cal.Base && r.PostDriftLag == nil {
			lag := index - len(qs)/2
			r.PostDriftLag = &lag
		}
		return f
	})
	return r
}
func runReplay() error {
	enc := json.NewEncoder(os.Stdout)
	for _, regime := range []string{"accurate", "high", "low", "variable", "drift", "profile", "length", "outliers"} {
		qs := simulate(regime, 10000)
		for _, selected := range []bool{false, true} {
			for _, algo := range []string{"base", "mean", "ewma", "p90", "p95", "gated"} {
				for _, hierarchy := range []bool{false, true} {
					if algo == "base" && hierarchy || algo == "gated" && !hierarchy {
						continue
					}
					if err := enc.Encode(replay(qs, regime, algo, hierarchy, selected)); err != nil {
						return err
					}
				}
			}
		}
		for i := range qs {
			if i%5 != 0 {
				continue
			}
			for j, p := range qs[i].turns {
				qs[i].turns[j].reserve = 64000
				qs[i].turns[j].visible = i%10 == 0 || (p.input <= 192000 && i%3 != 0)
			}
		}
		for _, a := range []string{"base", "gated"} {
			r := replay(qs, regime, a, a == "gated", true)
			r.Visibility = "selected_variable_reserve"
			if err := enc.Encode(r); err != nil {
				return err
			}
		}

	}
	return nil
}
