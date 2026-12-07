package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Reject the nonstandard switches like the Google OpenAI-compatible endpoint,
// and inspect the actual wire body rather than just the prepared SDK request.
func alwaysOnServer(t *testing.T, effort string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body["chat_template_kwargs"] != nil || body["enable_thinking"] != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":400,"message":"Invalid JSON payload received. Unknown name \"chat_template_kwargs\": Cannot find field.","status":"INVALID_ARGUMENT"}}`)
			return
		}
		var gotEffort string
		_ = json.Unmarshal(body["reasoning_effort"], &gotEffort)
		if gotEffort != effort {
			t.Errorf("effort changed: got %q want %q", gotEffort, effort)
		}
		if string(body["stream"]) == "true" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		} else {
			fmt.Fprint(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
		}
	}))
}

func TestAlwaysOnThinkingChatWire(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, controls := range []string{
			`"chat_template_kwargs":{"enable_thinking":true}`,
			`"enable_thinking":true`,
			`"reasoning_effort":"high"`,
			`"chat_template_kwargs":{"enable_thinking":true},"reasoning_effort":"high"`,
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", streaming, controls), func(t *testing.T) {
				r := req(t, `{"model":"fast","messages":[{"role":"user","content":"hi"}],`+controls+`}`)
				r.Stream = streaming
				before, _ := json.Marshal(r)
				var calls atomic.Int32
				s := alwaysOnServer(t, routing.ExplicitEffort(r), &calls)
				defer s.Close()
				target := target(s.URL)
				// The configured policy must work without model-name guessing.
				target.Model.UpstreamName = "future-always-thinking-model"
				target.Provider.ThinkingFormat = "always_on"
				if err := Check(target, r); err != nil {
					t.Fatal(err)
				}
				if err := PrepareCheck(r)(target); err != nil {
					t.Fatal(err)
				}
				if streaming {
					stream, err := generator(t).Stream(context.Background(), target, r)
					if err != nil {
						t.Fatal(err)
					}
					defer stream.Close()
					finished := false
					for {
						event, err := stream.Next(context.Background())
						if err == io.EOF {
							break
						}
						if err != nil {
							t.Fatal(err)
						}
						for _, choice := range event.Choices {
							finished = finished || (choice.FinishReason != nil && *choice.FinishReason == "stop")
						}
					}
					if !finished {
						t.Fatal("missing stream completion")
					}
				} else if _, err := generator(t).Complete(context.Background(), target, r); err != nil {
					t.Fatal(err)
				}
				after, _ := json.Marshal(r)
				if !reflect.DeepEqual(before, after) || calls.Load() != 1 {
					t.Fatalf("request mutated or unexpected calls=%d", calls.Load())
				}
			})
		}
	}
}

func TestAlwaysOnThinkingRejectsDisableBeforeSend(t *testing.T) {
	var calls atomic.Int32
	s := alwaysOnServer(t, "", &calls)
	defer s.Close()
	target := target(s.URL)
	target.Provider.ThinkingFormat = "always_on"
	for _, controls := range []string{
		`"chat_template_kwargs":{"enable_thinking":false}`,
		`"enable_thinking":false`,
		`"reasoning_effort":"none"`,
		`"chat_template_kwargs":{"enable_thinking":true},"reasoning_effort":"none"`,
		`"chat_template_kwargs":{"enable_thinking":false},"reasoning_effort":"high"`,
	} {
		r := req(t, `{"model":"fast","messages":[{"role":"user","content":"hi"}],`+controls+`}`)
		for _, err := range []error{Check(target, r), PrepareCheck(r)(target)} {
			var failure *routing.Error
			if !errors.As(err, &failure) || failure.Code != "unsupported_request" {
				t.Errorf("controls=%s error=%v", controls, err)
			}
		}
		if _, err := generator(t).Complete(context.Background(), target, r); err == nil {
			t.Errorf("disable accepted: %s", controls)
		}
		if _, err := generator(t).Stream(context.Background(), target, r); err == nil {
			t.Errorf("stream disable accepted: %s", controls)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("unsupported controls reached upstream %d times", calls.Load())
	}
}

type thinkingFormatDecider struct{ calls int }

func (d *thinkingFormatDecider) Choose(_ context.Context, _ routing.DecisionConfig, in routing.DecisionInput) (routing.Decision, error) {
	d.calls++
	return routing.Decision{ModelID: in.Candidates[0].ID, Effort: "high"}, nil
}

func TestAlwaysOnThinkingAutoSelection(t *testing.T) {
	var calls atomic.Int32
	s := alwaysOnServer(t, "high", &calls)
	defer s.Close()
	target := target(s.URL)
	target.Provider.ThinkingFormat = "always_on"
	target.Model.Capabilities.Reasoning = []routing.ReasoningCombination{{Effort: "low"}, {Effort: "high"}}
	other := target.Model
	other.ID = "other"
	snapshot := routing.Snapshot{Providers: []routing.Provider{target.Provider}, Models: []routing.Model{target.Model, other}, Decision: routing.DecisionConfig{Model: "decision"}}
	r := req(t, `{"model":"auto","messages":[{"role":"user","content":"hi"}],"chat_template_kwargs":{"enable_thinking":true}}`)
	decider := &thinkingFormatDecider{}
	planner := routing.Planner{Decider: decider, PrepareCheck: PrepareCheck}
	plan, err := planner.Plan(context.Background(), snapshot, r)
	if err != nil || plan.Path != "jev_choice" || plan.EffectiveEffort != "high" || decider.calls != 1 {
		t.Fatalf("plan=%+v err=%v calls=%d", plan, err, decider.calls)
	}
	executor := routing.Executor{Generator: generator(t)}
	if _, err := executor.Complete(context.Background(), plan, r); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || r.Options["reasoning_effort"] != nil || r.Options["chat_template_kwargs"] == nil {
		t.Fatal("unexpected calls or original controls mutated")
	}
}

func TestAlwaysOnThinkingMessages(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			var calls atomic.Int32
			s := alwaysOnServer(t, "high", &calls)
			defer s.Close()
			target := target(s.URL)
			target.Provider.ThinkingFormat = "always_on"
			body := fmt.Sprintf(`{"model":"fast","max_tokens":1024,"stream":%t,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`, streaming)
			p, err := PrepareMessages(json.RawMessage(body))
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Check(target); err != nil {
				t.Fatal(err)
			}
			g := generator(t).(*bifrostGenerator)
			if streaming {
				stream, err := g.StreamMessages(context.Background(), target, p)
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				finished := false
				for {
					event, err := stream.Next(context.Background())
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					finished = finished || event.Type == "message_stop"
				}
				if !finished {
					t.Fatal("missing Messages completion")
				}
			} else if _, err := g.CompleteMessages(context.Background(), target, p); err != nil {
				t.Fatal(err)
			}
			if string(p.body) != body || calls.Load() != 1 {
				t.Fatal("original Messages body mutated or unexpected call count")
			}
			disabled, err := PrepareMessages(json.RawMessage(`{"model":"fast","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`))
			if err != nil {
				t.Fatal(err)
			}
			if err := disabled.Check(target); err == nil {
				t.Fatal("disabled Messages thinking accepted")
			}
		})
	}
}
