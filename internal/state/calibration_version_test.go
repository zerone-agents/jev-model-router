package state

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/management"
)

func TestLegacyCalibrationRemainsReadableAndInactiveAcrossWrites(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	bodies := []struct{ cap, body string }{
		{"providers.put", `{"id":"p","base_url":"https://example.com/v1","secret_ref":"env:KEY"}`},
		{"models.put", `{"id":"a","provider_id":"p","upstream_name":"upstream","description":"text","location":"cloud","enabled":true,"capabilities":{"context_limit":256000,"tools":false,"images":false,"structured_output":false},"context_calibration":{"factor_bps":12500,"binding":{"provider_id":"p","upstream_name":"upstream","endpoint":"https://example.com/v1","protocol":"openai","estimator_version":"semantic_bytes_v1","coverage":"text_only"}}}`},
	}
	for _, c := range bodies {
		cfg, _ := s.Snapshot(context.Background())
		if _, err = s.Apply(context.Background(), "s", management.Call{CapabilityID: c.cap, Input: json.RawMessage(c.body), ExpectedVersion: &cfg.Version, IdempotencyKey: c.cap}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.db.Exec(`UPDATE models SET body=replace(body,'semantic_bytes_v1','retired_estimator')`); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Models[0]
	if m.ContextCalibration == nil || m.ContextCalibration.Binding.EstimatorVersion != "retired_estimator" {
		t.Fatal("stored evidence lost")
	}
	b, _ := json.Marshal(m)
	if _, err = s.Apply(context.Background(), "s", management.Call{CapabilityID: "models.put", Input: b, ExpectedVersion: &cfg.Version, IdempotencyKey: "stale"}, nil); err == nil {
		t.Fatal("old estimator explicitly reactivated")
	}
	if _, err = s.Apply(context.Background(), "s", management.Call{CapabilityID: "prompt.put", Input: json.RawMessage(`{"text":"new prompt"}`), ExpectedVersion: &cfg.Version, IdempotencyKey: "unrelated"}, nil); err != nil {
		t.Fatal("old inactive evidence blocked unrelated write", err)
	}
}
