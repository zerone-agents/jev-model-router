package proxytest_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/testutil/proxytest"
)

func TestTunnelAndRemoteDNS(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, remoteDNS := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/remote_dns=%v", protocol, remoteDNS), func(t *testing.T) {
				address := echoServer(t)
				authority := address
				opts := proxytest.Options{Protocol: protocol}
				if remoteDNS {
					authority = "generation.test:443"
					opts.Dial = func(ctx context.Context, network, target string) (net.Conn, error) {
						if target != authority {
							return nil, fmt.Errorf("unexpected target %q", target)
						}
						return (&net.Dialer{}).DialContext(ctx, network, address)
					}
				}
				p := proxytest.Start(t, opts)
				c, r := beginHandshake(t, p, authority)
				assertReply(t, protocol, r, true)
				echo(t, c, r, "first")
				echo(t, c, r, "second")
				requests := p.Requests()
				if len(requests) != 1 || requests[0] != (proxytest.Request{Command: "CONNECT", Authority: authority}) {
					t.Fatalf("requests: %+v", requests)
				}
				requests[0].Authority = "mutated"
				if p.Requests()[0].Authority != authority {
					t.Fatal("Requests returned mutable fixture state")
				}
				_ = c.Close()
				waitClosed(t, p, 1)
			})
		}
	}
}

func TestSilentAndTrickleReleaseOnPeerClose(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, mode := range []proxytest.Mode{proxytest.Silent, proxytest.Trickle} {
			t.Run(protocol+"/"+string(mode), func(t *testing.T) {
				var dials atomic.Int32
				p := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: mode, TrickleInterval: 100 * time.Millisecond,
					Dial: func(context.Context, string, string) (net.Conn, error) {
						dials.Add(1)
						return nil, errors.New("unexpected dial")
					}})
				c, r := beginHandshake(t, p, "generation.test:443")
				waitReady(t, p, 1)
				if mode == proxytest.Trickle {
					if _, err := r.ReadByte(); err != nil {
						t.Fatalf("first trickled byte: %v", err)
					}
				}
				_ = c.SetReadDeadline(time.Now().Add(25 * time.Millisecond))
				if _, err := r.ReadByte(); err == nil {
					t.Fatal("silent/trickle response was not stalled")
				} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
					t.Fatalf("unexpected read failure: %v", err)
				}
				_ = c.Close()
				waitClosed(t, p, 1)
				if dials.Load() != 0 {
					t.Fatal("non-tunnel mode dialed a destination")
				}
			})
		}
	}
}

func TestRejectAndHeaderSnapshot(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			headers := http.Header{"Set-Cookie": {"fixture-only=secret"}, "X-Proxy-Test": {"original"}}
			var dials atomic.Int32
			p := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: proxytest.Reject,
				RejectBody: "<html>fixture-only refusal</html>", RejectHeaders: headers,
				Dial: func(context.Context, string, string) (net.Conn, error) {
					dials.Add(1)
					return nil, errors.New("unexpected dial")
				}})
			headers.Set("X-Proxy-Test", "changed")
			_, r := beginHandshake(t, p, "generation.test:443")
			if protocol == "http" {
				response, err := http.ReadResponse(r, &http.Request{Method: "CONNECT"})
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != 407 || string(body) != "<html>fixture-only refusal</html>" || response.Header.Get("X-Proxy-Test") != "original" || response.Header.Get("Set-Cookie") != "fixture-only=secret" {
					t.Fatalf("unexpected rejection: status=%d headers=%v body=%q err=%v", response.StatusCode, response.Header, body, err)
				}
			} else {
				assertReply(t, protocol, r, false)
			}
			waitClosed(t, p, 1)
			if dials.Load() != 0 {
				t.Fatal("rejection dialed a destination")
			}
		})
	}
}

func TestSetModePreservesExistingTunnel(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
			c, r := beginHandshake(t, p, echoServer(t))
			assertReply(t, protocol, r, true)
			p.SetMode(proxytest.Reject)
			_, rejected := beginHandshake(t, p, "generation.test:443")
			assertReply(t, protocol, rejected, false)
			waitClosed(t, p, 1)
			if p.ActiveConnections() != 1 {
				t.Fatalf("existing tunnel was affected: active=%d", p.ActiveConnections())
			}
			echo(t, c, r, "still healthy")
			_ = c.Close()
			waitClosed(t, p, 2)
		})
	}
}

func TestConcurrentTunnelsCloseIndependently(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			address := echoServer(t)
			p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
			a, ar := beginHandshake(t, p, address)
			assertReply(t, protocol, ar, true)
			b, br := beginHandshake(t, p, address)
			assertReply(t, protocol, br, true)
			echo(t, a, ar, "A")
			echo(t, b, br, "B")
			_ = a.Close()
			waitClosed(t, p, 1)
			if p.ActiveConnections() != 1 {
				t.Fatalf("B tunnel was affected: active=%d", p.ActiveConnections())
			}
			echo(t, b, br, "B continues")
			_ = b.Close()
			waitClosed(t, p, 2)
		})
	}
}

func TestCloseDrainsSilentAndIncompleteHandshakes(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			p := proxytest.Start(t, proxytest.Options{Protocol: protocol, Mode: proxytest.Silent})
			beginHandshake(t, p, "generation.test:443")
			waitReady(t, p, 1)
			c := dialProxy(t, p)
			if protocol == "http" {
				_, _ = io.WriteString(c, "CONNECT generation.test:443 HTTP/1.1\r\n")
			} else {
				_, _ = c.Write([]byte{5})
			}
			deadline := time.Now().Add(time.Second)
			for p.ActiveConnections() != 2 {
				if time.Now().After(deadline) {
					t.Fatal("second accepted socket unavailable")
				}
				time.Sleep(time.Millisecond)
			}
			closeProxy(t, p)
			waitClosed(t, p, 2)
			if p.ActiveConnections() != 0 {
				t.Fatal("Close retained sockets")
			}
			if err := p.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
		})
	}
}

func TestCloseCancelsDestinationDial(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			entered, canceled := make(chan struct{}), make(chan struct{})
			p := proxytest.Start(t, proxytest.Options{Protocol: protocol,
				Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					close(entered)
					<-ctx.Done()
					close(canceled)
					return nil, ctx.Err()
				}})
			beginHandshake(t, p, "generation.test:443")
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("destination dial not reached")
			}
			closeProxy(t, p)
			select {
			case <-canceled:
			default:
				t.Fatal("Close did not cancel the destination dial")
			}
			waitClosed(t, p, 1)
		})
	}
}

func TestDefaultDialRejectsNonLoopback(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, target := range []string{"generation.invalid:443", "203.0.113.1:443"} {
			t.Run(protocol+"/"+target, func(t *testing.T) {
				p := proxytest.Start(t, proxytest.Options{Protocol: protocol})
				_, r := beginHandshake(t, p, target)
				assertReply(t, protocol, r, false)
				waitClosed(t, p, 1)
			})
		}
	}
}

func TestBarrierCancellationAndClose(t *testing.T) {
	p := proxytest.Start(t, proxytest.Options{Protocol: "http"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.WaitForHandshakes(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("handshake wait: %v", err)
	}
	if err := p.WaitForClosedConnections(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("closure wait: %v", err)
	}
	closeProxy(t, p)
	if err := p.WaitForHandshakes(context.Background(), 1); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("wait on closed fixture: %v", err)
	}
}

func dialProxy(t *testing.T, p *proxytest.Proxy) net.Conn {
	t.Helper()
	u, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func beginHandshake(t *testing.T, p *proxytest.Proxy, target string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c := dialProxy(t, p)
	r := bufio.NewReader(c)
	if strings.HasPrefix(p.URL(), "http://") {
		if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
			t.Fatal(err)
		}
		return c, r
	}
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	var greeting [2]byte
	if _, err := io.ReadFull(r, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
		t.Fatalf("SOCKS greeting: %v %v", greeting, err)
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	message := []byte{5, 1, 0}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			message = append(message, 1)
			message = append(message, v4...)
		} else {
			message = append(message, 4)
			message = append(message, ip.To16()...)
		}
	} else {
		message = append(message, 3, byte(len(host)))
		message = append(message, host...)
	}
	message = binary.BigEndian.AppendUint16(message, uint16(n))
	if _, err = c.Write(message); err != nil {
		t.Fatal(err)
	}
	return c, r
}

func assertReply(t *testing.T, protocol string, r *bufio.Reader, success bool) {
	t.Helper()
	if protocol == "http" {
		response, err := http.ReadResponse(r, &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		if (response.StatusCode == 200) != success {
			t.Fatalf("HTTP reply %d, want success=%v", response.StatusCode, success)
		}
		if !success {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
		return
	}
	var reply [10]byte
	if _, err := io.ReadFull(r, reply[:]); err != nil {
		t.Fatal(err)
	}
	if reply[0] != 5 || (reply[1] == 0) != success {
		t.Fatalf("SOCKS reply %v, want success=%v", reply, success)
	}
}

func echo(t *testing.T, c net.Conn, r io.Reader, text string) {
	t.Helper()
	if _, err := io.WriteString(c, text); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(text))
	if _, err := io.ReadFull(r, got); err != nil || string(got) != text {
		t.Fatalf("echo=%q err=%v", got, err)
	}
}

func waitReady(t *testing.T, p *proxytest.Proxy, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.WaitForHandshakes(ctx, count); err != nil {
		t.Fatal(err)
	}
}

func waitClosed(t *testing.T, p *proxytest.Proxy, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.WaitForClosedConnections(ctx, count); err != nil {
		t.Fatal(err)
	}
}

func closeProxy(t *testing.T, p *proxytest.Proxy) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("proxy cleanup timed out")
	}
}

func echoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	var workers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			workers.Add(1)
			go func() { defer workers.Done(); defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-acceptDone
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		workers.Wait()
	})
	return l.Addr().String()
}
