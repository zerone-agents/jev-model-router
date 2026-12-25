package routing

import (
	"context"
	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
)

type RetryContext struct {
	ModelID        string `json:"model_id"`
	Code           string `json:"code"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	UpstreamCode   string `json:"upstream_code,omitempty"`
}
type PlanOptions struct {
	Calibration      *cal.Snapshot
	Turn             *reuse.Turn
	CheckEffort      func(Target, string) error
	PrivacyChecked   bool
	LocalOnly        bool
	ExcludedModelIDs []string
	Retry            *RetryContext
}

func (p *Planner) PlanWithOptions(ctx context.Context, s Snapshot, r Request, check func(Target) error, estimate PreparedEstimate, options PlanOptions) (Plan, error) {
	return p.plan(ctx, s, r, check, check != nil, estimate, options)
}
