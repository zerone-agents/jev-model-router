package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/routing"
	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

const proxyChatHistory = `{"model":"fast","messages":[{"role":"user","content":"lookup x"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},{"role":"tool","tool_call_id":"c1","content":"tool-result"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],"max_tokens":32}`
const proxyMessagesHistory = `{"model":"fast","max_tokens":32,"messages":[{"role":"user","content":"lookup x"},{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"lookup","input":{"q":"x"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"tool-result"}]}],"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}]}`
const proxyNativeSuccess = `{"id":"m","type":"message","role":"assistant","model":"fixture","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
const proxyChatFirst = "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"
const proxyChatEnd = "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

// Exercise all public adapter paths and consume a stream through its terminal.
func invokeProxyPath(ctx context.Context, g *bifrostGenerator, target routing.Target, api string, stream bool) (string, error) {
	var body json.RawMessage
	if api == "messages" {
		var input map[string]any
		json.Unmarshal([]byte(proxyMessagesHistory), &input)
		input["stream"] = stream
		body, _ = json.Marshal(input)
		prepared, err := PrepareMessages(body)
		if err != nil {
			return "", err
		}
		if !stream {
			out, err := g.CompleteMessages(ctx, target, prepared)
			return string(out), err
		}
		out, err := g.StreamMessages(ctx, target, prepared)
		if err != nil {
			return "", err
		}
		defer out.Close()
		var text strings.Builder
		terminal := false
		for {
			event, err := out.Next(ctx)
			if err == io.EOF {
				if !terminal {
					return text.String(), io.ErrUnexpectedEOF
				}
				return text.String(), nil
			}
			if err != nil {
				return text.String(), err
			}
			terminal = terminal || event.Terminal
			encoded, _ := json.Marshal(event)
			text.Write(encoded)
		}
	}
	var request routing.Request
	if err := json.Unmarshal([]byte(proxyChatHistory), &request); err != nil {
		return "", err
	}
	request.Stream = stream
	if !stream {
		out, err := g.Complete(ctx, target, request)
		body, _ = json.Marshal(out)
		return string(body), err
	}
	out, err := g.Stream(ctx, target, request)
	if err != nil {
		return "", err
	}
	defer out.Close()
	var text strings.Builder
	terminal := false
	for {
		event, err := out.Next(ctx)
		if err == io.EOF {
			if !terminal {
				return text.String(), io.ErrUnexpectedEOF
			}
			return text.String(), nil
		}
		if err != nil {
			return text.String(), err
		}
		for _, c := range event.Choices {
			terminal = terminal || c.FinishReason != nil
		}
		encoded, _ := json.Marshal(event)
		text.Write(encoded)
	}
}

func TestProviderProxyProtocolMatrix(t *testing.T) {
	for _, proxyProtocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, api := range []string{"chat", "messages"} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%v", proxyProtocol, wire, api, stream), func(t *testing.T) {
						var calls atomic.Int32
						up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							calls.Add(1)
							body, _ := io.ReadAll(r.Body)
							r.Body.Close()
							if !strings.Contains(string(body), "lookup") || !strings.Contains(string(body), "tool-result") || strings.Index(string(body), "c1") > strings.Index(string(body), "tool-result") {
								t.Error("tool history lost or reordered")
							}
							wantPath := "/v1/chat/completions"
							if wire == routing.ProtocolAnthropic {
								wantPath = "/v1/messages"
							}
							if r.URL.Path != wantPath {
								t.Errorf("path %q", r.URL.Path)
							}
							if stream {
								w.Header().Set("Content-Type", "text/event-stream")
								if wire == routing.ProtocolAnthropic {
									fmt.Fprint(w, nativeStart()+nativeText()+nativeEnd())
								} else {
									fmt.Fprint(w, proxyChatFirst+proxyChatEnd)
								}
							} else {
								w.Header().Set("Content-Type", "application/json")
								if wire == routing.ProtocolAnthropic {
									fmt.Fprint(w, proxyNativeSuccess)
								} else {
									fmt.Fprint(w, success)
								}
							}
						}))
						defer up.Close()
						p := proxytest.Start(t, proxytest.Options{Protocol: proxyProtocol, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
							if addr != "origin.invalid:80" {
								return nil, fmt.Errorf("unexpected authority %s", addr)
							}
							return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
						}})
						target := proxyTarget("http://origin.invalid/v1", p.URL())
						target.Provider.Protocol = wire
						ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
						defer cancel()
						out, err := invokeProxyPath(ctx, generator(t).(*bifrostGenerator), target, api, stream)
						if err != nil || out == "" {
							t.Fatal("proxied conversion failed", err)
						}
						if calls.Load() != 1 || len(p.Requests()) != 1 || p.Requests()[0].Authority != "origin.invalid:80" {
							t.Fatal("request bypassed proxy or resolved destination locally")
						}
						if err = p.WaitForClosedConnections(ctx, 1); err != nil || p.ActiveConnections() != 0 {
							t.Fatal("complete response retained tunnel", err)
						}
					})
				}
			}
		}
	}
}

func TestProviderProxyInterruptedStreams(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, api := range []string{"chat", "messages"} {
				t.Run(fmt.Sprintf("%s/%s/%s", protocol, wire, api), func(t *testing.T) {
					up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						io.Copy(io.Discard, r.Body)
						w.Header().Set("Content-Type", "text/event-stream")
						if wire == routing.ProtocolAnthropic {
							fmt.Fprint(w, nativeStart()+nativeText())
						} else {
							fmt.Fprint(w, proxyChatFirst)
						}
					}))
					defer up.Close()
					p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
					target := proxyTarget(up.URL, p.URL())
					target.Provider.Protocol = wire
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					_, err := invokeProxyPath(ctx, generator(t).(*bifrostGenerator), target, api, true)
					if err == nil {
						t.Fatal("truncated stream succeeded")
					}
					if err = p.WaitForClosedConnections(ctx, 1); err != nil || p.ActiveConnections() != 0 {
						t.Fatal("truncated stream retained tunnel", err)
					}
				})
			}
		}
	}
}

// RFC 9110 section 9.3.6 establishes the tunnel on every final 2xx response.
func TestProviderProxyCONNECTSuccessStatuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		prefix string
	}{
		{name: "201", status: 201},
		{name: "204", status: 204},
		{name: "299", status: 299},
		{name: "continue", status: 200, prefix: "HTTP/1.1 100 Continue\r\n\r\n"},
		{name: "multiple_interim", status: 204, prefix: "HTTP/1.1 103 Early Hints\r\nLink: </unused>\r\n\r\nHTTP/1.1 100 Continue\r\n\r\n"},
		{name: "unknown_interim", status: 200, prefix: "HTTP/1.1 199 Informational\r\n\r\n"},
	} {
		for _, wire := range []routing.ProviderProtocol{routing.ProtocolOpenAI, routing.ProtocolAnthropic} {
			for _, api := range []string{"chat", "messages"} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%v", tc.name, wire, api, stream), func(t *testing.T) {
						up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							defer r.Body.Close()
							io.Copy(io.Discard, r.Body)
							if stream {
								w.Header().Set("Content-Type", "text/event-stream")
								if wire == routing.ProtocolAnthropic {
									fmt.Fprint(w, nativeStart()+nativeText()+nativeEnd())
								} else {
									fmt.Fprint(w, proxyChatFirst+proxyChatEnd)
								}
							} else {
								w.Header().Set("Content-Type", "application/json")
								if wire == routing.ProtocolAnthropic {
									fmt.Fprint(w, proxyNativeSuccess)
								} else {
									fmt.Fprint(w, success)
								}
							}
						}))
						defer up.Close()
						p := proxytest.Start(t, proxytest.Options{Protocol: "http", HTTPConnectStatus: tc.status, HTTPResponsePrefix: tc.prefix})
						ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
						defer cancel()
						target := proxyTarget(up.URL+"/v1", p.URL())
						target.Provider.Protocol = wire
						out, err := invokeProxyPath(ctx, generator(t).(*bifrostGenerator), target, api, stream)
						if err != nil || out == "" {
							t.Fatalf("successful CONNECT %d rejected: %v", tc.status, err)
						}
						if len(p.Requests()) != 1 {
							t.Fatal("CONNECT bypassed")
						}
						if err := p.WaitForClosedConnections(ctx, 1); err != nil {
							t.Fatal(err)
						}
					})
				}
			}
		}
	}
}
