package routing

import (
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/reuse"
	"strings"
	"sync"
	"time"
	"unicode"
)

type Record struct {
	QueryID                      string               `json:"query_id,omitempty"`
	TurnCount                    int                  `json:"turn_count,omitempty"`
	Reuse                        *reuse.Report        `json:"reuse,omitempty"`
	CandidateExclusions          []CandidateExclusion `json:"candidate_exclusions,omitempty"`
	CandidateExclusionsTruncated bool                 `json:"candidate_exclusions_truncated,omitempty"`
	FailureCaptureAvailable      bool                 `json:"failure_capture_available,omitempty"`
	PrivacyOutcome               PrivacyOutcome       `json:"privacy_outcome,omitempty"`
	PrivacyDurationMillis        *int64               `json:"privacy_duration_ms,omitempty"`
	PrivacyRestriction           string               `json:"privacy_restriction,omitempty"`
	PrivacyFailure               string               `json:"privacy_failure,omitempty"`
	EffectiveEffort              string               `json:"effective_effort,omitempty"`
	DecisionUsage                *DecisionUsage       `json:"decision_usage,omitempty"`
	Attempts                     []AttemptSummary     `json:"attempts,omitempty"`
	RequestID                    string               `json:"request_id"`
	ConfigVersion                int64                `json:"config_version,omitempty"`
	Mode                         string               `json:"mode,omitempty"`
	Path                         string               `json:"path,omitempty"`
	CandidateIDs                 []string             `json:"candidate_ids,omitempty"`
	ModelID                      string               `json:"model_id,omitempty"`
	DecisionMillis               int64                `json:"decision_ms"`
	RequestSummary               string               `json:"request_summary,omitempty"`
	Outcome                      string               `json:"outcome"`
	ErrorCode                    string               `json:"error_code,omitempty"`
	ErrorField                   string               `json:"error_field,omitempty"`
	CreatedAt                    time.Time            `json:"created_at"`
}
type RecordSink interface {
	Append(context.Context, Record) error
}
type Recorder struct {
	Sink    RecordSink
	Timeout time.Duration
	mu      sync.Mutex
	status  RecordStorageStatus
}

func (r *Recorder) Degraded() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status.Writes.Degraded
}

// Save is synchronous and bounded by the sink's context-aware storage operation.
// Failure is sticky until restart, ensuring intermittent loss remains visible.
func (r *Recorder) Save(record Record) {
	if r == nil || r.Sink == nil {
		return
	}
	d := r.Timeout
	if d <= 0 {
		d = 100 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	err := r.Sink.Append(ctx, record)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.Writes.observe(ctx, err, false)
}

const requestSummaryMaxRunes = 500

// RequestSummary retains bounded text from the latest user query, skipping
// reminder-only and tool-result-only continuations. Other non-text input stops
// the search so an image request cannot inherit an unrelated earlier query.
// Tool payloads and image URLs are never included. The request is unchanged.
func RequestSummary(req Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != "user" {
			continue
		}
		var texts []string
		var plain string
		var hasToolResults, hasOtherContent bool
		if json.Unmarshal(m.Content, &plain) == nil {
			texts = []string{plain}
		} else {
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(m.Content, &parts) != nil {
				return ""
			}
			for _, part := range parts {
				switch part.Type {
				case "text":
					texts = append(texts, part.Text)
				case "tool_result":
					hasToolResults = true
				default:
					hasOtherContent = true
				}
			}
		}
		original := strings.Join(texts, "\n")
		text := withoutSystemReminders(original)
		out := make([]rune, 0, requestSummaryMaxRunes)
		space := false
		for _, r := range text {
			if unicode.IsSpace(r) {
				space = len(out) > 0
				continue
			}
			if unicode.IsControl(r) {
				continue
			}
			if space {
				if len(out) == requestSummaryMaxRunes {
					return string(out)
				}
				out = append(out, ' ')
				space = false
			}
			if len(out) == requestSummaryMaxRunes {
				return strings.TrimSpace(string(out))
			}
			out = append(out, r)
		}
		if len(out) == 0 && !hasOtherContent && (hasToolResults || text != original) {
			continue
		}
		return string(out)
	}
	return ""
}

// Only balanced, exact tags mark a removable block. An unmatched opening tag
// and its remaining text stay literal, including any nested tags, so an ordinary
// user question mentioning the tag does not lose the rest of its content.
func withoutSystemReminders(text string) string {
	const open, close = "<system-reminder>", "</system-reminder>"
	var out strings.Builder
	start, blockStart, depth := 0, 0, 0
	for cursor := 0; cursor < len(text); {
		next := strings.IndexByte(text[cursor:], '<')
		if next < 0 {
			break
		}
		cursor += next
		switch {
		case strings.HasPrefix(text[cursor:], open):
			if depth == 0 {
				blockStart = cursor
			}
			depth++
			cursor += len(open)
		case depth > 0 && strings.HasPrefix(text[cursor:], close):
			depth--
			cursor += len(close)
			if depth == 0 {
				out.WriteString(text[start:blockStart])
				out.WriteByte(' ')
				start = cursor
			}
		default:
			cursor++
		}
	}
	if start == 0 {
		return text
	}
	out.WriteString(text[start:])
	return out.String()
}
