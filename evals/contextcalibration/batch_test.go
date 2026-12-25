package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestBatchManifest(t *testing.T) {
	for _, protocol := range []string{"chat", "messages"} {
		seen := map[int]bool{}
		pilot := map[string]bool{}
		priority := []int{0, 0, 0}
		for i := 0; i < 512; i++ {
			f := fixtureFor(i, 256000)
			if seen[f.Seed] {
				t.Fatal("duplicate")
			}
			seen[f.Seed] = true
			if f.Priority {
				priority[max(0, f.Batch-3)]++
			}
			if i < 16 {
				_, e, err := f.body(protocol, "mock")
				if err != nil {
					t.Fatal(protocol, i, err)
				}
				pilot[fmt.Sprint(f.Tools, e.InputTokens >= 8192, e.InputTokens >= 65536, e.InputTokens >= 131072)] = true
			}
		}
		if len(pilot) != 8 || fmt.Sprint(priority) != "[64 64 64]" {
			t.Fatal(pilot, priority)
		}
	}
}
func TestBatchBudgetAndResume(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":4200,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	out := t.TempDir()
	cfg := batchOptions{URL: srv.URL, Model: "mock", Protocol: "chat", Limit: 256000, MaxOutput: 8192, InputRate: 1000000, OutputRate: 1, Ceiling: 1, Out: out, Batch: 1, Binding: "abc"}
	if err := runBatch(cfg); err != nil || calls.Load() != 0 {
		t.Fatal(err)
	}
	cfg.Paid = true
	t.Setenv("JEV_ROUTER_INFERENCE_TOKEN", "mock")
	if err := runBatch(cfg); err == nil || calls.Load() != 0 {
		t.Fatal("budget bypass")
	}
	cfg.Ceiling = 10000000
	if err := runBatch(cfg); err != nil || calls.Load() != 16 {
		t.Fatal(err, calls.Load())
	}
	if err := runBatch(cfg); err != nil || calls.Load() != 16 {
		t.Fatal("replayed", err)
	}
	if err := os.Remove(filepath.Join(out, "000.json")); err != nil {
		t.Fatal(err)
	}
	if err := runBatch(cfg); err == nil || calls.Load() != 16 {
		t.Fatal("uncertain call replayed")
	}
}

func TestBatchUsage(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{`{"stop_reason":"end_turn","usage":{"input_tokens":3,"cache_creation_input_tokens":4,"cache_read_input_tokens":5,"output_tokens":1}}`, 12},
		{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_read_input_tokens":9223372036854775807,"output_tokens":1}}`, 0},
		{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_read_input_tokens":null,"output_tokens":1}}`, 0},
	} {
		i, _, ok := countUsage([]byte(tc.raw), "messages")
		if ok != (tc.want > 0) || ok && i != tc.want {
			t.Fatal(tc)
		}
	}
}

func TestFreezeCannotReadBlindPartition(t *testing.T) {
	a := evidence{Model: "mock", Protocol: "chat", Limit: 1000000, MaxOutput: 8192}
	for i := range 512 {
		f := fixtureFor(i, a.Limit)
		n := int64(f.Bytes / 4)
		if f.Priority {
			n = 996000
		}
		a.Rows = append(a.Rows, observation{i, n, n, 3})
	}
	plan := a.freeze()
	h := digest(a, plan)
	a.Rows[385].Input = 999999
	if digest(a, a.freeze()) != h {
		t.Fatal("holdout leaked")
	}
	result := a.report(plan)
	m := result[len(result)-1]
	if m.Effective.Queries != 64 || m.Effective.Fitting != 32 || m.Effective.Overflow != 32 || m.Effective.FalseAdmissions != 0 || m.Effective.FalseExclusions != 0 || m.Admission95 == nil || interval(0, 0) != nil {
		t.Fatal(m)
	}
	a.Rows[1].Input++
	if digest(a, a.freeze()) == h {
		t.Fatal("unbound development")
	}
}
