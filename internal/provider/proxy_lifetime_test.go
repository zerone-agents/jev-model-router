package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

const proxyTerminationGrace = 1200 * time.Millisecond

// The production account remains at 300 seconds. This account exercises the
// SDK's real network timeout instead of substituting a caller deadline for it.
type proxyLifetimeAccount struct{ fixedAccount }

func (a proxyLifetimeAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	config, err := a.fixedAccount.GetConfigForProvider(p)
	if err == nil {
		config.NetworkConfig.DefaultRequestTimeoutInSeconds = 1
		config.NetworkConfig.StreamIdleTimeoutInSeconds = 1
	}
	return config, err
}

func TestProviderProxySilentLifetime(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, stream := range []bool{false, true} {
				for _, termination := range []string{"cancel", "deadline", "network_timeout"} {
					t.Run(fmt.Sprintf("%s/%s/stream=%v/%s", protocol, wire, stream, termination), func(t *testing.T) {
						p := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: proxytest.Silent})
						ctx, cancel := proxyLifetimeContext(termination)
						defer cancel()
						observation := startProxyLifetimeSDK(t, p, "https://origin.invalid/v1", wire, stream, ctx)
						proxyWaitReady(t, p)
						trigger := time.Now()
						switch termination {
						case "cancel":
							cancel()
						case "deadline":
							<-ctx.Done()
							trigger = time.Now()
						case "network_timeout":
							trigger = trigger.Add(time.Second)
						}
						assertProxySDKReleased(t, p, observation, trigger)
						if !observation.failed.Load() && ctx.Err() == nil {
							t.Fatal("silent proxy request completed without an error")
						}
					})
				}
			}
		}
	}
}

func TestProviderProxyTrickleLifetime(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			t.Run(protocol+"/"+string(wire), func(t *testing.T) {
				p := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: proxytest.Trickle})
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				observation := startProxyLifetimeSDK(t, p, "https://origin.invalid/v1", wire, true, ctx)
				proxyWaitReady(t, p)
				<-ctx.Done()
				assertProxySDKReleased(t, p, observation, time.Now())
			})
		}
	}
}

func TestProviderProxyStalledTLSLifetime(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, termination := range []string{"cancel", "deadline"} {
				t.Run(protocol+"/"+string(wire)+"/"+termination, func(t *testing.T) {
					endpoint, ready, closed := stalledProxyTLSTarget(t)
					p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
					ctx, cancel := proxyLifetimeContext(termination)
					defer cancel()
					observation := startProxyLifetimeSDK(t, p, endpoint, wire, true, ctx)
					proxyWait(t, ready, time.Now().Add(time.Second), "TLS ClientHello")
					trigger := time.Now()
					if termination == "cancel" {
						cancel()
					} else {
						<-ctx.Done()
						trigger = time.Now()
					}
					assertProxySDKReleased(t, p, observation, trigger)
					proxyWait(t, closed, trigger.Add(proxyTerminationGrace), "stalled TLS target connection release")
				})
			}
		}
	}
}

func TestProviderProxyResponseLifetime(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, stage := range []string{"headers", "first_event", "idle", "cancel_stream"} {
				t.Run(protocol+"/"+string(wire)+"/"+stage, func(t *testing.T) {
					up, ready, targetClosed := proxyStallingResponse(t, wire, stage)
					p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					observation := startProxyLifetimeSDK(t, p, up.URL+"/v1", wire, true, ctx)
					proxyWait(t, ready, time.Now().Add(time.Second), "target response stage")
					trigger := time.Now().Add(time.Second)
					if stage == "idle" || stage == "cancel_stream" {
						proxyWait(t, observation.firstEvent, time.Now().Add(time.Second), "acquired stream first event")
						if !observation.acquired.Load() {
							t.Fatal("stream event observed without an acquired channel")
						}
						trigger = time.Now().Add(time.Second)
					}
					if stage == "cancel_stream" {
						trigger = time.Now()
						cancel()
					}
					assertProxySDKReleased(t, p, observation, trigger)
					proxyWait(t, targetClosed, trigger.Add(proxyTerminationGrace), "upstream observes socket release")
					if stage != "cancel_stream" && !observation.failed.Load() {
						t.Fatal("stalled response ended without SDK timeout error")
					}
				})
			}
		}
	}
}

func TestProviderProxyAcquiredStreamReleasesLease(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			t.Run(protocol+"/"+string(wire), func(t *testing.T) {
				up, _, targetClosed := proxyStallingResponse(t, wire, "cancel_stream")
				p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
				g := generator(t).(*bifrostGenerator)
				selected := proxyTarget(up.URL+"/v1", p.URL())
				selected.Provider.Protocol = wire
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				request := req(t, proxyChatHistory)
				request.Stream = true
				stream, err := g.Stream(ctx, selected, request)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = stream.Close() })
				if _, err = stream.Next(ctx); err != nil {
					t.Fatalf("first adapter stream event: %v", err)
				}
				done := make(chan struct{})
				var terminalErr error
				go func() {
					defer close(done)
					defer stream.Close()
					for {
						if _, terminalErr = stream.Next(ctx); terminalErr != nil {
							return
						}
					}
				}()
				t.Cleanup(func() {
					cancel()
					_ = p.Close()
					proxyWait(t, done, time.Now().Add(5*time.Second), "adapter stream cleanup")
				})
				trigger := time.Now()
				cancel()
				deadline := trigger.Add(proxyTerminationGrace)
				proxyWait(t, done, deadline, "adapter stream cancellation")
				proxyWait(t, targetClosed, deadline, "adapter target cancellation")
				waitCtx, stop := context.WithDeadline(context.Background(), deadline)
				defer stop()
				if err = p.WaitForClosedConnections(waitCtx, 1); err != nil || p.ActiveConnections() != 0 {
					t.Fatal("adapter stream retained socket", err)
				}
				if terminalErr == io.EOF {
					t.Fatal("canceled unfinished stream reported normal EOF")
				}
				g.mu.Lock()
				defer g.mu.Unlock()
				for _, entry := range g.clients {
					if entry.active != 0 {
						t.Fatalf("acquired stream retained client lease: %d", entry.active)
					}
				}
			})
		}
	}
}

func TestProviderProxyRepeatedFailuresReleaseCache(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			var directHits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				directHits.Add(1)
				fmt.Fprint(w, success)
			}))
			t.Cleanup(up.Close)
			g := generator(t).(*bifrostGenerator)
			for index := 0; index < 20; index++ { // Exceeds the 16-client cache.
				p := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: proxytest.Silent})
				selected := proxyTarget(up.URL+"/v1", p.URL())
				api := "chat"
				if index%2 != 0 {
					selected.Provider.Protocol = routing.ProtocolAnthropic
					api = "messages"
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					_, err := invokeProxyPath(ctx, g, selected, api, index%4 >= 2)
					done <- err
				}()
				// A failing assertion still unblocks the fake peer before generator
				// cleanup, so a failed resource gate does not retain SDK workers.
				t.Cleanup(func() {
					cancel()
					_ = p.Close()
					proxyWait(t, finished, time.Now().Add(5*time.Second), "adapter failure cleanup")
				})
				proxyWaitReady(t, p)
				trigger := time.Now()
				cancel()
				var err error
				select {
				case err = <-done:
				case <-time.After(proxyTerminationGrace):
					_ = p.Close()
					t.Fatal("canceled adapter request did not return")
				}
				if err == nil || errors.Is(err, routing.ErrGenerationCapacity) {
					t.Fatalf("iteration %d returned %v", index, err)
				}
				waitCtx, stop := context.WithDeadline(context.Background(), trigger.Add(proxyTerminationGrace))
				closedErr := p.WaitForClosedConnections(waitCtx, 1)
				stop()
				if closedErr != nil || p.ActiveConnections() != 0 {
					t.Fatalf("iteration %d retained socket: %v", index, closedErr)
				}
				g.mu.Lock()
				active := 0
				for _, entry := range g.clients {
					active += entry.active
				}
				cached := len(g.clients)
				g.mu.Unlock()
				if active != 0 || cached > 16 {
					t.Fatalf("iteration %d retained cache lease: active=%d cached=%d", index, active, cached)
				}
				// Keep listeners bound until cleanup so every cache key contains
				// a distinct proxy URL even if the OS would reuse a released port.
			}
			if directHits.Load() != 0 {
				t.Fatalf("failed proxy requests bypassed proxy: direct hits=%d", directHits.Load())
			}
		})
	}
}

type proxySDKObservation struct {
	apiReturned atomic.Int64
	streamDone  atomic.Int64
	callDone    atomic.Int64
	acquired    atomic.Bool
	failed      atomic.Bool
	firstEvent  chan struct{}
	done        chan struct{}
}

func startProxyLifetimeSDK(t *testing.T, p *proxytest.Proxy, endpoint string, wire routing.ProviderProtocol, stream bool, ctx context.Context) *proxySDKObservation {
	t.Helper()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: proxyLifetimeAccount{fixedAccount{url: endpoint, key: "local-fake-api-key", proxy: p.URL(), protocol: wire}},
		Logger:  quietLogger{}, InitialPoolSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	bc := schemas.NewBifrostContext(ctx, time.Time{})
	observation := &proxySDKObservation{firstEvent: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(observation.done)
		defer func() { observation.callDone.Store(time.Now().UnixNano()) }()
		invokeProxyLifetimeSDK(client, bc, wire, stream, observation)
	}()
	t.Cleanup(func() {
		bc.Cancel()
		_ = p.Close()
		proxyWait(t, observation.done, time.Now().Add(5*time.Second), "SDK invocation cleanup")
		shutdown := make(chan struct{})
		go func() { client.Shutdown(); close(shutdown) }()
		proxyWait(t, shutdown, time.Now().Add(5*time.Second), "SDK shutdown")
	})
	return observation
}

func invokeProxyLifetimeSDK(client *bifrost.Bifrost, ctx *schemas.BifrostContext, wire routing.ProviderProtocol, stream bool, observation *proxySDKObservation) {
	returned := func(fail *schemas.BifrostError) {
		observation.apiReturned.Store(time.Now().UnixNano())
		if fail != nil {
			observation.failed.Store(true)
		}
	}
	consume := func(ch chan *schemas.BifrostStreamChunk, fail *schemas.BifrostError) {
		returned(fail)
		if fail != nil {
			return // An acquisition error is not stream consumption completion.
		}
		observation.acquired.Store(true)
		var first sync.Once
		for chunk := range ch {
			if chunk.BifrostError != nil {
				observation.failed.Store(true)
			} else if (chunk.BifrostChatResponse != nil && len(chunk.BifrostChatResponse.Choices) > 0) ||
				(chunk.BifrostPassthroughResponse != nil && len(chunk.BifrostPassthroughResponse.Body) > 0) {
				first.Do(func() { close(observation.firstEvent) })
			}
		}
		observation.streamDone.Store(time.Now().UnixNano())
	}
	if wire == routing.ProtocolAnthropic {
		body, _ := json.Marshal(map[string]any{"model": "claude-test", "max_tokens": 32, "stream": stream,
			"messages": []any{map[string]any{"role": "user", "content": "Reply OK."}}})
		request := &schemas.BifrostPassthroughRequest{Model: "claude-test", Method: "POST", Path: "/messages", Body: body, SafeHeaders: map[string]string{"Content-Type": "application/json"}}
		if stream {
			ch, fail := client.PassthroughStream(ctx, schemas.Anthropic, request)
			consume(ch, fail)
		} else {
			_, fail := client.Passthrough(ctx, schemas.Anthropic, request)
			returned(fail)
		}
		return
	}
	text := "Reply OK."
	request := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-test",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}}}
	if stream {
		ch, fail := client.ChatCompletionStreamRequest(ctx, request)
		consume(ch, fail)
	} else {
		_, fail := client.ChatCompletionRequest(ctx, request)
		returned(fail)
	}
}

func assertProxySDKReleased(t *testing.T, p *proxytest.Proxy, observation *proxySDKObservation, trigger time.Time) {
	t.Helper()
	deadline := trigger.Add(proxyTerminationGrace)
	proxyWait(t, observation.done, deadline, "SDK call/stream consumption")
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := p.WaitForClosedConnections(ctx, 1); err != nil {
		t.Fatalf("proxy socket not released before cleanup: %v", err)
	}
	if observation.apiReturned.Load() == 0 || observation.callDone.Load() == 0 || (observation.acquired.Load() && observation.streamDone.Load() == 0) {
		t.Fatal("missing independent API or acquired-stream completion observation")
	}
	if len(p.Requests()) != 1 || p.ActiveConnections() != 0 {
		t.Fatalf("unexpected handshake/socket count: requests=%d active=%d", len(p.Requests()), p.ActiveConnections())
	}
	t.Logf("api_return=%s acquired_stream=%v stream_consumed=%s socket_released=%s before_cleanup=true",
		proxyObservationDelay(observation.apiReturned.Load(), trigger), observation.acquired.Load(),
		proxyObservationDelay(observation.streamDone.Load(), trigger), time.Since(trigger).Round(time.Millisecond))
}

func proxyObservationDelay(at int64, trigger time.Time) string {
	if at == 0 {
		return "not_observed"
	}
	return time.Unix(0, at).Sub(trigger).Round(time.Millisecond).String()
}

func proxyLifetimeContext(termination string) (context.Context, context.CancelFunc) {
	if termination == "deadline" {
		return context.WithTimeout(context.Background(), 500*time.Millisecond)
	}
	return context.WithCancel(context.Background())
}

func proxyWaitReady(t *testing.T, p *proxytest.Proxy) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.WaitForHandshakes(ctx, 1); err != nil {
		t.Fatalf("proxy handshake not reached: %v", err)
	}
}

func proxyWait(t *testing.T, ch <-chan struct{}, deadline time.Time, label string) {
	t.Helper()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timeout waiting for %s", label)
	}
}

func stalledProxyTLSTarget(t *testing.T) (string, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready, closed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var connection net.Conn
	stopping := false
	go func() {
		defer close(done)
		c, err := l.Accept()
		if err != nil {
			return
		}
		mu.Lock()
		if stopping {
			mu.Unlock()
			_ = c.Close()
			return
		}
		connection = c
		mu.Unlock()
		defer c.Close()
		defer close(closed)
		var first [1]byte
		if _, err := io.ReadFull(c, first[:]); err != nil {
			return
		}
		if first[0] != 0x16 {
			t.Error("stalled TLS fixture did not receive ClientHello")
			return
		}
		close(ready)
		_, _ = io.Copy(io.Discard, c) // Never answer the TLS handshake.
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		stopping = true
		if connection != nil {
			_ = connection.Close()
		}
		mu.Unlock()
		proxyWait(t, done, time.Now().Add(time.Second), "stalled TLS fixture cleanup")
	})
	return "https://" + l.Addr().String() + "/v1", ready, closed
}

func proxyStallingResponse(t *testing.T, wire routing.ProviderProtocol, stage string) (*httptest.Server, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	ready, targetClosed, forcedCleanup := make(chan struct{}), make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Draining the request body lets net/http observe peer disconnection.
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if stage != "headers" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if stage == "idle" || stage == "cancel_stream" {
				if wire == routing.ProtocolAnthropic {
					fmt.Fprint(w, nativeStart()+nativeText())
				} else {
					fmt.Fprint(w, proxyChatFirst)
				}
			}
			w.(http.Flusher).Flush()
		}
		close(ready)
		select {
		case <-r.Context().Done():
			close(targetClosed)
		case <-forcedCleanup:
		}
	}))
	t.Cleanup(func() { close(forcedCleanup); up.CloseClientConnections(); up.Close() })
	return up, ready, targetClosed
}
