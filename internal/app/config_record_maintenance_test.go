package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecordMaintenanceTimeoutConfiguration(t *testing.T) {
	cfg, err := LoadConfig("", env(nil))
	if err != nil || cfg.RecordMaintenanceTimeout != 5*time.Second || cfg.RecordTimeout != 100*time.Millisecond {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	path := filepath.Join(t.TempDir(), "conf.json")
	if err := os.WriteFile(path, []byte(`{"record_timeout":"20ms","record_maintenance_timeout":"3s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(path, env(nil))
	if err != nil || cfg.RecordMaintenanceTimeout != 3*time.Second || cfg.RecordTimeout != 20*time.Millisecond {
		t.Fatalf("file settings: %+v %v", cfg, err)
	}
	cfg, err = LoadConfig(path, env(map[string]string{"JEV_ROUTER_RECORD_MAINTENANCE_TIMEOUT": "8s"}))
	if err != nil || cfg.RecordMaintenanceTimeout != 8*time.Second || cfg.RecordTimeout != 20*time.Millisecond {
		t.Fatalf("independent environment override: %+v %v", cfg, err)
	}
	for _, value := range []string{"0s", "-1s", "invalid"} {
		if _, err := LoadConfig("", env(map[string]string{"JEV_ROUTER_RECORD_MAINTENANCE_TIMEOUT": value})); err == nil {
			t.Errorf("accepted maintenance timeout %q", value)
		}
	}
}
