package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func TestNativeCachedToolsBypassCalibration(t *testing.T) {
	target := nativeMessagesTarget()
	target.Provider.ID = "provider"
	target.Provider.BaseURL = "https://example.org/v1"
	target.Model.ProviderID = target.Provider.ID
	target.Model.Enabled = true
	target.Model.Capabilities = routing.Capabilities{ContextLimit: 256000, Tools: true}
	state := routing.Snapshot{Models: []routing.Model{target.Model}, Providers: []routing.Provider{target.Provider}}
	key := routing.CalibrationKey(target, routing.NativeContextEstimatorVersion)
	leaf := cal.Scope{Profile: "tools", Bucket: "short"}
	book := cal.NewBook(256000, cal.Base)
	book.Leaves[leaf.Key()] = &cal.Destination{Leaf: leaf, Winner: cal.Policy{Generation: 1, Level: 3, Deadline: time.Now().Add(time.Hour), Factor: 12000}}
	rt := cal.NewRuntime(true, map[cal.Key]*cal.Book{key: book}, true)
	planner := routing.Planner{Calibration: rt}
	for _, marker := range []string{"", `,"cache_control":{"type":"ephemeral"}`} {
		p, err := PrepareMessages([]byte(`{"model":"auto","max_tokens":2048,"messages":[{"role":"user","content":"` + strings.Repeat("a", 5000) + `"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}` + marker + `}]}`))
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planner.PlanPreparedWithEstimate(context.Background(), state, p.Projection(), p.Check, p.Estimate)
		if err != nil || len(plan.CapacityChecks) != 1 {
			t.Fatal(err, plan.CandidateIDs)
		}
		u, f := plan.UsageFeedback(rt.View(), "q", "r", 1600, false)
		if marker == "" && (f == nil || u.Source != "dynamic") {
			t.Fatalf("uncached control: %+v", u)
		}
		if marker != "" && (f != nil || u.Source != "base" || u.Estimated != u.Adjusted) {
			t.Fatalf("cached tools: %+v", u)
		}
	}
}
