package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := values[k]; return v, ok }
}
func TestConfigPrecedence(t *testing.T) {
	p := filepath.Join(t.TempDir(), "conf.json")
	os.WriteFile(p, []byte(`{"listen":"127.0.0.1:9000","decision_timeout":"2s"}`), 0600)
	c, e := LoadConfig(p, env(map[string]string{"JEV_ROUTER_LISTEN": "127.0.0.1:9001"}))
	if e != nil || c.Listen != "127.0.0.1:9001" || c.DecisionTimeout != 2*time.Second {
		t.Fatalf("%+v %v", c, e)
	}
}
func TestDistinctRequiredTokens(t *testing.T) {
	c, _ := LoadConfig("", env(nil))
	for _, v := range []map[string]string{{}, {"JEV_ROUTER_SETTINGS_TOKEN": "same", "JEV_ROUTER_INFERENCE_TOKEN": "same"}} {
		if _, e := LoadCredentials(c, env(v), os.ReadFile); e == nil {
			t.Fatal("missing/identical credentials accepted")
		}
	}
}
func TestRoleIsolation(t *testing.T) {
	c, _ := LoadConfig("", env(nil))
	creds, e := LoadCredentials(c, env(map[string]string{"JEV_ROUTER_SETTINGS_TOKEN": "settings-secret", "JEV_ROUTER_INFERENCE_TOKEN": "inference-secret"}), os.ReadFile)
	if e != nil {
		t.Fatal(e)
	}
	for _, role := range []string{"settings", "inference"} {
		p, e := Authenticate("Bearer "+role+"-secret", creds)
		if e != nil || p.Role != role {
			t.Fatal("role mismatch")
		}
	}
	if _, e := Authenticate("Bearer unknown", creds); e == nil {
		t.Fatal("invalid token accepted")
	}
}
func TestSecretNeverInErrors(t *testing.T) {
	secret := "unique-SECRET-marker"
	_, e := ResolveSecret("bad:"+secret, env(nil), os.ReadFile)
	if e == nil || strings.Contains(e.Error(), secret) {
		t.Fatal("secret exposed")
	}
	b, e := ResolveSecret("env:KEY", env(map[string]string{"KEY": secret}), os.ReadFile)
	if e != nil || string(b) != secret {
		t.Fatal("env resolution failed")
	}
}
func TestInvalidTimeoutRejected(t *testing.T) {
	if _, e := LoadConfig("", env(map[string]string{"JEV_ROUTER_IDLE_TIMEOUT": "0s"})); e == nil {
		t.Fatal("unbounded idle timeout")
	}
}

func TestDecisionBudgetConfiguration(t *testing.T) {
	c, err := LoadConfig("", env(nil))
	if err != nil || c.DecisionMaxBytes != 32000 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"decision_max_bytes":64000}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = LoadConfig(p, env(nil))
	if err != nil || c.DecisionMaxBytes != 64000 {
		t.Fatalf("file: %+v %v", c, err)
	}
	c, err = LoadConfig(p, env(map[string]string{"JEV_ROUTER_DECISION_MAX_BYTES": "96000"}))
	if err != nil || c.DecisionMaxBytes != 96000 {
		t.Fatalf("env: %+v %v", c, err)
	}
	for _, value := range []string{"0", "-1", "1.5", "invalid", "268435457"} {
		if _, err := LoadConfig("", env(map[string]string{"JEV_ROUTER_DECISION_MAX_BYTES": value})); err == nil {
			t.Errorf("accepted invalid budget %q", value)
		}
	}
}

func TestRecordRetentionConfiguration(t *testing.T) {
	c, e := LoadConfig("", env(nil))
	if e != nil || c.RecordMaxCount != 100000 || c.RetentionDays != 7 {
		t.Fatalf("defaults %+v %v", c, e)
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if e = os.WriteFile(p, []byte(`{"record_max_count":500,"retention_days":2}`), 0600); e != nil {
		t.Fatal(e)
	}
	c, e = LoadConfig(p, env(nil))
	if e != nil || c.RecordMaxCount != 500 || c.RetentionDays != 2 {
		t.Fatalf("file %+v %v", c, e)
	}
	c, e = LoadConfig(p, env(map[string]string{"JEV_ROUTER_RECORD_MAX_COUNT": "200"}))
	if e != nil || c.RecordMaxCount != 200 {
		t.Fatalf("env %+v %v", c, e)
	}
	for _, v := range []string{"0", "-1", "10000001", "abc"} {
		if _, e = LoadConfig("", env(map[string]string{"JEV_ROUTER_RECORD_MAX_COUNT": v})); e == nil {
			t.Fatalf("accepted %s", v)
		}
	}
}

func TestReuseConfig(t *testing.T) {
	c, e := LoadConfig("", env(nil))
	if e != nil || !c.Reuse.Enabled || c.Reuse.TTL != 30*time.Minute || c.Reuse.MaxEntries != 10000 {
		t.Fatal(c.Reuse, e)
	}
	p := filepath.Join(t.TempDir(), "router.json")
	if e = os.WriteFile(p, []byte(`{"reuse_enabled":false,"reuse_max_entries":5,"reuse_ttl":"3s"}`), 0600); e != nil {
		t.Fatal(e)
	}
	c, e = LoadConfig(p, env(map[string]string{"JEV_ROUTER_REUSE_TTL": "4s"}))
	if e != nil || c.Reuse.Enabled || c.Reuse.TTL != 4*time.Second || c.Reuse.MaxEntries != 5 {
		t.Fatal(c.Reuse, e)
	}
	for k, v := range map[string]string{"TTL": "0s", "ENABLED": "no", "MAX_ENTRIES": "0"} {
		if _, e = LoadConfig("", env(map[string]string{"JEV_ROUTER_REUSE_" + k: v})); e == nil {
			t.Fatal(k)
		}
	}
}

func TestDynamicCalibrationSwitch(t *testing.T) {
	cfg, err := LoadConfig("", env(nil))
	if err != nil || !cfg.DynamicCalibration {
		t.Fatal("expected enabled")
	}
	cfg, err = LoadConfig("", env(map[string]string{"JEV_ROUTER_DYNAMIC_CALIBRATION_ENABLED": "false"}))
	if err != nil || cfg.DynamicCalibration {
		t.Fatal("expected disabled")
	}
}
