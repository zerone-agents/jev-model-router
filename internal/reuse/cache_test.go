package reuse

import (
	"strings"
	"testing"
	"time"
)

func TestCrossVersion(t *testing.T) {
	for _, reverse := range []bool{true, false} {
		c := New(DefaultConfig())
		k := Key{}
		a := Decision{Version: 10, Model: "A"}
		b := Decision{Version: 11, Model: "B"}
		if reverse {
			a, b = b, a
		}
		g := c.Generation()
		c.Publish(g, k, a)
		token := c.Lookup(g, k)
		c.Publish(g, k, b)
		if c.Lookup(g, k).Reason != "ambiguous" || c.Commit(token, true) {
			t.Fatal("cross-version conflict admitted")
		}
		c.Clear()
		c.Publish(g, k, a)
		if c.Stats().Entries != 0 {
			t.Fatal("stale write")
		}
	}
}
func TestDeadlines(t *testing.T) {
	c := New(DefaultConfig())
	now := time.Now()
	c.now = func() time.Time { return now }
	g := c.Generation()
	k := Key{}
	publish := func(name string) { c.Publish(g, k, Decision{Model: name}) }
	start := now.Truncate(time.Minute)
	at := func(m int) { now = start.Add(time.Duration(m) * time.Minute) }
	for i, m := range []int{0, 1, 29, 32} {
		at(m)
		publish(string(rune('A' + i)))
		if m == 29 {
			at(31)
			if c.Lookup(g, k).Reason != "ambiguous" {
				t.Fatal("early expiry")
			}
		}
	}
	for _, m := range []int{33, 61, 62} {
		at(m)
		if (c.Lookup(g, k).Reason == "ambiguous") != (m < 62) {
			t.Fatal(m)
		}
	}
}
func TestDuplicateAndEviction(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxEntries = 1
	for _, d := range []Decision{{Version: 10, Model: "A"}, {Version: 9, Model: "A"}, {Version: 11, Model: "A", Effort: "low"}} {
		c := New(cfg)
		start := time.Now()
		now := start
		c.now = func() time.Time { return now }
		g := c.Generation()
		k := Key{}
		a := Decision{Version: 10, Model: "A"}
		c.Publish(g, k, a)
		now = start.Add(29 * time.Minute)
		c.Publish(g, k, a)
		now = start.Add(30 * time.Minute)
		if c.Lookup(g, k).Reason != "expired" {
			t.Fatal("duplicate refreshed hit")
		}
		now = now.Add(time.Minute)
		c.Publish(g, k, d)
		want := map[int64]string{9: "expired", 10: "", 11: "ambiguous"}[d.Version]
		if c.Lookup(g, k).Reason != want {
			t.Fatal(d)
		}
		old := c.Lookup(g, k)
		c.Publish(g, Key{Prefix: Digest{1}}, a)
		c.Publish(g, k, a)
		if c.Commit(old, true) || c.Stats().Evictions != 2 {
			t.Fatal("stale token or eviction count")
		}
	}
}

func TestClearAndLRU(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxEntries = 2
	c := New(cfg)
	g := c.Generation()
	a, b := Key{}, Key{Calls: Digest{1}}
	c.Publish(g, a, Decision{})
	c.Publish(g, b, Decision{})
	if !c.Commit(c.Lookup(g, a), false) {
		t.Fatal("inspect")
	}
	c.Publish(g, Key{Calls: Digest{2}}, Decision{})
	if c.Lookup(g, a).Reason != "not_found" {
		t.Fatal("inspection changed order")
	}
	l := c.Lookup(g, b)
	done := make(chan struct{})
	resume := make(chan struct{})
	go func() { <-resume; c.Publish(g, b, Decision{Model: "late"}); close(done) }()
	cleared := c.Clear()
	close(resume)
	<-done
	if c.Commit(l, true) || c.Stats().Entries != 0 || cleared.Removed != 2 || c.Stats().Evictions != 1 {
		t.Fatal(c.Stats())
	}
}

func TestUnavailable(t *testing.T) {
	c := newCache(DefaultConfig(), strings.NewReader(""))
	n := c.Begin(false)
	n.Input(chat(user+","+call+","+tool), true, false)
	_, r := n.Lookup(false)
	if c.Stats().Available || r.Reason != "unavailable" {
		t.Fatal(c.Stats(), r)
	}
}
