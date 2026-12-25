package calibration

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"sync/atomic"
	"time"
)

// Observation contains no request bodies. The producer supplies stable opaque IDs.
type Observation struct {
	Explicit    bool
	Query, Turn string
	Leaf        Scope
	Generation  uint64
	Measurement
	Fallback bool
}

type Query struct {
	First      uint64
	Created    time.Time
	Turns      map[string]Measurement
	Ratios     []float64
	P95        float64
	Incomplete bool
}

type Node struct {
	Queries map[string]*Query
	Order   []string
	Count   uint64
}

func (n *Node) remove(id string) {
	delete(n.Queries, id)
	n.Order = slices.DeleteFunc(n.Order, func(x string) bool { return x == id })
}

func (n *Node) ensureQuery(now time.Time, seq uint64, id string) *Query {
	if n.Queries == nil {
		n.Queries = make(map[string]*Query)
	}
	q := n.Queries[id]
	if q == nil {
		q = &Query{First: seq, Created: now, Turns: map[string]Measurement{}}
		n.Queries[id] = q
		n.Order = append(n.Order, id)
		n.Count++
	}
	return q
}

// record returns whether the turn is new and whether earlier evidence was lost.
func (n *Node) record(now time.Time, seq uint64, o Observation) (bool, bool) {
	q := n.ensureQuery(now, seq, o.Query)
	if _, ok := q.Turns[o.Turn]; ok || q.Incomplete {
		return false, false
	}
	if len(q.Turns) >= MaxTurns {
		copyQ := *q
		q = &copyQ
		n.Queries[o.Query] = q
		q.Incomplete = true
		q.Turns = nil
		q.Ratios = nil
		return false, true
	}
	if len(q.Turns) > 0 {
		copyQ := *q
		copyQ.Turns = maps.Clone(q.Turns)
		copyQ.Ratios = slices.Clone(q.Ratios)
		q = &copyQ
		n.Queries[o.Query] = q
	}
	q.Turns[o.Turn] = o.Measurement
	ratio := float64(o.Actual) / float64(o.Input)
	at, _ := slices.BinarySearch(q.Ratios, ratio)
	q.Ratios = slices.Insert(q.Ratios, at, ratio)
	q.P95 = q.Ratios[(len(q.Ratios)*95-1)/100]
	return true, false
}

type Policy struct {
	Factor     int64
	Level      int
	Generation uint64
	Reference  Reference
	Deadline   time.Time
	Metrics    Metrics
}
type Pair struct {
	Evaluation *Evaluation
	Excluded   map[string]bool
	Closed     time.Time
	LastFreeze uint64
	Cutoff     uint64
	Status     string
	Last       Metrics
}
type Drift struct {
	Excess                bool
	ID                    string
	Low, Severe, Overflow bool
}
type Destination struct {
	// Shared only by snapshots of this leaf until reset or invalidation.
	guard          *atomic.Uint64
	RevokedThrough uint64
	Leaf           Scope
	Pairs          [3]Pair
	Winner         Policy
	Recent         []Drift
	Suspended      bool
}
type Book struct {
	Limit, Manual   int64
	Seq, Generation uint64
	Nodes           map[string]*Node
	Leaves          map[string]*Destination
}

func NewBook(limit, manual int64) *Book {
	return &Book{Limit: limit, Manual: max(Base, manual), Nodes: map[string]*Node{}, Leaves: map[string]*Destination{}}
}
func (b *Book) Active(leaf Scope) Policy {
	if d := b.Leaves[leaf.Key()]; d != nil && d.Winner.Generation != 0 {
		return d.Winner
	}
	return Policy{Factor: b.manual(leaf)}
}
func (b *Book) reference(leaf Scope) Reference {
	p := b.Active(leaf)
	return Reference{Incumbent: p.Factor, Manual: b.manual(leaf), Generation: p.Generation}
}
func (b *Book) Ratios(s Scope) []float64 {
	n := b.Nodes[s.Key()]
	if n == nil {
		return nil
	}
	values := make([]float64, 0, len(n.Order))
	for _, id := range n.Order {
		q := n.Queries[id]
		if !q.Incomplete {
			values = append(values, q.P95)
		}
	}
	return values
}

func (d *Destination) invalidate(reason string) {
	for i := range d.Pairs {
		p := &d.Pairs[i]
		if p.Evaluation != nil {
			p.Status = reason
			p.Evaluation = nil
			p.Excluded = nil
		}
	}
}
func (d *Destination) suspend() {
	d.RevokedThrough = max(d.RevokedThrough, d.Winner.Generation)
	d.Winner = Policy{}
	d.Recent = nil
	d.Suspended = true
	d.invalidate("stale")
}

func (b *Book) Expire(now time.Time) {
	for _, n := range b.Nodes {
		n.Order = slices.DeleteFunc(n.Order, func(id string) bool {
			if !now.Before(n.Queries[id].Created.Add(Lifetime)) {
				delete(n.Queries, id)
				return true
			}
			return false
		})
	}
	for _, d := range b.Leaves {
		if d.Winner.Generation != 0 && !now.Before(d.Winner.Deadline) {
			d.suspend()
		}
		for i := range d.Pairs {
			p := &d.Pairs[i]
			if p.Evaluation != nil && !now.Before(p.Evaluation.Deadline) {
				p.Status = "insufficient_evidence"
				p.Last = p.Evaluation.Metrics()
				p.Closed = now
				p.Evaluation = nil
				p.Excluded = nil
			}
		}
	}
}

func (b *Book) observeDrift(d *Destination, o Observation) {
	if d.Winner.Generation == 0 || o.Generation != d.Winner.Generation || o.Fallback {
		return
	}
	w := d.Winner
	if o.Overflow && (o.Explicit || Total(o.Input, w.Factor, o.Reserve) > b.Limit) {
		return
	}
	if o.Overflow && w.Reference.NewAdmission(o.Input, o.Reserve, b.Limit, w.Factor) {
		d.suspend()
		return
	}
	idx := slices.IndexFunc(d.Recent, func(v Drift) bool { return v.ID == o.Query })
	if idx < 0 {
		d.Recent = append(d.Recent, Drift{ID: o.Query})
		if len(d.Recent) > 20 {
			d.Recent = d.Recent[1:]
		}
		idx = len(d.Recent) - 1
	}
	v := &d.Recent[idx]
	v.Overflow = v.Overflow || o.Overflow
	adjusted := Total(o.Input, w.Factor, 0)
	v.Low = v.Low || adjusted < o.Actual
	v.Severe = v.Severe || float64(adjusted) < .9*float64(o.Actual)
	if o.Valid() && w.Factor > Base && float64(adjusted) > 1.2*float64(o.Actual) && adjusted-o.Actual > int64(math.Abs(float64(o.Actual-o.Input))) {
		v.Excess = true
	}
	low, streak, overs, excess := 0, 0, 0, 0
	for _, x := range d.Recent {
		if x.Excess {
			excess++
		}
		if x.Low {
			low++
		}
		if x.Severe {
			streak++
		} else {
			streak = 0
		}
		if x.Overflow {
			overs++
		}
	}
	if streak >= 3 || len(d.Recent) == 20 && (low > 3 || excess >= 16) || overs >= 2 {
		d.suspend()
	}
}

func (b *Book) freeze(now time.Time, d *Destination, s Scope, level int) {
	n := b.Nodes[s.Key()]
	p := &d.Pairs[level-1]
	if p.Evaluation != nil || len(n.Order) < 30 || p.LastFreeze != 0 && n.Count < p.LastFreeze+20 {
		return
	}
	ref := b.reference(d.Leaf)
	values := b.Ratios(s)
	if len(values) < 30 {
		return
	}
	f := Propose(Percentile(values, 95), ref)
	if !ref.Allows(f, level) || ref.Strict(f) && len(values) < 60 {
		return
	}
	p.LastFreeze = n.Count
	if math.Abs(float64(f-ref.Incumbent)) < .02*float64(ref.Incumbent) {
		p.Status = "unchanged"
		return
	}
	p.Closed = time.Time{}
	p.Cutoff = b.Seq
	p.Evaluation = NewEvaluation(now, f, ref)
	p.Excluded = map[string]bool{}
	for _, node := range b.Nodes {
		for id := range node.Queries {
			p.Excluded[id] = true
		}
	}
	p.Status = "validating"
	// An evaluation may not outlive its oldest frozen learning evidence.
	for _, id := range n.Order {
		if q := n.Queries[id]; !q.Incomplete {
			for _, m := range q.Turns {
				if m.ExplicitReserve && m.Actual <= b.Limit-m.Reserve {
					p.Evaluation.MaxReserve = max(p.Evaluation.MaxReserve, m.Reserve)
				}
			}
			if end := q.Created.Add(Lifetime); end.Before(p.Evaluation.Deadline) {
				p.Evaluation.Deadline = end
			}

		}
	}
}

func (b *Book) validate(now time.Time, d *Destination, o Observation, first uint64) {
	for i := 2; i >= 0; i-- {
		p := &d.Pairs[i]
		e := p.Evaluation
		if e == nil || first <= p.Cutoff || p.Excluded[o.Query] {
			continue
		}
		e.Observe(o.Query, o.Measurement, b.Limit)
		p.Status = e.Result(now, b.reference(d.Leaf))
		if p.Status == "validating" {
			if len(e.Votes) < Window {
				continue
			}
			p.Status = "insufficient_evidence"
		}
		p.Closed = now
		p.Last = e.Metrics()
		p.Evaluation = nil
		p.Excluded = nil
		if p.Status == "passed" {
			b.Generation++
			d.Winner = Policy{Generation: b.Generation, Factor: e.Factor, Level: i + 1, Reference: e.Reference, Deadline: e.Deadline, Metrics: p.Last}
			d.Suspended = false
			d.Recent = nil
			d.invalidate("stale")
			return
		}
	}
}

// Add serializes evidence changes on the worker. One observation contributes to
// three source windows but only its own leaf can vote for an authorization.
func (b *Book) Add(now time.Time, o Observation) {
	if !o.Leaf.Valid() || o.Query == "" || o.Turn == "" || o.Input < 1024 || o.Reserve < 0 || (!o.Valid() && !o.Overflow) {
		return
	}
	b.Expire(now)
	b.Seq++
	key := o.Leaf.Key()
	d := b.Leaves[key]
	if d == nil {
		d = &Destination{Leaf: o.Leaf, guard: new(atomic.Uint64)}
		b.Leaves[key] = d
	}
	first := b.Seq
	path := o.Leaf.Path()
	for _, s := range path {
		n := b.Nodes[s.Key()]
		if n == nil {
			n = &Node{}
			b.Nodes[s.Key()] = n
		}
		if q := n.Queries[o.Query]; q != nil {
			first = min(first, q.First)
		}
	}
	if o.Overflow {
		b.observeDrift(d, o)
		b.validate(now, d, o, first)
		return
	}
	for i := 2; i >= 0; i-- {
		n := b.Nodes[path[i].Key()]
		fresh, lost := n.record(now, first, o)
		if lost {
			for _, dest := range b.Leaves {
				if path[i].Contains(dest.Leaf) {
					dest.invalidate("incomplete")
					if dest.Winner.Level == i+1 {
						dest.suspend()
					}
				}
			}
		}
		if i == 2 && !fresh && !lost {
			return
		}
		if len(n.Order) > Window {
			n.remove(n.Order[0])
		}
	}
	if b.Nodes[key].Queries[o.Query].Incomplete {
		return
	}
	b.observeDrift(d, o)
	b.validate(now, d, o, first)
	for i, s := range path {
		b.freeze(now, d, s, i+1)
	}
}

func (b *Book) manual(leaf Scope) int64 {
	if leaf.Profile == "tools" {
		return Base
	}
	return b.Manual
}
func (b *Book) rebuildParents(reset Scope) {
	type row struct {
		q    *Query
		id   string
		leaf Scope
	}
	var rows []row
	for _, d := range b.Leaves {
		if n := b.Nodes[d.Leaf.Key()]; n != nil {
			for id, q := range n.Queries {
				rows = append(rows, row{q, id, d.Leaf})
			}
		}
	}
	delete(b.Nodes, Scope{}.Key())
	for _, profile := range []string{"text", "tools"} {
		if reset.Profile == "" || reset.Profile == profile {
			delete(b.Nodes, Scope{Profile: profile}.Key())
		}
	}
	slices.SortFunc(rows, func(a, b row) int {
		if c := a.q.Created.Compare(b.q.Created); c != 0 {
			return c
		}
		if c := cmp.Compare(a.q.First, b.q.First); c != 0 {
			return c
		}
		if c := cmp.Compare(a.id, b.id); c != 0 {
			return c
		}
		return cmp.Compare(a.leaf.Key(), b.leaf.Key())
	})
	for _, r := range rows {
		for _, scope := range []Scope{{}, {Profile: r.leaf.Profile}} {
			if scope.Profile != "" && reset.Profile != "" && scope.Profile != reset.Profile {
				continue
			}
			n := b.Nodes[scope.Key()]
			if n == nil {
				n = &Node{}
				b.Nodes[scope.Key()] = n
			}
			if q := n.Queries[r.id]; q != nil && r.q.First < q.First {
				q.First = r.q.First
			}
			if r.q.Incomplete {
				// A surviving sibling may have replayed a partial vote for this Query.
				q := n.ensureQuery(r.q.Created, r.q.First, r.id)
				*q = Query{First: min(q.First, r.q.First), Created: q.Created, Incomplete: true}
			}
			for id, m := range r.q.Turns {
				n.record(r.q.Created, r.q.First, Observation{Query: r.id, Turn: id, Measurement: m})
			}
			if len(n.Order) > Window {
				n.remove(n.Order[0])
			}
		}
	}
}
