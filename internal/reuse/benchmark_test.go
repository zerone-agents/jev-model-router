package reuse

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// Four ASCII bytes per nominal token. The benchmark reports actual wire
// bytes, independent of any provider tokenizer.
func BenchmarkHistory(b *testing.B) {
	for _, size := range []int{32, 128, 256, 512} {
		for _, hit := range []bool{false, true} {
			b.Run(fmt.Sprintf("%dK/hit=%v", size, hit), func(b *testing.B) {
				c := New(DefaultConfig())
				h := `{"role":"user","content":"` + strings.Repeat("abc ", size*1024) + `"}`
				raw := chat(h + "," + call + "," + tool)
				if hit {
					n := c.Begin(false)
					n.Input(chat(h), true, false)
					n.publish(object(decode([]byte(call))), Decision{Model: "a"})
				}
				b.SetBytes(int64(len(raw)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					n := c.Begin(false)
					n.Input(raw, true, false)
					l, _ := n.Lookup(false)
					if (n.Hit(l, true) != nil) != hit {
						b.Fatal(l)
					}
				}
			})
		}
	}
}

func churnKey(n int) Key {
	var k Key
	binary.BigEndian.PutUint64(k.Calls[:], uint64(n))
	return k
}
func BenchmarkCapacity(b *testing.B) {
	c := New(DefaultConfig())
	g := c.Generation()
	d := Decision{Model: strings.Repeat("a", 300), Target: strings.Repeat("b", 64)}
	for i := 0; i < c.cfg.MaxEntries; i++ {
		c.Publish(g, churnKey(i), d)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Publish(g, churnKey(i+c.cfg.MaxEntries), d)
	}
	b.StopTimer()
	b.ReportMetric(float64(c.Stats().Entries), "slots")
}
func TestChurnBound(t *testing.T) {
	if testing.Short() {
		t.Skip("capacity measurement")
	}
	cfg := DefaultConfig()
	cfg.MaxEntries = 100000
	c := New(cfg)
	g := c.Generation()
	d := Decision{Model: strings.Repeat("m", 320), Target: strings.Repeat("t", 64)}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < maxSlots*3; i++ {
		c.Publish(g, churnKey(i), d)
	}
	for i := 0; i < maxSlots; i++ {
		c.Publish(g, churnKey(3*maxSlots-1), d)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("live heap delta %d bytes at %d entries", int64(after.HeapAlloc)-int64(before.HeapAlloc), len(c.slots))
	if len(c.slots) != maxSlots || len(c.groups) != maxSlots || len(c.deadlines) != maxSlots || c.lru.Len() != maxSlots || c.Stats().Evictions != 2*maxSlots {
		t.Fatal(c.Stats())
	}
	c.Publish(g, Key{}, Decision{Model: strings.Repeat("x", 385)})
	if c.Stats().Evictions != 2*maxSlots {
		t.Fatal("oversized insertion evicted an entry")
	}
}
