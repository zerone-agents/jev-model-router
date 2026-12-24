// Package calibration learns input estimation factors without observing prompt content.
package calibration

import (
	"crypto/sha256"
	"math"
	"slices"
	"time"
)

const (
	Base     int64 = 10000
	Lifetime       = 30 * 24 * time.Hour
	Window         = 200
	MaxTurns       = 1024
)

type Scope struct {
	Profile string `json:"profile,omitempty"`
	Bucket  string `json:"length_bucket,omitempty"`
}

func Leaf(input int64, known bool, uncovered []string) Scope {
	if input < 1024 || !known {
		return Scope{}
	}
	s := Scope{Profile: "text"}
	for _, v := range uncovered {
		switch v {
		case "tool_definitions", "tool_calls", "tool_choice", "tool_results":
			s.Profile = "tools"
		default:
			return Scope{}
		}
	}
	switch {
	case input < 8192:
		s.Bucket = "short"
	case input < 65536:
		s.Bucket = "medium"
	case input < 131072:
		s.Bucket = "long"
	default:
		s.Bucket = "extra_long"
	}
	return s
}
func (s Scope) Valid() bool {
	return (s.Profile == "tools" || s.Profile == "text") && slices.Contains([]string{"short", "medium", "long", "extra_long"}, s.Bucket)
}
func (s Scope) Contains(other Scope) bool {
	return (s.Profile == "" || s.Profile == other.Profile) && (s.Bucket == "" || s.Bucket == other.Bucket)
}
func (s Scope) Path() [3]Scope { return [3]Scope{{}, {Profile: s.Profile}, s} }
func (s Scope) Key() string    { return s.Profile + "/" + s.Bucket }

func Total(input, factor, reserve int64) int64 {
	if factor < 5000 || factor > 40000 || input < 0 || reserve < 0 {
		return math.MaxInt64
	}
	q, r := input/Base, input%Base
	tail := (r*factor + Base - 1) / Base
	if math.MaxInt64-tail < reserve || q > (math.MaxInt64-reserve-tail)/factor {
		return math.MaxInt64
	}
	return q*factor + tail + reserve
}

type Reference struct {
	Incumbent  int64  `json:"incumbent_bps"`
	Manual     int64  `json:"fallback_bps"`
	Generation uint64 `json:"generation"`
}

func (r Reference) ceiling() int64                 { return max(Base, r.Incumbent, r.Manual) }
func (r Reference) Strict(f int64) bool            { return f < r.ceiling() }
func (r Reference) Allows(f int64, level int) bool { return level == 3 || !r.Strict(f) }
func (r Reference) NewAdmission(input, reserve, limit, f int64) bool {
	return Total(input, f, reserve) <= limit && Total(input, r.ceiling(), reserve) > limit
}

// Propose applies the safety margin once. Correct one floating-point rounding
// step at an integral bps boundary before rounding toward higher estimates.
func Propose(ratio float64, r Reference) int64 {
	scaled := ratio * float64(Base)
	if scaled < float64(r.ceiling()) {
		scaled = min(float64(r.ceiling()), scaled*1.05)
	}
	return int64(math.Ceil(math.Nextafter(max(5000, min(40000, scaled)), 0)))
}

func Percentile(values []float64, p int) float64 {
	if len(values) == 0 || p < 1 || p > 100 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[(len(sorted)*p-1)/100]
}

type Measurement struct {
	ExplicitReserve        bool
	Input, Actual, Reserve int64
	Overflow               bool
}

func (m Measurement) Valid() bool {
	return m.Input >= 1024 && m.Reserve >= 0 && m.Actual > 0 && !m.Overflow
}

type Vote struct {
	N                                          int
	Lower, Fit, FalseExclusion, FalseAdmission bool
	Boundary                                   string
	BaseError, AdjustedError                   float64
}
type Metrics struct {
	SimulatedOvers int     `json:"simulated_overflows"`
	Queries        int     `json:"queries"`
	Under          int     `json:"underestimated"`
	Fits           int     `json:"fits"`
	Exclusions     int     `json:"false_exclusions"`
	Admissions     int     `json:"false_admissions"`
	NearFits       int     `json:"near_fits"`
	NearOvers      int     `json:"near_overflows"`
	BaseError      float64 `json:"base_mape"`
	AdjustedError  float64 `json:"adjusted_mape"`
}
type Evaluation struct {
	Started    time.Time
	MaxReserve int64
	Deadline   time.Time
	Factor     int64
	Reference  Reference
	Votes      map[string]Vote
}

func NewEvaluation(now time.Time, f int64, r Reference) *Evaluation {
	return &Evaluation{Started: now, Deadline: now.Add(Lifetime), Factor: f, Reference: r, Votes: map[string]Vote{}}
}
func (e *Evaluation) Observe(id string, m Measurement, limit int64) {
	if limit <= 0 || m.Input < 1024 || m.Reserve < 0 || (!m.Valid() && !m.Overflow) {
		return
	}
	v := e.Votes[id]
	admitted := Total(m.Input, e.Factor, m.Reserve) <= limit
	if m.Overflow {
		if admitted {
			v.FalseAdmission = true
			e.Votes[id] = v
		}
		return
	}
	adjusted := Total(m.Input, e.Factor, 0)
	actual := Total(m.Actual, Base, m.Reserve)
	fit := actual <= limit
	v.N++
	v.Lower = v.Lower || adjusted < m.Actual
	v.Fit = v.Fit || fit
	v.FalseExclusion = v.FalseExclusion || (fit && !admitted)
	v.FalseAdmission = v.FalseAdmission || (!fit && admitted)
	v.BaseError += math.Abs(float64(m.Input-m.Actual)) / float64(m.Actual)
	v.AdjustedError += math.Abs(float64(adjusted-m.Actual)) / float64(m.Actual)
	// Use only a reserve supported by earlier successful explicit requests.
	if v.Boundary == "" && fit && float64(m.Actual) >= .8*float64(limit) && e.MaxReserve > limit-m.Actual && sha256.Sum256([]byte(id))[0]%2 == 0 {
		v.Boundary = "simulated"
		if Total(m.Input, e.Factor, limit-m.Actual+1) <= limit {
			v.FalseAdmission = true
		}
	}
	occupancy := float64(actual) / float64(limit)
	if v.Boundary == "" && occupancy >= .9 && occupancy <= 1.1 {
		v.Boundary = "overflow"
		if fit {
			v.Boundary = "fit"
		}
	}
	e.Votes[id] = v
}
func (e *Evaluation) Metrics() Metrics {
	var m Metrics
	for _, v := range e.Votes {
		if v.FalseAdmission {
			m.Admissions++
		}
		if v.N == 0 {
			continue
		}
		m.Queries++
		if v.Lower {
			m.Under++
		}
		if v.Fit {
			m.Fits++
		}
		if v.FalseExclusion {
			m.Exclusions++
		}
		switch v.Boundary {
		case "fit":
			m.NearFits++
		case "simulated":
			m.SimulatedOvers++
			m.NearOvers++
		case "overflow":
			m.NearOvers++
		}
		m.BaseError += v.BaseError / float64(v.N)
		m.AdjustedError += v.AdjustedError / float64(v.N)
	}
	if m.Queries > 0 {
		m.BaseError /= float64(m.Queries)
		m.AdjustedError /= float64(m.Queries)
	}
	return m
}
func (e *Evaluation) Result(now time.Time, r Reference) string {
	if e.Reference != r {
		return "stale"
	}
	if !now.Before(e.Deadline) {
		return "insufficient_evidence"
	}
	m := e.Metrics()
	if m.Admissions != 0 {
		return "rejected"
	}
	count, boundary := 20, 10
	if r.Strict(e.Factor) {
		count, boundary = 40, 30
	}
	if m.Queries < count || m.NearFits < boundary || m.NearOvers < boundary {
		return "validating"
	}
	if m.Under*20 > m.Queries || m.Exclusions*10 > m.Fits || m.AdjustedError >= m.BaseError {
		return "rejected"
	}
	return "passed"
}
