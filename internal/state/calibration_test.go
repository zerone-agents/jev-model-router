package state_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/state"
)

func calibrationModel(id string) map[string]any {
	return map[string]any{"id": id, "provider_id": "p", "upstream_name": "upstream", "description": "text", "location": "cloud", "enabled": true,
		"capabilities":        map[string]any{"context_limit": 256000, "tools": true, "images": true, "structured_output": true},
		"context_calibration": map[string]any{"factor_bps": 12500, "binding": map[string]any{"provider_id": "p", "upstream_name": "upstream", "endpoint": "https://example.com/v1", "protocol": "openai", "estimator_version": "semantic_bytes_v1", "coverage": "text_only"}}}
}
func calibrationPut(t *testing.T, s *state.Store, capability string, input any) error {
	t.Helper()
	version := snap(t, s).Version
	b, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Apply(context.Background(), "settings", management.Call{CapabilityID: capability, Input: b, ExpectedVersion: &version, IdempotencyKey: fmt.Sprintf("write-%d", version)}, nil)
	return err
}
func calibrationRead(t *testing.T, s *state.Store, id string) map[string]any {
	t.Helper()
	for _, m := range snap(t, s).Models {
		if m.ID == id {
			b, _ := json.Marshal(m)
			var out map[string]any
			json.Unmarshal(b, &out)
			return out
		}
	}
	t.Fatal("missing model")
	return nil
}
func TestCalibrationPersistenceAndBinding(t *testing.T) {
	s := open(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(calibrationPut(t, s, "providers.put", map[string]any{"id": "p", "base_url": "https://example.com/v1/", "secret_ref": "env:KEY"}))
	m := calibrationModel("a")
	must(calibrationPut(t, s, "models.put", m))
	original := calibrationRead(t, s, "a")["context_calibration"]
	if original == nil {
		t.Fatal("calibration lost on save")
	}
	for _, proxy := range []any{"http://mihomo:7890", "socks5://other:1080", nil} {
		must(calibrationPut(t, s, "providers.put", map[string]any{"id": "p", "base_url": "https://example.com/v1", "secret_ref": "env:KEY", "proxy_url": proxy}))
		if !reflect.DeepEqual(original, calibrationRead(t, s, "a")["context_calibration"]) {
			t.Fatal("proxy-only edit invalidated calibration")
		}
	}
	delete(m, "context_calibration")
	m["description"] = "changed"
	must(calibrationPut(t, s, "models.put", m))
	if !reflect.DeepEqual(original, calibrationRead(t, s, "a")["context_calibration"]) {
		t.Fatal("description edit lost calibration")
	}
	must(calibrationPut(t, s, "providers.put", map[string]any{"id": "p", "base_url": "https://example.com/v1", "secret_ref": "env:ROTATED", "thinking_format": "top_level"}))
	must(calibrationPut(t, s, "prompt.put", map[string]any{"text": "updated"}))
	if !reflect.DeepEqual(original, calibrationRead(t, s, "a")["context_calibration"]) {
		t.Fatal("unrelated edit invalidated calibration")
	}
	m["context_calibration"] = original
	m["upstream_name"] = "new-upstream"
	before := snap(t, s)
	if calibrationPut(t, s, "models.put", m) == nil {
		t.Fatal("stale binding accepted")
	}
	if !reflect.DeepEqual(before, snap(t, s)) {
		t.Fatal("rejected write mutated configuration")
	}
	delete(m, "context_calibration")
	must(calibrationPut(t, s, "models.put", m))
	if calibrationRead(t, s, "a")["context_calibration"] != nil {
		t.Fatal("upstream change retained old calibration")
	}
}
func TestCalibrationProviderChangesInvalidateAtomically(t *testing.T) {
	for _, field := range []string{"base_url", "protocol"} {
		t.Run(field, func(t *testing.T) {
			s := open(t)
			p := map[string]any{"id": "p", "base_url": "https://example.com/v1", "secret_ref": "env:KEY"}
			if err := calibrationPut(t, s, "providers.put", p); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "b"} {
				if err := calibrationPut(t, s, "models.put", calibrationModel(id)); err != nil {
					t.Fatal(err)
				}
			}
			before := snap(t, s)
			if field == "base_url" {
				p[field] = "https://new.example/v1"
			} else {
				p[field] = "anthropic"
			}
			b, _ := json.Marshal(p)
			c := management.Call{CapabilityID: "providers.put", Input: b, ExpectedVersion: &before.Version, IdempotencyKey: "changed"}
			_, err := s.Apply(context.Background(), "settings", c, func(candidate routing.Snapshot) error {
				for _, m := range candidate.Models {
					raw, _ := json.Marshal(m)
					var v map[string]any
					json.Unmarshal(raw, &v)
					if v["context_calibration"] != nil {
						t.Fatal("validation saw stale calibration")
					}
				}
				return fmt.Errorf("abort transaction")
			})
			if err == nil || !reflect.DeepEqual(before, snap(t, s)) {
				t.Fatal("invalidation escaped failed transaction")
			}
			if _, err = s.Apply(context.Background(), "settings", c, nil); err != nil {
				t.Fatal(err)
			}
			if snap(t, s).Version != before.Version+1 {
				t.Fatal("invalidation not versioned once")
			}
			for _, id := range []string{"a", "b"} {
				if calibrationRead(t, s, id)["context_calibration"] != nil {
					t.Fatal("provider change retained calibration")
				}
			}
			if _, err = s.Apply(context.Background(), "settings", c, nil); err != nil || snap(t, s).Version != before.Version+1 {
				t.Fatal("invalidation replay failed", err)
			}
		})
	}
}

func TestCalibrationReplacementAndRemoval(t *testing.T) {
	for _, change := range []string{"provider_id", "null"} {
		t.Run(change, func(t *testing.T) {
			s := open(t)
			for _, id := range []string{"p", "q"} {
				if err := calibrationPut(t, s, "providers.put", map[string]any{"id": id, "base_url": "https://example.com/v1", "secret_ref": "env:KEY"}); err != nil {
					t.Fatal(err)
				}
			}
			m := calibrationModel("a")
			if err := calibrationPut(t, s, "models.put", m); err != nil {
				t.Fatal(err)
			}
			if change == "provider_id" {
				m[change] = "q"
				delete(m, "context_calibration")
			} else {
				m["context_calibration"] = nil
			}
			if err := calibrationPut(t, s, "models.put", m); err != nil {
				t.Fatal(err)
			}
			if calibrationRead(t, s, "a")["context_calibration"] != nil {
				t.Fatal("calibration survived removal or model provider change")
			}
		})
	}
}
func TestCalibrationValidation(t *testing.T) {
	for _, factor := range []any{9999, 40001, 12500.5, "12500", nil, 10000, 40000, json.Number("12500.0"), json.Number("1.25e4")} {
		t.Run(fmt.Sprint(factor), func(t *testing.T) {
			s := open(t)
			if err := calibrationPut(t, s, "providers.put", map[string]any{"id": "p", "base_url": "https://example.com/v1", "secret_ref": "env:KEY"}); err != nil {
				t.Fatal(err)
			}
			m := calibrationModel("a")
			m["context_calibration"].(map[string]any)["factor_bps"] = factor
			before := snap(t, s)
			err := calibrationPut(t, s, "models.put", m)
			valid := factor == 10000 || factor == 40000 || factor == json.Number("12500.0") || factor == json.Number("1.25e4")
			if (err == nil) != valid {
				t.Fatalf("factor %v: %v", factor, err)
			}
			if !valid && !reflect.DeepEqual(before, snap(t, s)) {
				t.Fatal("invalid factor mutated state")
			}
		})
	}
	for _, field := range []string{"provider_id", "upstream_name", "endpoint", "protocol", "estimator_version", "coverage"} {
		t.Run(field, func(t *testing.T) {
			s := open(t)
			if err := calibrationPut(t, s, "providers.put", map[string]any{"id": "p", "base_url": "https://example.com/v1", "secret_ref": "env:KEY"}); err != nil {
				t.Fatal(err)
			}
			m := calibrationModel("a")
			m["context_calibration"].(map[string]any)["binding"].(map[string]any)[field] = "stale"
			before := snap(t, s)
			if calibrationPut(t, s, "models.put", m) == nil || !reflect.DeepEqual(before, snap(t, s)) {
				t.Fatal("stale evidence accepted or state mutated")
			}
		})
	}
}
