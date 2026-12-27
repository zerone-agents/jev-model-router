package management

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/zerone-agents/jev-model-router/contracts"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"sort"
	"strings"
	"sync"
	"time"
)

type ConfigStore interface {
	Snapshot(context.Context) (routing.Snapshot, error)
	Apply(context.Context, string, Call, func(routing.Snapshot) error) (Result, error)
}
type Handler func(context.Context, string, Call) (Result, error)
type Service struct {
	CalibrationStatus      func() map[string]any
	Reuse                  *reuse.Cache
	Fallback               map[string]any
	Health                 *routing.HealthGate
	store                  ConfigStore
	validate               func(routing.Snapshot) error
	mu                     sync.RWMutex
	handlers               map[string]Handler
	RecordsDegraded        func() bool
	RecordStorageStatus    func() routing.RecordStorageStatus
	FailureCaptureDegraded func() bool
	ResolveSecret          func(string) ([]byte, error)
}

func New(store ConfigStore, validate func(routing.Snapshot) error) *Service {
	return &Service{store: store, validate: validate, handlers: map[string]Handler{}}
}
func Success(data any, now time.Time) Result {
	b, _ := json.Marshal(data)
	return Result{OK: true, Data: b, Warnings: []string{}, Meta: Meta{OperationID: rand.Text(), Timestamp: now.UTC().Format(time.RFC3339Nano), SchemaVersion: "1"}}
}
func Failure(err error) Result {
	var known *routing.Error
	if !errors.As(err, &known) {
		known = &routing.Error{Code: "internal_error", Message: "operation failed"}
	}
	r := Success(nil, time.Now())
	r.OK = false
	r.Data = nil
	r.Error = known
	return r
}
func (s *Service) Register(id string, h func(context.Context, string, Call) (Result, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[id] = h
}
func (s *Service) Catalog() []contracts.Capability {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []contracts.Capability
	for _, c := range contracts.Catalog() {
		if s.handlers[c.ID] != nil || builtin(c.ID) {
			c.Availability = "available"
			out = append(out, c)
		}
	}
	return out
}
func builtin(id string) bool {
	return id == "status.get" || strings.HasPrefix(id, "providers.") || strings.HasPrefix(id, "models.") && id != "models.test" || strings.HasPrefix(id, "decision.") || strings.HasPrefix(id, "prompt.") || strings.HasPrefix(id, "privacy.")
}
func (s *Service) Execute(ctx context.Context, principal string, c Call) (Result, error) {
	s.mu.RLock()
	h := s.handlers[c.CapabilityID]
	s.mu.RUnlock()
	if h != nil {
		if contracts.Validate(c.CapabilityID, c.Input) != nil {
			if c.CapabilityID == "route.inspect" {
				if err := routing.ValidateChatSchema(c.Input); err != nil {
					return Result{}, err
				}
			}
			return Result{}, routing.Fail("invalid_request", "invalid capability input")
		}
		return h(ctx, principal, c)
	}
	if !builtin(c.CapabilityID) {
		return Result{}, routing.Fail("not_found", "capability unavailable")
	}
	if strings.HasSuffix(c.CapabilityID, ".put") || strings.HasSuffix(c.CapabilityID, ".delete") {
		return s.store.Apply(ctx, principal, c, s.validate)
	}
	if contracts.Validate(c.CapabilityID, c.Input) != nil {
		return Result{}, routing.Fail("invalid_request", "invalid capability input")
	}
	cfg, e := s.store.Snapshot(ctx)
	if e != nil {
		return Result{}, e
	}
	var input struct {
		ID       string `json:"id"`
		Cursor   string `json:"cursor"`
		Limit    int    `json:"limit"`
		Sort     string `json:"sort"`
		Offset   *int   `json:"offset"`
		Query    string `json:"query"`
		Language string `json:"language"`
	}
	json.Unmarshal(c.Input, &input)
	if input.Offset != nil && input.Cursor != "" {
		return Result{}, routing.Fail("invalid_request", "offset and cursor cannot be combined")
	}
	var resource any
	healthWarning := false
	switch c.CapabilityID {
	case "status.get":
		n := 0
		healthy := 0
		healthAvailable := s.Health != nil
		needsDecision := false
		for _, m := range cfg.Models {
			if m.Enabled {
				n++
				if s.Health != nil {
					view, _ := s.modelView(ctx, cfg, m)
					model := view.(modelView)
					if model.Health == nil {
						healthAvailable = false
					} else if model.Health.State == health.Healthy {
						healthy++
					}
				}
				if len(modelEffortLevels(cfg, m)) > 1 {
					needsDecision = true
				}
			}
		}
		degraded := false
		var recordStorage *routing.RecordStorageStatus
		if s.RecordStorageStatus != nil {
			status := s.RecordStorageStatus()
			recordStorage = &status
			degraded = status.Writes.Degraded
		} else if s.RecordsDegraded != nil {
			degraded = s.RecordsDegraded()
		}
		captureDegraded := s.FailureCaptureDegraded != nil && s.FailureCaptureDegraded()
		data := map[string]any{"failure_capture_degraded": captureDegraded, "version": cfg.Version, "ready": n > 0 && ((n == 1 && !needsDecision) || cfg.Decision.Model != ""), "enabled_models": n, "records_degraded": degraded, "auto_fallback": s.Fallback}
		if s.CalibrationStatus != nil {
			data["dynamic_calibration"] = s.CalibrationStatus()
		}
		if s.Reuse != nil {
			data["reuse"] = s.Reuse.Stats()
		}
		if recordStorage != nil {
			data["record_storage"] = *recordStorage
		}
		if healthAvailable {
			data["healthy_models"] = healthy
		}
		result := Success(data, time.Now())
		if s.Health != nil && (!healthAvailable || s.Health.Service.Warning()) {
			result.Warnings = append(result.Warnings, "health_degraded")
		}
		if captureDegraded {
			result.Warnings = append(result.Warnings, "failure_capture_degraded")
		}
		if degraded {
			result.Warnings = append(result.Warnings, "records_degraded")
		}
		if recordStorage != nil && recordStorage.Maintenance.Degraded {
			result.Warnings = append(result.Warnings, "record_maintenance_degraded")
		}
		return result, nil
	case "privacy.get":
		return Success(map[string]any{"version": cfg.Version, "enabled": cfg.Privacy.Enabled}, time.Now()), nil
	case "privacy.prompt.get":
		return Success(map[string]any{"version": cfg.Version, "text": cfg.Privacy.Prompt}, time.Now()), nil
	case "prompt.get":
		return Success(map[string]any{"version": cfg.Version, "text": cfg.Prompt}, time.Now()), nil
	case "decision.get":
		resource = cfg.Decision
	case "providers.get":
		for _, p := range cfg.Providers {
			if p.ID == input.ID {
				var masked any
				if s.ResolveSecret != nil {
					if key, err := s.ResolveSecret(p.SecretRef); err == nil && len(key) > 0 {
						prefix := []rune(string(key))
						// Keep short credentials fully masked.
						if len(prefix) > 8 {
							masked = string(prefix[:4]) + "***"
						} else {
							masked = "***"
						}
					}
				}
				endpoint := strings.TrimRight(p.BaseURL, "/") + "/chat/completions"
				switch p.EffectiveProtocol() {
				case routing.ProtocolAnthropic:
					endpoint = strings.TrimRight(p.BaseURL, "/") + "/messages"
				case routing.ProtocolOpenAIResponses:
					endpoint = strings.TrimRight(p.BaseURL, "/") + "/responses"
				}
				result := Success(map[string]any{"version": cfg.Version, "resource": p, "api_key_masked": masked, "endpoint": endpoint}, time.Now())
				if masked == nil {
					result.Warnings = append(result.Warnings, "provider_credential_unavailable")
				}
				return result, nil
			}
		}
	case "models.get":
		for _, m := range cfg.Models {
			if m.ID == input.ID {
				resource, healthWarning = s.modelView(ctx, cfg, m)
			}
		}
	case "providers.list", "models.list":
		items := []any{}
		type item struct {
			id string
			v  any
		}
		all := []item{}
		if c.CapabilityID == "providers.list" {
			for _, p := range cfg.Providers {
				all = append(all, item{p.ID, p})
			}
		} else {
			for _, m := range cfg.Models {
				if !modelMatches(m, input.Query, input.Language) {
					continue
				}
				key := m.ID
				if input.Sort == "enabled_first" {
					prefix := "1:"
					if m.Enabled {
						prefix = "0:"
					}
					key = prefix + m.ID
				}
				all = append(all, item{key, m})
			}
		}
		sort.Slice(all, func(i, j int) bool { return all[i].id < all[j].id })
		limit := input.Limit
		if limit == 0 {
			limit = 50
		}
		next := ""
		last := ""
		for index, x := range all {
			if input.Offset != nil && index < *input.Offset {
				continue
			}
			if x.id <= input.Cursor {
				continue
			}
			if len(items) == limit {
				next = last
				break
			}
			if m, ok := x.v.(routing.Model); ok {
				v, warn := s.modelView(ctx, cfg, m)
				items = append(items, v)
				healthWarning = healthWarning || warn
			} else {
				items = append(items, x.v)
			}
			last = x.id
		}
		data := map[string]any{"version": cfg.Version, "items": items, "next_cursor": next}
		if c.CapabilityID == "models.list" {
			data["total"] = len(all)
		}
		result := Success(data, time.Now())
		if healthWarning {
			result.Warnings = append(result.Warnings, "health_degraded")
		}
		return result, nil
	}
	if resource == nil {
		return Result{}, routing.Fail("not_found", "resource not found")
	}
	result := Success(map[string]any{"version": cfg.Version, "resource": resource}, time.Now())
	if healthWarning {
		result.Warnings = append(result.Warnings, "health_degraded")
	}
	return result, nil
}

// Search the fields and labels shown in the model list before pagination.
func modelMatches(m routing.Model, query, language string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	status := "Disabled"
	if m.Enabled {
		status = "Enabled"
	}
	tools, images, structured, empty := "Tools", "Images", "Structured output", "No description yet"
	if language == "zh" {
		status = "已禁用"
		if m.Enabled {
			status = "已启用"
		}
		tools, images, structured, empty = "工具", "图片", "结构化输出", "暂无描述"
	}
	description := m.Description
	if description == "" {
		description = empty
	}
	fields := []string{m.ID, m.ProviderID + " / " + m.UpstreamName, description, m.Location, status}
	if m.Capabilities.Tools {
		fields = append(fields, tools)
	}
	if m.Capabilities.Images {
		fields = append(fields, images)
	}
	if m.Capabilities.StructuredOutput {
		fields = append(fields, structured)
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), query) {
			return true
		}
	}
	return false
}
