package provider

import (
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/health"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type observationStore struct {
	writes int
	last   health.Record
}

func TestBudgetDeadlineDoesNotChangeHealth(t *testing.T) {
	store := &observationStore{}
	service := health.New(store, health.DefaultPolicy(), nil)
	g := &bifrostGenerator{health: service}
	target := routing.Target{Prepared: &preparedCredential{id: "budget"}}
	failed := g.observe(target)
	failed(context.Background(), io.ErrUnexpectedEOF)
	if err := service.Wait(context.Background(), "budget"); err != nil {
		t.Fatal(err)
	}
	if store.writes != 1 || len(store.last.FailureTimes) != 1 {
		t.Fatal("setup")
	}
	before := store.last
	ctx, cancel := routing.WithRequestBudget(context.Background(), time.Now().Add(time.Millisecond))
	defer cancel()
	done := g.observe(target)
	<-ctx.Done()
	done(ctx, context.DeadlineExceeded)
	done(context.Background(), nil)
	if store.writes != 1 || len(store.last.FailureTimes) != len(before.FailureTimes) || store.last.State != before.State {
		t.Fatalf("budget altered health: %+v", store.last)
	}
}

func (*observationStore) LoadHealthKey(context.Context) ([32]byte, error)     { return [32]byte{1}, nil }
func (*observationStore) LoadHealth(context.Context) ([]health.Record, error) { return nil, nil }
func (s *observationStore) SaveHealth(_ context.Context, r health.Record) error {
	s.writes++
	s.last = r
	return nil
}

type eventSource struct {
	events []routing.Event
	err    error
}

func (s *eventSource) Next(context.Context) (routing.Event, error) {
	if len(s.events) > 0 {
		e := s.events[0]
		s.events = s.events[1:]
		return e, nil
	}
	return routing.Event{}, s.err
}
func (*eventSource) Close() error { return nil }
func TestHealthStreamTerminalObservation(t *testing.T) {
	for _, mode := range []string{"success", "truncated", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			store := &observationStore{}
			service := health.New(store, health.DefaultPolicy(), nil)
			g := &bifrostGenerator{health: service}
			cred := &preparedCredential{id: "target"}
			target := routing.Target{Prepared: cred}
			source := &eventSource{err: io.EOF}
			stop := "stop"
			if mode == "success" {
				source.events = []routing.Event{{Choices: []routing.Choice{{FinishReason: &stop}}}}
			}
			s := &observedChat{source: source, ctx: context.Background(), done: g.observe(target)}
			if mode != "cancelled" {
				for {
					_, e := s.Next(context.Background())
					if e != nil {
						break
					}
				}
			}
			s.Close()
			s.Close()
			if err := service.Wait(context.Background(), "target"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "success":
				if store.writes != 1 || store.last.State != health.Healthy {
					t.Fatalf("success %+v", store)
				}
			case "truncated":
				if store.writes != 1 || len(store.last.FailureTimes) != 1 {
					t.Fatalf("truncated %+v", store)
				}
			case "cancelled":
				if store.writes != 0 {
					t.Fatal("cancellation counted")
				}
			}
		})
	}
}

type blockedHealthStore struct {
	observationStore
	started chan struct{}
	release chan struct{}
}

func (s *blockedHealthStore) SaveHealth(ctx context.Context, r health.Record) error {
	if s.writes == 0 {
		close(s.started)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.observationStore.SaveHealth(ctx, r)
}

type failedMessageSource struct{}

func (failedMessageSource) Next(context.Context) (MessageEvent, error) {
	return MessageEvent{}, io.ErrUnexpectedEOF
}
func (failedMessageSource) Close() error { return nil }

type responsesEventSource struct {
	events []ResponsesEvent
	err    error
}

func (s *responsesEventSource) Next(context.Context) (ResponsesEvent, error) {
	if len(s.events) > 0 {
		e := s.events[0]
		s.events = s.events[1:]
		return e, nil
	}
	return ResponsesEvent{}, s.err
}
func (*responsesEventSource) Close() error { return nil }

func newObservedNativeResponses(t *testing.T, sse, secret string) (ResponsesStream, routing.Target, *observationStore, *health.Service) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	t.Cleanup(srv.Close)
	g, err := New(func(string) ([]byte, error) { return []byte(secret), nil })
	if err != nil {
		t.Fatalf("New generator failed: %v", err)
	}
	bg := g.(*bifrostGenerator)
	t.Cleanup(func() { _ = bg.Close() })
	var key [32]byte
	key[0] = 1
	store := &observationStore{}
	service := health.New(store, health.DefaultPolicy(), nil)
	bg.SetHealth(service)
	target, err := bg.Preparer(key)(context.Background(), responsesTarget(srv.URL+"/v1"))
	if err != nil {
		t.Fatalf("Preparer failed: %v", err)
	}
	t.Cleanup(func() { _ = target.Prepared.Close() })
	prep, err := PrepareResponses(json.RawMessage(`{"model":"public-resp","input":"hi","stream":true}`))
	if err != nil {
		t.Fatalf("PrepareResponses failed: %v", err)
	}
	stream, err := bg.StreamResponses(context.Background(), target, prep)
	if err != nil {
		t.Fatalf("StreamResponses failed: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	return stream, target, store, service
}

func waitHealthRecord(t *testing.T, service *health.Service, target routing.Target) health.Record {
	t.Helper()
	if err := service.Wait(context.Background(), target.HealthIdentity()); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	record, err := service.Get(target.HealthIdentity())
	if err != nil {
		t.Fatalf("Get health failed: %v", err)
	}
	return record
}

func TestResponsesFailureEventHealthObservation(t *testing.T) {
	const secret = "issue188-native-secret"
	failedData := func(sequence int, code, message string) string {
		return `{"type":"response.failed","sequence_number":` + strconv.Itoa(sequence) + `,"response":{"id":"resp_fail","model":"upstream-resp","status":"failed","error":{"code":"` + code + `","message":"` + message + `"}}}`
	}
	failedSSE := func(sequence int, code, message string) string {
		return "event: response.failed\ndata: " + failedData(sequence, code, message) + "\n\n"
	}
	quotaSSE := failedSSE(0, "insufficient_quota", "quota exhausted "+secret)
	subscriptionSSE := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_fail\",\"model\":\"upstream-resp\",\"status\":\"failed\",\"error\":{\"type\":\"request_params_invalid\",\"message\":\"you have no active step plan subscription\"}}}\n\n"
	serverErrorSSE := failedSSE(0, "server_error", "boom "+secret)
	completedSSE := "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_ok\",\"model\":\"upstream-resp\",\"status\":\"completed\",\"output\":[]}}\n\n"

	t.Run("quota_failed_frame_then_close", func(t *testing.T) {
		stream, target, store, service := newObservedNativeResponses(t, quotaSSE, secret)
		ev, err := stream.Next(context.Background())
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		if !ev.Failed || !ev.Terminal || ev.Err == nil {
			t.Fatalf("expected terminal failed event with Err, got %+v", ev)
		}
		d := routing.Diagnose(ev.Err)
		if d.Code != "upstream_quota" || d.UpstreamStatus != 402 || d.UpstreamCode != "insufficient_quota" {
			t.Fatalf("unexpected quota diagnostic: %+v", d)
		}
		diagJSON, _ := json.Marshal(d)
		if strings.Contains(string(ev.Data), secret) || strings.Contains(ev.Err.Error(), secret) || strings.Contains(string(diagJSON), secret) {
			t.Fatalf("failure event leaked secret: data=%s err=%v diag=%s", ev.Data, ev.Err, diagJSON)
		}
		_ = stream.Close()
		_ = stream.Close()
		record := waitHealthRecord(t, service, target)
		if store.writes != 1 || record.State != health.Isolated || record.Reason != string(health.Permanent) || record.Status != 402 || record.Code != "insufficient_quota" || len(record.FailureTimes) != 1 || record.LastSuccess != nil {
			t.Fatalf("unexpected health after Close: writes=%d record=%+v", store.writes, record)
		}
	})

	t.Run("quota_failed_frame_read_to_eof_then_close", func(t *testing.T) {
		stream, target, store, service := newObservedNativeResponses(t, quotaSSE, secret)
		ev, err := stream.Next(context.Background())
		if err != nil || !ev.Failed || ev.Err == nil {
			t.Fatalf("expected failed event: %+v err=%v", ev, err)
		}
		if _, err := stream.Next(context.Background()); err != io.EOF {
			t.Fatalf("expected EOF after failed frame, got %v", err)
		}
		_ = stream.Close()
		record := waitHealthRecord(t, service, target)
		if store.writes != 1 || record.State != health.Isolated || record.Reason != string(health.Permanent) || record.Status != 402 || record.Code != "insufficient_quota" || len(record.FailureTimes) != 1 {
			t.Fatalf("unexpected health after EOF: writes=%d record=%+v", store.writes, record)
		}
	})

	t.Run("subscription_inactive_failed_frame", func(t *testing.T) {
		stream, target, store, service := newObservedNativeResponses(t, subscriptionSSE, secret)
		ev, err := stream.Next(context.Background())
		if err != nil || !ev.Failed || ev.Err == nil {
			t.Fatalf("expected failed event: %+v err=%v", ev, err)
		}
		if d := routing.Diagnose(ev.Err); d.Code != "upstream_quota" || d.UpstreamCode != "request_params_invalid" {
			t.Fatalf("unexpected subscription diagnostic: %+v", d)
		}
		if _, err := stream.Next(context.Background()); err != io.EOF {
			t.Fatalf("expected EOF after failed frame, got %v", err)
		}
		_ = stream.Close()
		record := waitHealthRecord(t, service, target)
		if store.writes != 1 || record.State != health.Isolated || record.Reason != string(health.Permanent) || record.Code != "request_params_invalid" || len(record.FailureTimes) != 1 {
			t.Fatalf("unexpected subscription health: writes=%d record=%+v", store.writes, record)
		}
	})

	t.Run("server_error_failed_frame_read_to_eof", func(t *testing.T) {
		stream, target, store, service := newObservedNativeResponses(t, serverErrorSSE, secret)
		ev, err := stream.Next(context.Background())
		if err != nil || !ev.Failed || ev.Err == nil {
			t.Fatalf("expected failed event: %+v err=%v", ev, err)
		}
		if d := routing.Diagnose(ev.Err); d.Code != "upstream_unavailable" || d.UpstreamStatus != 502 {
			t.Fatalf("unexpected server error diagnostic: %+v", d)
		}
		if _, err := stream.Next(context.Background()); err != io.EOF {
			t.Fatalf("expected EOF after failed frame, got %v", err)
		}
		_ = stream.Close()
		record := waitHealthRecord(t, service, target)
		if store.writes != 1 || record.Reason != string(health.Transient) || record.Reason == string(health.Permanent) || record.State == health.Isolated || record.Status != 502 || len(record.FailureTimes) != 1 {
			t.Fatalf("unexpected server error health: writes=%d record=%+v", store.writes, record)
		}
	})

	t.Run("completed_read_to_eof_then_close", func(t *testing.T) {
		stream, target, store, service := newObservedNativeResponses(t, completedSSE, secret)
		ev, err := stream.Next(context.Background())
		if err != nil || !ev.Terminal || ev.Failed || ev.Err != nil {
			t.Fatalf("expected completed event: %+v err=%v", ev, err)
		}
		if _, err := stream.Next(context.Background()); err != io.EOF {
			t.Fatalf("expected EOF after completion, got %v", err)
		}
		_ = stream.Close()
		record := waitHealthRecord(t, service, target)
		if store.writes != 1 || record.State != health.Healthy || record.Reason != "" || record.Status != 0 || len(record.FailureTimes) != 0 || record.LastSuccess == nil {
			t.Fatalf("unexpected completed health: writes=%d record=%+v", store.writes, record)
		}
	})

	t.Run("content_then_failed_frame", func(t *testing.T) {
		sse := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"delta\":\"partial\"}\n\n" + quotaSSE
		stream, target, store, service := newObservedNativeResponses(t, sse, secret)
		ev, err := stream.Next(context.Background())
		if err != nil || ev.Type != "response.output_text.delta" || !strings.Contains(string(ev.Data), "partial") {
			t.Fatalf("expected content delta, got %+v err=%v", ev, err)
		}
		failed, err := stream.Next(context.Background())
		if err != nil || !failed.Failed || failed.Err == nil {
			t.Fatalf("expected failed event after content, got %+v err=%v", failed, err)
		}
		if d := routing.Diagnose(failed.Err); d.Code != "upstream_quota" {
			t.Fatalf("unexpected mid-stream diagnostic: %+v", d)
		}
		if _, err := stream.Next(context.Background()); err != io.EOF {
			t.Fatalf("expected EOF after failed frame, got %v", err)
		}
		_ = stream.Close()
		record := waitHealthRecord(t, service, target)
		if store.writes != 1 || record.State != health.Isolated || record.Reason != string(health.Permanent) || record.Status != 402 || record.Code != "insufficient_quota" || len(record.FailureTimes) != 1 {
			t.Fatalf("unexpected mid-stream health: writes=%d record=%+v", store.writes, record)
		}
	})
}

func TestResponsesFailureAfterCancellationStaysNeutral(t *testing.T) {
	const secret = "issue188-cancel-secret"
	safeData, failure := sanitizeResponsesErrorEvent("response.failed", json.RawMessage(`{"type":"response.failed","sequence_number":0,"response":{"id":"resp_fail","model":"upstream-resp","status":"failed","error":{"code":"insufficient_quota","message":"quota exhausted `+secret+`"}}}`), "public-resp", secret)
	if failure == nil || routing.Diagnose(failure).Code != "upstream_quota" {
		t.Fatalf("setup failure classification: %+v", failure)
	}
	for _, tc := range []struct {
		name          string
		cancelCaller  bool
		cancelWrapper bool
		wantWrites    int
		wantIsolated  bool
	}{
		{"caller_canceled_before_failure", true, false, 0, false},
		{"wrapper_canceled_before_failure", false, true, 0, false},
		{"not_canceled_control", false, false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &observationStore{}
			service := health.New(store, health.DefaultPolicy(), nil)
			g := &bifrostGenerator{health: service}
			target := routing.Target{Prepared: &preparedCredential{id: "cancel-target"}}
			wrapperCtx, cancelWrapper := context.WithCancel(context.Background())
			defer cancelWrapper()
			if tc.cancelWrapper {
				cancelWrapper()
			}
			callCtx, cancelCaller := context.WithCancel(context.Background())
			defer cancelCaller()
			if tc.cancelCaller {
				cancelCaller()
			}
			source := &responsesEventSource{events: []ResponsesEvent{{Type: "response.failed", Data: safeData, Terminal: true, Failed: true, Err: failure}}}
			s := &observedResponses{source: source, ctx: wrapperCtx, done: g.observe(target)}
			ev, err := s.Next(callCtx)
			if err != nil || !ev.Failed || ev.Err == nil {
				t.Fatalf("expected failed event: %+v err=%v", ev, err)
			}
			_ = s.Close()
			if err := service.Wait(context.Background(), target.HealthIdentity()); err != nil {
				t.Fatal(err)
			}
			if store.writes != tc.wantWrites {
				t.Fatalf("writes=%d want %d", store.writes, tc.wantWrites)
			}
			record, err := service.Get(target.HealthIdentity())
			if err != nil {
				t.Fatal(err)
			}
			if (record.State == health.Isolated) != tc.wantIsolated {
				t.Fatalf("unexpected health state: %+v", record)
			}
		})
	}
}

func TestHealthBlockedStoreStreamErrors(t *testing.T) {
	store := &blockedHealthStore{started: make(chan struct{}), release: make(chan struct{})}
	service := health.New(store, health.DefaultPolicy(), nil)
	g := &bifrostGenerator{health: service}
	ctx := context.Background()
	target := func(id string) routing.Target { return routing.Target{Prepared: &preparedCredential{id: id}} }
	start := time.Now()
	g.observe(target("busy"))(ctx, nil)
	<-store.started
	chat := observedChat{source: &eventSource{err: io.ErrUnexpectedEOF}, ctx: ctx, done: g.observe(target("chat"))}
	messages := observedMessages{source: failedMessageSource{}, ctx: ctx, done: g.observe(target("messages"))}
	_, chatErr := chat.Next(ctx)
	_, msgErr := messages.Next(ctx)
	chat.Close()
	messages.Close()
	elapsed := time.Since(start)
	close(store.release)
	service.Shutdown(ctx)
	if elapsed > 500*time.Millisecond || chatErr != io.ErrUnexpectedEOF || msgErr != io.ErrUnexpectedEOF || store.writes != 3 {
		t.Fatalf("elapsed=%v chat=%v messages=%v writes=%d", elapsed, chatErr, msgErr, store.writes)
	}
}
