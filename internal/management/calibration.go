package management

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func (s *Service) RegisterCalibration(rt *cal.Runtime) {
	s.CalibrationStatus = rt.Status
	s.Register("calibration.reset", func(ctx context.Context, principal string, c Call) (Result, error) {
		return s.store.Apply(ctx, principal, c, nil)
	})
	read := func(ctx context.Context, _ string, c Call) (Result, error) {
		var in struct {
			Model  string `json:"model_id"`
			Cursor string
			Limit  int
		}
		if json.Unmarshal(c.Input, &in) != nil {
			return Result{}, routing.Fail("invalid_request", "invalid input")
		}
		cfg, err := s.store.Snapshot(ctx)
		if err != nil {
			return Result{}, err
		}
		view := rt.State()
		now := time.Now()
		items := []any{}
		sort.Slice(cfg.Models, func(i, j int) bool { return cfg.Models[i].ID < cfg.Models[j].ID })
		if in.Limit == 0 {
			in.Limit = 50
		}
		next, last := "", ""
		for _, m := range cfg.Models {
			if m.ID <= in.Cursor {
				continue
			}
			if in.Model != "" && in.Model != m.ID {
				continue
			}
			if len(items) == in.Limit {
				next = last
				break
			}
			var t routing.Target
			for _, p := range cfg.Providers {
				if p.ID == m.ProviderID {
					t = routing.Target{Model: m, Provider: p}
					break
				}
			}
			item := calibrationSummary(rt, view, t, now, in.Model != "")
			if in.Model != "" {
				item["version"] = cfg.Version
				return Success(item, now), nil
			}
			items = append(items, item)
			last = m.ID
		}
		if in.Model != "" {
			return Result{}, routing.Fail("not_found", "model unavailable")
		}
		return Success(map[string]any{"items": items, "version": cfg.Version, "next_cursor": next}, now), nil
	}
	s.Register("calibration.list", read)
	s.Register("calibration.get", read)
}

func calibrationSummary(rt *cal.Runtime, v *cal.Snapshot, t routing.Target, now time.Time, detail bool) map[string]any {
	groups := []any{}
	seen := map[string]bool{}
	active := 0
	bindings := []any{}
	for _, method := range []string{routing.ContextEstimatorVersion, routing.NativeContextEstimatorVersion} {
		key := routing.CalibrationKey(t, method)
		b := v.Data[key]
		if b == nil {
			b = cal.NewBook(t.Model.Capabilities.ContextLimit, routing.ManualFactor(t, method))
		}
		bindings = append(bindings, map[string]any{"method": method, "binding": key.Binding, "queries": len(b.Ratios(cal.Scope{}))})
		for _, profile := range []string{"text", "tools"} {
			for _, bucket := range []string{"short", "medium", "long", "extra_long"} {
				leaf := cal.Scope{Profile: profile, Bucket: bucket}
				count := 0
				if n := b.Nodes[leaf.Key()]; n != nil {
					for id, q := range n.Queries {
						if !q.Incomplete && now.Before(q.Created.Add(cal.Lifetime)) {
							count++
							seen[id] = true
						}
					}
				}
				w := rt.Lookup(v, key, leaf, now)
				if w.Generation != 0 {
					active++
				}
				if detail {
					groups = append(groups, leafView(rt.Enabled, method, b, leaf, count, w))
				}
			}
		}
	}
	out := map[string]any{"model_id": t.Model.ID, "enabled": rt.Enabled, "queries": len(seen), "active_leaves": active, "total_leaves": 16, "bindings": bindings, "epoch": v.Epoch}
	if detail {
		out["groups"] = groups
	}
	return out
}

func leafView(enabled bool, method string, b *cal.Book, leaf cal.Scope, count int, w cal.Policy) map[string]any {
	factor, source, state := cal.Base, "base", "collecting"
	if leaf.Profile == "text" && b.Manual != cal.Base {
		factor, source = b.Manual, "manual"
	}
	counts := []int{}
	for _, s := range leaf.Path() {
		counts = append(counts, len(b.Ratios(s)))
	}
	group := map[string]any{"node_queries": counts, "method": method, "profile": leaf.Profile, "length_bucket": leaf.Bucket, "queries": count}
	candidates := []any{}
	if d := b.Leaves[leaf.Key()]; d != nil {
		for i, pair := range d.Pairs {
			if pair.Status == "" {
				continue
			}
			item := map[string]any{"cutoff": pair.Cutoff, "level": i + 1, "status": pair.Status, "metrics": pair.Last}
			if !pair.Closed.IsZero() {
				item["closed_at"] = pair.Closed
			}
			if e := pair.Evaluation; e != nil {
				item["started_at"] = e.Started
				item["factor_bps"] = e.Factor
				item["reference"] = e.Reference
				item["deadline"] = e.Deadline
				item["metrics"] = e.Metrics()
				state = "validating"
			}
			candidates = append(candidates, item)
		}
		if d.Suspended || d.Winner.Generation != 0 && w.Generation == 0 {
			state = "degraded"
			group["reason"] = "suspended_or_expired"
		}
	}
	if !enabled {
		state = "disabled"
		group["reason"] = "disabled"
	} else if w.Generation != 0 {
		factor, source, state = w.Factor, "dynamic", "active"
		group["generation"] = w.Generation
		group["level"] = w.Level
		group["expires_at"] = w.Deadline
		group["reference"] = w.Reference
		group["validation"] = w.Metrics
	}
	group["candidates"] = candidates
	group["state"] = state
	group["source"] = source
	group["factor_bps"] = factor
	return group
}
