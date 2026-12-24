// Package reuse associates completed tool responses with Auto decisions.
// All durable data and all provider credentials stay outside this package.
package reuse

import (
	"container/heap"
	"container/list"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Enabled    bool
	TTL        time.Duration
	MaxEntries int
}

func DefaultConfig() Config { return Config{true, 30 * time.Minute, 10000} }
func (c Config) Validate() error {
	if c.TTL <= 0 {
		return errors.New("invalid reuse_ttl")
	}
	if c.MaxEntries <= 0 {
		return errors.New("invalid reuse_max_entries")
	}
	return nil
}

type Digest [32]byte
type Key struct{ Calls, Prefix Digest }
type Decision struct {
	QueryID               string
	Version               int64
	Model, Target, Effort string
}
type Report struct {
	Publication string `json:"publication,omitempty"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	Age         *int64 `json:"age_ms,omitempty"`
	Remaining   *int64 `json:"remaining_ttl_ms,omitempty"`
	Saved       bool   `json:"selection_call_saved"`
}
type Stats struct {
	Enabled       bool    `json:"enabled"`
	Available     bool    `json:"available"`
	TTLSeconds    float64 `json:"ttl_seconds"`
	MaxEntries    int     `json:"max_entries"`
	Entries       int     `json:"entries"`
	Hits          uint64  `json:"hits"`
	Misses        uint64  `json:"misses"`
	Invalidations uint64  `json:"invalidations"`
	Evictions     uint64  `json:"evictions"`
	Saved         uint64  `json:"selection_calls_saved"`
}
type Cleared struct {
	Removed    int    `json:"removed"`
	Generation uint64 `json:"generation"`
}

type slot struct {
	position int
	key      Key
	Decision
	published, until, evidence time.Time
	ambiguous                  bool
	rev                        uint64
}
type Lookup struct {
	Decision
	Reason           string
	key              Key
	gen, rev         uint64
	published, until time.Time
}

// Charge a fixed upper bound including map slack, both indexes, list links,
// cloned strings and ambiguity state. No per-publication expiry queue.
const slotCharge = 1536
const maxSlots = 16 * 1024 * 1024 / slotCharge

type Cache struct {
	mu        sync.Mutex
	cfg       Config
	key       Digest
	now       func() time.Time
	gen, rev  uint64
	slots     map[Key]*list.Element
	groups    map[Digest]int
	lru       list.List
	deadlines expirations
	stats     Stats
}

func New(cfg Config) *Cache { return newCache(cfg, rand.Reader) }
func newCache(cfg Config, source io.Reader) *Cache {
	c := &Cache{cfg: cfg, now: time.Now, gen: 1, slots: make(map[Key]*list.Element), groups: make(map[Digest]int)}
	c.stats = Stats{Enabled: cfg.Enabled, MaxEntries: cfg.MaxEntries, TTLSeconds: cfg.TTL.Seconds()}
	if cfg.Enabled && cfg.Validate() == nil {
		_, err := io.ReadFull(source, c.key[:])
		c.stats.Available = err == nil
	}
	return c
}
func (c *Cache) Generation() uint64 { c.mu.Lock(); defer c.mu.Unlock(); return c.gen }
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.stats
	now := c.now()
	for _, e := range c.slots {
		if now.Before(e.Value.(*slot).evidence) {
			st.Entries++
		}
	}
	return st
}
func (c *Cache) Clear() Cleared {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	now := c.now()
	for _, e := range c.slots {
		if now.Before(e.Value.(*slot).evidence) {
			n++
		}
	}
	clear(c.slots)
	clear(c.groups)
	c.lru.Init()
	c.deadlines = nil
	c.gen++
	return Cleared{n, c.gen}
}
func (c *Cache) remove(e *list.Element) {
	k := e.Value.(*slot).key
	heap.Remove(&c.deadlines, e.Value.(*slot).position)
	delete(c.slots, k)
	c.lru.Remove(e)
	c.groups[k.Calls]--
	if c.groups[k.Calls] == 0 {
		delete(c.groups, k.Calls)
	}
}
func (c *Cache) Publish(g uint64, k Key, d Decision) string {
	at := c.now()
	until := at.Add(c.cfg.TTL)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !c.stats.Available || g != c.gen || !now.Before(until) {
		return "stale"
	}
	c.rev++
	if e := c.slots[k]; e != nil {
		s := e.Value.(*slot)
		if now.Before(s.evidence) {
			// Identical evidence can originate from independent queries.
			// Never use the routing winner to guess record ownership.
			if s.QueryID != d.QueryID {
				s.QueryID = ""
			}
			s.rev = c.rev
			if until.After(s.evidence) {
				s.evidence = until
				heap.Fix(&c.deadlines, s.position)
			}
			if s.ambiguous || s.Model != d.Model || s.Target != d.Target || s.Effort != d.Effort {
				s.ambiguous = true
				if s.Target != d.Target || s.Model != d.Model {
					s.Target = ""
					s.Model = ""
				}
				s.Effort = ""
				return "ambiguous"
			}
			if d.Version > s.Version || d.Version == s.Version && !at.Before(s.until) {
				s.Version = d.Version
				s.published = at
				s.until = until
			}
			return "published"
		}
		c.remove(e)
	}
	if len(d.QueryID) > 64 || len(d.Model)+len(d.Target)+len(d.Effort) > 384 {
		return "entry_limit"
	}
	if len(c.slots) >= min(c.cfg.MaxEntries, maxSlots) {
		for len(c.deadlines) > 0 && !now.Before(c.deadlines[0].evidence) {
			c.remove(c.slots[c.deadlines[0].key])
		}
		if len(c.slots) >= min(c.cfg.MaxEntries, maxSlots) {
			c.remove(c.lru.Back())
			c.stats.Evictions++
		}
	}
	d.QueryID = strings.Clone(d.QueryID)
	d.Model = strings.Clone(d.Model)
	d.Target = strings.Clone(d.Target)
	d.Effort = strings.Clone(d.Effort)
	s := &slot{key: k, Decision: d, rev: c.rev, published: at, until: until, evidence: until}
	c.slots[k] = c.lru.PushFront(s)
	heap.Push(&c.deadlines, s)
	c.groups[k.Calls]++
	return "published"
}
func (c *Cache) Lookup(g uint64, k Key) Lookup {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := Lookup{key: k, gen: g, Reason: "not_found"}
	if g != c.gen {
		return l
	}
	e := c.slots[k]
	now := c.now()
	if e == nil {
		if c.groups[k.Calls] > 0 {
			for other, v := range c.slots {
				if other.Calls == k.Calls && now.Before(v.Value.(*slot).evidence) {
					l.Reason = "history_mismatch"
					break
				}
			}
		}
		return l
	}
	s := e.Value.(*slot)
	if !now.Before(s.evidence) {
		l.Reason = "expired"
		return l
	}
	l.rev = s.rev
	l.Decision = s.Decision
	l.published = s.published
	l.until = s.until
	l.Reason = ""
	if s.ambiguous {
		l.Reason = "ambiguous"
	} else if !now.Before(s.until) {
		l.Reason = "expired"
	}
	return l
}

// Commit linearizes a hit after checks outside the cache lock.
func (c *Cache) Commit(l Lookup, live bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.slots[l.key]
	if l.Reason != "" || l.gen != c.gen || e == nil || e.Value.(*slot).rev != l.rev || !c.now().Before(l.until) {
		return false
	}
	if live {
		c.lru.MoveToFront(e)
	}
	return true
}
func (c *Cache) Count(r *Report) {
	if c == nil || r == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch r.Status {
	case "hit":
		c.stats.Hits++
		if r.Saved {
			c.stats.Saved++
		}
	case "miss":
		c.stats.Misses++
	case "invalidated":
		c.stats.Invalidations++
	}
}

// One heap node per retained slot, including evidence-only and ambiguous
// slots. Updates move the existing node and never queue stale timers.
type expirations []*slot

func (h expirations) Len() int           { return len(h) }
func (h expirations) Less(i, j int) bool { return h[i].evidence.Before(h[j].evidence) }
func (h expirations) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].position = i; h[j].position = j }
func (h *expirations) Push(v any)        { s := v.(*slot); s.position = len(*h); *h = append(*h, s) }
func (h *expirations) Pop() any {
	i := len(*h) - 1
	s := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	return s
}
