package calibration

import (
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type Key struct {
	Model   string `json:"model_id"`
	Method  string `json:"method"`
	Binding string `json:"binding"`
}
type Feedback struct {
	relaxed       *atomic.Uint64
	Key           Key
	Epoch         uint64
	Manual, Limit int64
	Observation
}

// Pin captures the relaxation decision while the actual attempt's policy
// is available. The queued observation never retains the snapshot.
func (f *Feedback) Pin(snapshot *Snapshot) {
	if snapshot == nil || f.Generation == 0 || !f.Overflow || f.Explicit || f.Fallback {
		return
	}
	b := snapshot.Data[f.Key]
	if b == nil {
		return
	}
	p := b.Active(f.Leaf)
	if p.Generation == f.Generation && p.Reference.NewAdmission(f.Input, f.Reserve, f.Limit, p.Factor) {
		f.relaxed = b.Leaves[f.Leaf.Key()].guard
	}
}

type Snapshot struct {
	Epoch uint64
	Data  map[Key]*Book
}
type fence struct {
	Key
	Leaf       Scope
	Generation uint64
	guard      *atomic.Uint64
}
type Runtime struct {
	Enabled  bool
	current  atomic.Pointer[Snapshot]
	queue    chan Feedback
	fences   sync.Map
	drops    atomic.Uint64
	failed   atomic.Bool
	restored atomic.Bool
	flushed  atomic.Int64
}

func NewRuntime(enabled bool, data map[Key]*Book, restored bool) *Runtime {
	return Restore(enabled, data, restored, 1)
}

func Restore(enabled bool, data map[Key]*Book, restored bool, epoch uint64) *Runtime {
	r := &Runtime{Enabled: enabled, queue: make(chan Feedback, 1024)}
	for _, b := range data {
		for _, d := range b.Leaves {
			if d.guard == nil {
				d.guard = new(atomic.Uint64)
			}
		}
	}
	r.current.Store(&Snapshot{Epoch: epoch, Data: data})
	r.restored.Store(restored)
	return r
}
func (r *Runtime) View() *Snapshot {
	if r == nil || !r.Enabled {
		return nil
	}
	return r.current.Load()
}
func (r *Runtime) Restored() bool   { return r.restored.Load() }
func (r *Runtime) State() *Snapshot { return r.current.Load() }
func (r *Runtime) Status() map[string]any {
	out := map[string]any{"enabled": r.Enabled, "dropped": r.drops.Load(), "restore_degraded": !r.restored.Load(), "write_degraded": r.failed.Load()}
	if ns := r.flushed.Load(); ns != 0 {
		out["last_flush"] = time.Unix(0, ns).UTC()
	}
	if r.failed.Load() {
		out["reason"] = "storage_error"
	} else if !r.restored.Load() {
		out["reason"] = "restore_error"
	} else if r.drops.Load() > 0 {
		out["reason"] = "queue_full"
	}
	return out
}
func (r *Runtime) Lookup(snapshot *Snapshot, k Key, s Scope, now time.Time) Policy {
	if r == nil || !r.Enabled || snapshot == nil || !s.Valid() {
		return Policy{}
	}
	b := snapshot.Data[k]
	if b == nil {
		return Policy{}
	}
	p := b.Active(s)
	if p.Generation == 0 || !now.Before(p.Deadline) {
		return Policy{}
	}
	// Normal replacements do not revoke the request's pinned policy.
	// A suspension invalidates that generation even after a later recovery.
	current := r.View()
	if current.Data[k] == nil {
		return Policy{}
	}
	live := current.Data[k].Leaves[s.Key()]
	if live == nil || live.Winner.Generation == 0 || live.RevokedThrough >= p.Generation ||
		live.guard != b.Leaves[s.Key()].guard || live.guard != nil && live.guard.Load() >= p.Generation {
		return Policy{}
	}
	if _, blocked := r.fences.Load(fence{k, s, p.Generation, live.guard}); blocked {
		return Policy{}
	}
	return p
}
func (r *Runtime) Submit(f Feedback) {
	view := r.View()
	if view == nil || !f.Leaf.Valid() {
		return
	}
	if f.Overflow && !f.Fallback && !f.Explicit {
		// An overflow can race a normal publication. Keep the withdrawal on
		// the old snapshot's guard even when the durable winner is already newer.
		if f.relaxed == nil {
			f.Pin(view)
		}
		if g := f.relaxed; g != nil {
			for old := g.Load(); old < f.Generation; old = g.Load() {
				if g.CompareAndSwap(old, f.Generation) {
					break
				}
			}
		}
		if b := view.Data[f.Key]; f.relaxed != nil && b != nil && b.Active(f.Leaf).Generation == f.Generation && b.Leaves[f.Leaf.Key()].guard == f.relaxed {
			r.fences.Store(fence{f.Key, f.Leaf, f.Generation, f.relaxed}, true)
		}
	}
	if view.Epoch != f.Epoch {
		return
	}
	select {
	case r.queue <- f:
	default:
		r.drops.Add(1)
	}
}
func (r *Runtime) Drain() []Feedback {
	items := make([]Feedback, len(r.queue))
	for i := range items {
		items[i] = <-r.queue
	}
	return items
}
func (r *Runtime) FencePending() bool {
	found := false
	r.fences.Range(func(_, _ any) bool { found = true; return false })
	return found
}

// The worker owns mutations until the durable commit. Readers retain the
// previous immutable snapshot and consult emergency fences on every lookup.
func (r *Runtime) ApplyFences(next *Snapshot) {
	r.fences.Range(func(key, _ any) bool {
		f := key.(fence)
		if b := next.Data[f.Key]; b != nil && b.Active(f.Leaf).Generation == f.Generation && b.Leaves[f.Leaf.Key()].guard == f.guard {
			copyBook := b.Clone()
			copyBook.Leaves[f.Leaf.Key()].suspend()
			next.Data[f.Key] = copyBook
		}
		return true
	})
}
func (r *Runtime) Failed() { r.failed.Store(true) }
func (r *Runtime) Publish(next *Snapshot, now time.Time) {
	r.current.Store(next)
	r.flushed.Store(now.UnixNano())
	r.failed.Store(false)
	r.fences.Range(func(key, _ any) bool {
		f := key.(fence)
		if b := next.Data[f.Key]; b == nil || b.Active(f.Leaf).Generation != f.Generation || b.Leaves[f.Leaf.Key()].guard != f.guard {
			r.fences.Delete(key)
		}
		return true
	})
}

func (b *Book) Reset(scope Scope) {
	for key, d := range b.Leaves {
		if !scope.Contains(d.Leaf) {
			continue
		}
		delete(b.Leaves, key)
		delete(b.Nodes, key)
	}
	// Remove aggregate votes that included the reset subtree. Keep other
	// leaves' measured Turns, and reconstruct parents without cleared data.
	for _, d := range b.Leaves {
		if d.Winner.Level < 3 && (d.Winner.Level == 1 || scope.Profile == "" || scope.Profile == d.Leaf.Profile) {
			d.guard = new(atomic.Uint64)
			d.Winner = Policy{}
			d.Recent = nil
		}
		d.Pairs[0] = Pair{}
		if scope.Profile == "" || scope.Profile == d.Leaf.Profile {
			d.Pairs[1] = Pair{}
		}

	}
	b.rebuildParents(scope)
}
func (b *Book) Revalidate(limit, manual int64) {
	if b.Limit == limit && b.Manual == manual {
		return
	}
	for _, d := range b.Leaves {
		if b.Limit == limit && d.Leaf.Profile != "text" {
			continue
		}
		// A new fallback invalidates challengers frozen against the previous one.
		// Keep a validated winner unless it would newly relax the manual boundary.
		d.Pairs = [3]Pair{}
		if b.Limit != limit || (manual > b.Manual && manual > d.Winner.Factor) {
			d.guard = new(atomic.Uint64)
			d.Winner = Policy{}
			d.Recent = nil
		}
	}
	b.Limit = limit
	b.Manual = manual
}
func (b *Book) Recover() {
	for _, d := range b.Leaves {
		if d.Winner.Reference.Strict(d.Winner.Factor) && d.Winner.Generation != 0 {
			d.suspend()
		}
		d.invalidate("stale")
	}
}
func (b *Book) Clone() *Book {
	out := *b
	out.Leaves = make(map[string]*Destination)
	for key, d := range b.Leaves {
		cp := *d
		cp.Recent = append([]Drift(nil), d.Recent...)
		for i, p := range d.Pairs {
			if p.Evaluation != nil {
				e := *p.Evaluation
				e.Votes = maps.Clone(e.Votes)
				cp.Pairs[i].Evaluation = &e
			}
		}
		out.Leaves[key] = &cp
	}
	out.Nodes = make(map[string]*Node)
	for key, n := range b.Nodes {
		cp := *n
		cp.Order = append([]string(nil), n.Order...)
		cp.Queries = maps.Clone(n.Queries)
		out.Nodes[key] = &cp
	}
	return &out
}

func (b *Book) Expired(now time.Time) bool {
	for _, n := range b.Nodes {
		for _, id := range n.Order {
			if !now.Before(n.Queries[id].Created.Add(Lifetime)) {
				return true
			}
		}
	}
	for _, d := range b.Leaves {
		if d.Winner.Generation != 0 && !now.Before(d.Winner.Deadline) {
			return true
		}
		for _, p := range d.Pairs {
			if p.Evaluation != nil && !now.Before(p.Evaluation.Deadline) {
				return true
			}
		}
	}
	return false
}
func (b *Book) Valid() bool {
	if b.Limit <= 0 || b.Manual < Base || b.Manual > 40000 || b.Nodes == nil || len(b.Nodes) > 11 || len(b.Leaves) > 8 {
		return false
	}
	for _, n := range b.Nodes {
		if n == nil || len(n.Order) > Window || len(n.Order) != len(n.Queries) {
			return false
		}
		for _, id := range n.Order {
			q := n.Queries[id]
			if q == nil || len(q.Turns) > MaxTurns || len(q.Ratios) != len(q.Turns) || !q.Incomplete && q.Turns == nil {
				return false
			}
		}
	}
	for k, d := range b.Leaves {
		if d == nil || !d.Leaf.Valid() || k != d.Leaf.Key() {
			return false
		}
		p := d.Winner
		if p.Generation != 0 && (p.Factor < 5000 || p.Factor > 40000 || p.Level < 1 || p.Level > 3 || !p.Reference.Allows(p.Factor, p.Level)) {
			return false
		}
		for _, pair := range d.Pairs {
			if pair.Evaluation != nil && pair.Evaluation.Votes == nil {
				return false
			}
		}
	}
	return true
}

type Reset struct {
	ModelID string `json:"model_id"`
	Scope
}

// Evict removes a complete Query from every overlapping node. Discard the
// affected authorizations together with their supporting evidence.
func (b *Book) Evict(ids map[string]bool) {
	for key, n := range b.Nodes {
		before := len(n.Order)
		n.Order = slices.DeleteFunc(n.Order, func(id string) bool {
			if ids[id] {
				delete(n.Queries, id)
				return true
			}
			return false
		})
		if before == len(n.Order) {
			continue
		}
		for _, d := range b.Leaves {
			for idx, scope := range d.Leaf.Path() {
				if scope.Key() != key {
					continue
				}
				if d.Winner.Level == idx+1 {
					d.suspend()
				}
				d.Pairs[idx] = Pair{Status: "insufficient_evidence", LastFreeze: n.Count}
			}
		}
	}
}
