package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
)

// Keep only synthetic measurements for review. Never copy request IDs or origins.
type observation struct {
	ID                       int
	Estimated, Input, Output int64
}
type evidence struct {
	Model, Protocol  string
	Limit, MaxOutput int64
	Rows             []observation
}
type comparison struct {
	Algorithm string
	Factor    int64
	Scores    scores
	Result    string
}
type assessment struct {
	Scope                                       string
	Development                                 int
	Ranking                                     []comparison
	Applied                                     int64
	Baseline, Effective                         scores
	Admission95, Exclusion95, Under95, Severe95 *[2]float64
}

func interval(n, d int) *[2]float64 {
	if d == 0 {
		return nil
	}
	const z = 1.95996398454
	x := float64(d)
	p := float64(n) / x
	center := (p + z*z/(2*x)) / (1 + z*z/x)
	width := z * math.Sqrt(p*(1-p)/x+z*z/(4*x*x)) / (1 + z*z/x)
	return &[2]float64{max(0, center-width), min(1, center+width)}
}

func (a evidence) group(o observation) cal.Scope {
	s := cal.Leaf(o.Estimated, true, nil)
	if fixtureFor(o.ID, a.Limit).Tools {
		s.Profile = "tools"
	}
	return s
}
func (a evidence) cases(rows []observation, scope cal.Scope) []replayQuery {
	var qs []replayQuery
	for _, o := range rows {
		s := a.group(o)
		if !scope.Contains(s) {
			continue
		}
		reserve := int64(32)
		if fixtureFor(o.ID, a.Limit).Priority && o.ID%2 == 1 {
			reserve = a.MaxOutput
		}
		qs = append(qs, replayQuery{key: strconv.Itoa(o.ID), turns: []point{{input: o.Estimated, actual: o.Input, reserve: reserve, limit: a.Limit, scope: s}}})
	}
	return qs
}
func fixed(f int64) func(replayQuery, point) int64 {
	return func(replayQuery, point) int64 { return f }
}
func compare(x, y comparison) int {
	a, b := x.Scores, y.Scores
	if a.FalseAdmissions != b.FalseAdmissions {
		return a.FalseAdmissions - b.FalseAdmissions
	}
	if a.FalseExclusions != b.FalseExclusions {
		return a.FalseExclusions - b.FalseExclusions
	}
	if a.MAPE < b.MAPE {
		return -1
	}
	if a.MAPE > b.MAPE {
		return 1
	}
	return 0
}
func (a evidence) freeze() []assessment {
	var out []assessment
	for _, p := range []string{"text", "tools"} {
		for _, b := range []string{"short", "medium", "long", "extra_long"} {
			s := cal.Scope{Profile: p, Bucket: b}
			dev := a.cases(a.Rows[:256], s)
			val := a.cases(a.Rows[256:384], s)
			d := assessment{Scope: s.Key(), Development: len(dev), Applied: cal.Base}
			var values []float64
			for _, q := range dev {
				v := q.turns[0]
				values = append(values, float64(v.actual)/float64(v.input))
			}
			values = values[max(0, len(values)-cal.Window):]
			for _, algo := range []string{"base", "p95", "mean", "ewma", "p90"} {
				f := cal.Base
				ref := cal.Reference{Incumbent: cal.Base, Manual: cal.Base}
				if algo != "base" && len(values) > 0 {
					f = cal.Propose(statistic(values, algo), ref)
				}
				c := comparison{Algorithm: algo, Factor: f, Scores: score(val, fixed(f)), Result: "insufficient_evidence"}
				if algo == "base" {
					c.Result = "control"
				} else if len(values) >= 30 && (!ref.Strict(f) || len(values) >= 60) {
					now := time.Unix(0, 0)
					e := cal.NewEvaluation(now, f, ref)
					for _, q := range val {
						v := q.turns[0]
						e.Observe(q.key, cal.Measurement{Input: v.input, Actual: v.actual, Reserve: v.reserve}, v.limit)
					}
					c.Result = e.Result(now, ref)
				}
				d.Ranking = append(d.Ranking, c)
			}
			slices.SortStableFunc(d.Ranking, compare)
			// Only the preregistered production policy is eligible, and only when
			// independently gated and tied with or better than the leading alternative.
			for _, c := range d.Ranking {
				if c.Algorithm == "p95" && c.Result == "passed" && compare(c, d.Ranking[0]) == 0 && math.Abs(float64(c.Factor-cal.Base)) >= 200 {
					d.Applied = c.Factor
				}
			}
			out = append(out, d)
		}
	}
	return out
}
func digest(a evidence, plan []assessment) string {
	a.Rows = a.Rows[:384]
	raw, _ := json.Marshal([]any{"reserve-alternating-32-max-v1", a, plan})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func (a evidence) report(plan []assessment) []assessment {
	factors := map[string]int64{}
	for _, s := range plan {
		factors[s.Scope] = s.Applied
	}
	pick := func(_ replayQuery, p point) int64 { return factors[p.scope.Key()] }
	out := slices.Clone(plan)
	out = append(out, assessment{Scope: "overall"}, assessment{Scope: "priority"})
	for i := range out {
		d := &out[i]
		var qs []replayQuery
		for _, q := range a.cases(a.Rows[384:], cal.Scope{}) {
			if d.Scope == "overall" || d.Scope == q.turns[0].scope.Key() || d.Scope == "priority" && len(qs) < 64 {
				qs = append(qs, q)
			}
		}
		d.Baseline = score(qs, fixed(cal.Base))
		d.Effective = score(qs, pick)
		m := d.Effective
		d.Admission95 = interval(m.FalseAdmissions, m.Overflow)
		d.Exclusion95 = interval(m.FalseExclusions, m.Fitting)
		d.Under95 = interval(m.Under, m.Queries)
		d.Severe95 = interval(m.Severe, m.Queries)
	}
	return out
}

func acceptCommand(args []string) error {
	if len(args) != 2 || args[0] != "freeze" && args[0] != "accept" && args[0] != "reproduce" {
		return errors.New("use freeze DIR, accept DIR or reproduce FILE")
	}
	var a evidence
	end := 512
	if args[0] == "freeze" {
		end = 384
	}
	dir := args[1]
	if args[0] == "reproduce" {
		raw, e := os.ReadFile(dir)
		if e != nil || json.Unmarshal(raw, &a) != nil || len(a.Rows) != end {
			return errors.New("invalid evidence")
		}
	} else {
		raw, e := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if e != nil || json.Unmarshal(raw, &a) != nil || len(a.Rows) != 0 {
			return errors.New("invalid manifest")
		}
		for id := range end {
			if id == 384 {
				if err := pinExisting(filepath.Join(dir, "freeze.json"), digest(a, a.freeze())); err != nil {
					return err
				}
			}
			var v batchResult
			raw, e = os.ReadFile(filepath.Join(dir, fmt.Sprintf("%03d.json", id)))
			if e != nil || json.Unmarshal(raw, &v) != nil || v.ID != id || !v.Verified || v.Status != 200 {
				return fmt.Errorf("missing verified input at %d", id)
			}
			a.Rows = append(a.Rows, observation{id, v.Estimated, v.Input, v.Output})
		}
	}
	if a.Limit < 8192 || a.MaxOutput < 32 || a.MaxOutput > a.Limit {
		return errors.New("invalid limits")
	}
	for id, v := range a.Rows {
		if v.ID != id || v.Estimated < 1024 || v.Input < 1 || v.Input > a.Limit || v.Output < 0 || v.Output > 32 {
			return fmt.Errorf("invalid measurement %d", id)
		}
	}
	plan := a.freeze()
	h := digest(a, plan)
	if end == 384 {
		if err := pinFile(filepath.Join(dir, "freeze.json"), h); err != nil {
			return err
		}
		fmt.Println(h)
		return nil
	}
	if args[0] == "accept" {
		if err := pinFile(filepath.Join(dir, "numeric.json"), a); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"digest": h, "groups": a.report(plan)})
}
func pinExisting(path, want string) error {
	raw, err := os.ReadFile(path)
	var got string
	if err != nil || json.Unmarshal(raw, &got) != nil || want != got {
		return errors.New("missing or inconsistent policy freeze")
	}
	return nil
}
