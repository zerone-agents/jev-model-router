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

func TestChatEvidenceRejectsDuplicateFinishWithoutUsage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{
			name: "dup_finish_error_then_stop_no_usage",
			frames: []string{
				`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"error","finish_reason":"stop"}]}`,
				`{"id":"c","choices":[],"usage":{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}}`,
			},
		},
		{
			name: "dup_finish_error_then_null_no_usage",
			frames: []string{
				`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"error","finish_reason":null}]}`,
				`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`{"id":"c","choices":[],"usage":{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}}`,
			},
		},
		{
			name: "dup_choices_key_no_usage",
			frames: []string{
				`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"error"}],"choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}]}`,
				`{"id":"c","choices":[],"usage":{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}}`,
			},
		},
		{
			name: "dup_usage_then_null",
			frames: []string{
				`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9999,"completion_tokens":1,"total_tokens":10000},"usage":null}`,
				`{"id":"c","choices":[],"usage":{"prompt_tokens":1111,"completion_tokens":1,"total_tokens":1112}}`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e chatEvidence
			for _, f := range tc.frames {
				e.observe(f)
			}
			if !e.invalid || e.verified(1111) != 0 {
				t.Fatalf("invalid=%v verified=%d want invalid=true verified=0", e.invalid, e.verified(1111))
			}
		})
	}
}

func TestChatEvidenceStepFunZeroPlaceholder(t *testing.T) {
	t.Run("positive", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			want   int64
			frames []string
		}{
			{
				name: "direct_capture_shape",
				want: 14,
				frames: []string{
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":14,"completion_tokens":0,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":"We","reasoning_content":"We"}}],"usage":{"prompt_tokens":14,"completion_tokens":1,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":1}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":14,"completion_tokens":9,"total_tokens":23,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":6}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[],"usage":{"prompt_tokens":14,"completion_tokens":9,"total_tokens":23,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":6}}}`,
				},
			},
			{
				name: "reasoning_with_cache_hit_and_zero_mid_frame",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":"think"}}],"usage":{"prompt_tokens":930,"completion_tokens":1,"total_tokens":931,"prompt_tokens_details":{"cached_read_tokens":768,"cached_tokens":768,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":1}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":24,"total_tokens":954,"prompt_tokens_details":{"cached_read_tokens":768,"cached_tokens":768,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":21}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":930,"completion_tokens":24,"total_tokens":954,"prompt_tokens_details":{"cached_read_tokens":768,"cached_tokens":768,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":21}}}`,
				},
			},
			{
				name: "multiple_zero_mid_frames_without_details",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"O"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{"content":"K"}}],"usage":{"prompt_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "finish_reason_null_mid_frame_ignored",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":null}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var e chatEvidence
				for _, f := range tc.frames {
					e.observe(f)
				}
				if e.invalid || !e.finished || e.verified(tc.want) != tc.want {
					t.Fatalf("invalid=%v finished=%v input=%d verified=%d want=%d", e.invalid, e.finished, e.input, e.verified(tc.want), tc.want)
				}
			})
		}
	})

	t.Run("negative", func(t *testing.T) {
		for _, tc := range []struct {
			name               string
			want               int64
			wantUnverifiedZero bool
			frames             []string
		}{
			{
				name: "zero_on_finish_frame",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":930,"completion_tokens":1,"total_tokens":931}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
				},
			},
			{
				name: "zero_after_finish_frame",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":1,"total_tokens":931}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
				},
			},
			{
				name: "zero_prompt_nonzero_completion",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":1,"total_tokens":1}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_prompt_nonzero_total",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":1}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_prompt_nonzero_cached",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":1}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_prompt_nonzero_reasoning_detail",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"completion_tokens_details":{"reasoning_tokens":1}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_with_null_completion",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":null,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_with_null_prompt",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":null,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_with_null_details",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":null}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_with_negative_detail",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":-1}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_with_dup_keys",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":999,"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_with_error_finish",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"error"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "nonzero_cross_frame_conflict",
				want: 15,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"a"}}],"usage":{"prompt_tokens":14,"completion_tokens":1,"total_tokens":15}}`,
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":2,"total_tokens":17}}`,
				},
			},
			{
				name: "cache_cross_frame_conflict",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"a"}}],"usage":{"prompt_tokens":930,"completion_tokens":1,"total_tokens":931,"prompt_tokens_details":{"cached_tokens":768}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932,"prompt_tokens_details":{"cached_tokens":100}}}`,
				},
			},
			{
				name:               "only_zero_usage_never_positive",
				wantUnverifiedZero: true,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				},
			},
			{
				name: "zero_placeholder_negative_zero_prompt",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":-0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_float_zero_prompt",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0.0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_unknown_field",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"extra":1}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
			{
				name: "zero_placeholder_case_variant_keys",
				want: 930,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":"OK"}}],"usage":{"Prompt_Tokens":0,"completion_tokens":0,"total_tokens":0}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":930,"completion_tokens":2,"total_tokens":932}}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var e chatEvidence
				for _, f := range tc.frames {
					e.observe(f)
				}
				if tc.wantUnverifiedZero {
					u := &routing.Usage{InputTokens: 0}
					e.mark(u)
					if !u.Unverified || e.verified(0) != 0 {
						t.Fatalf("expected unverified zero: invalid=%v input=%d unverified=%v", e.invalid, e.input, u.Unverified)
					}
					return
				}
				if !e.invalid || e.verified(tc.want) != 0 {
					t.Fatalf("invalid=%v verified=%d want invalid=true verified=0", e.invalid, e.verified(tc.want))
				}
			})
		}
	})
}

func TestChatEvidenceCacheZeroToPositive(t *testing.T) {
	t.Run("positive", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			want   int64
			frames []string
		}{
			{
				name: "stepfun_cache_hit_trailing_frame",
				want: 1230,
				frames: []string{
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":1230,"completion_tokens":0,"total_tokens":1230,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":"We"}}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":1}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":21,"total_tokens":1251,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":18}}}`,
					`{"id":"c","object":"chat.completion.chunk","created":1,"model":"step-5","choices":[],"usage":{"cached_tokens":1024,"prompt_tokens":1230,"completion_tokens":21,"total_tokens":1251,"prompt_tokens_details":{"cached_tokens":1024},"completion_tokens_details":{"reasoning_tokens":18}}}`,
				},
			},
			{
				name: "cache_write_zero_to_positive_within_limit",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":5,"total_tokens":1235,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":5,"total_tokens":1235,"prompt_tokens_details":{"cached_tokens":1024,"cache_write_tokens":206}}}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var e chatEvidence
				for _, f := range tc.frames {
					e.observe(f)
				}
				if e.invalid || !e.finished || e.verified(tc.want) != tc.want {
					t.Fatalf("invalid=%v finished=%v input=%d verified=%d want=%d", e.invalid, e.finished, e.input, e.verified(tc.want), tc.want)
				}
			})
		}
	})

	t.Run("negative", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			want   int64
			frames []string
		}{
			{
				name: "same_frame_alias_conflict_read",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0,"cached_read_tokens":1024}}}`,
				},
			},
			{
				name: "same_frame_alias_conflict_write",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cache_write_tokens":0,"cached_write_tokens":100}}}`,
				},
			},
			{
				name: "positive_to_zero_regression",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":1024}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0}}}`,
				},
			},
			{
				name: "nonzero_conflict_200_to_700",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":200}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":700}}}`,
				},
			},
			{
				name: "double_bump_0_to_1024_to_2048",
				want: 3000,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{"content":""}}],"usage":{"prompt_tokens":3000,"completion_tokens":1,"total_tokens":3001,"prompt_tokens_details":{"cached_tokens":0}}}`,
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3000,"completion_tokens":2,"total_tokens":3002,"prompt_tokens_details":{"cached_tokens":1024}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":3000,"completion_tokens":2,"total_tokens":3002,"prompt_tokens_details":{"cached_tokens":2048}}}`,
				},
			},
			{
				name: "multi_partition_sum_exceeds_prompt",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":300}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":1024,"cache_write_tokens":300}}}`,
				},
			},
			{
				name: "zero_to_negative",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":-1}}}`,
				},
			},
			{
				name: "zero_to_null",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":null}}}`,
				},
			},
			{
				name: "zero_to_positive_with_duplicate_keys",
				want: 1230,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0,"cached_tokens":1024}}}`,
				},
			},
			{
				name: "zero_to_positive_with_prompt_change",
				want: 1231,
				frames: []string{
					`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1230,"completion_tokens":1,"total_tokens":1231,"prompt_tokens_details":{"cached_tokens":0}}}`,
					`{"id":"c","choices":[],"usage":{"prompt_tokens":1231,"completion_tokens":1,"total_tokens":1232,"prompt_tokens_details":{"cached_tokens":1024}}}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var e chatEvidence
				for _, f := range tc.frames {
					e.observe(f)
				}
				if !e.invalid || e.verified(tc.want) != 0 {
					t.Fatalf("invalid=%v verified=%d want invalid=true verified=0", e.invalid, e.verified(tc.want))
				}
			})
		}
	})
}
