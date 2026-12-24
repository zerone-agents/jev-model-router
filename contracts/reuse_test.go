package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReuseDiscovery(t *testing.T) {
	seen := 0
	for _, c := range Catalog() {
		switch c.ID {
		case "reuse.clear":
			if c.Write || c.Role != "settings" || len(c.SideEffects) == 0 || Validate(c.ID, json.RawMessage(`{"principal":"any"}`)) == nil || !strings.Contains(string(c.OutputSchema), "generation") {
				t.Fatal(c.ID)
			}
		case "route.inspect", "records.list":
			if c.ID == "records.list" && strings.Count(string(c.OutputSchema), `"publication"`) != 2 {
				t.Fatal("missing publication outcome on records or attempts")
			}
			if !strings.Contains(string(c.OutputSchema), "selection_call_saved") {
				t.Fatal(c.ID)
			}
		case "status.get":
			if !strings.Contains(string(c.OutputSchema), "selection_calls_saved") {
				t.Fatal(c.ID)
			}
		default:
			continue
		}
		seen++
	}
	if seen != 4 {
		t.Fatal(seen)
	}
}
