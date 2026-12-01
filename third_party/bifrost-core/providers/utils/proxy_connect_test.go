package utils

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestProxyCONNECTInformationalResponses(t *testing.T) {
	const payload = "early tunnel bytes"
	for _, tc := range []struct {
		name     string
		response string
		wantOK   bool
	}{
		{"coalesced", "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: </test>\r\n\r\nHTTP/1.1 200 Connection Established\r\n\r\n", true},
		{"unknown informational and non-200 success", "HTTP/1.1 199 Informational\r\n\r\nHTTP/1.1 204 No Content\r\n\r\n", true},
		{"ten informational responses", strings.Repeat("HTTP/1.1 100 Continue\r\n\r\n", 10) + "HTTP/1.1 200 OK\r\n\r\n", true},
		{"eleven informational responses", strings.Repeat("HTTP/1.1 100 Continue\r\n\r\n", 11) + "HTTP/1.1 200 OK\r\n\r\n", false},
		{"switching protocols", "HTTP/1.1 101 Switching Protocols\r\nConnection: upgrade\r\nUpgrade: other\r\n\r\nHTTP/1.1 200 OK\r\n\r\n", false},
		{"final rejection", "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 12\r\n\r\nprivate-body", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxyCONNECTExchange(t, tc.response, payload, tc.wantOK)
		})
	}
}

func TestProxyCONNECTAggregateHeaderLimit(t *testing.T) {
	const limit = 64 << 10
	const payload = "tunnel bytes beyond the header limit"
	for _, tc := range []struct {
		name   string
		size   int
		wantOK bool
	}{
		{"headers and buffered tunnel bytes at limit", limit - len(payload), true},
		{"headers exactly at limit", limit, true},
		{"headers one byte over limit", limit + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each response fits separately; their combined size is the limit.
			interim := proxyCONNECTPaddedResponse("103 Early Hints", limit/2)
			final := proxyCONNECTPaddedResponse("200 Connection Established", tc.size-len(interim))
			proxyCONNECTExchange(t, interim+final, payload, tc.wantOK)
		})
	}
}

func TestProxyCONNECTCancellationAfterInformationalResponse(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			sent := make(chan struct{})
			transport, peerDone := proxyCONNECTPeer(t, func(conn net.Conn) error {
				if mode == "deadline" {
					// Spend part of the original deadline before the interim response.
					time.Sleep(200 * time.Millisecond)
				}
				if _, err := io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
					return err
				}
				close(sent)
				return proxyCONNECTWaitForClose(conn)
			})
			ctx, cancel := context.WithCancel(context.Background())
			wantErr := context.Canceled
			if mode == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 400*time.Millisecond)
				wantErr = context.DeadlineExceeded
			}
			defer cancel()
			result := make(chan error, 1)
			go func() {
				conn, err := transport.dial(ctx, "origin.invalid:80", false, nil)
				if conn != nil {
					_ = conn.Close()
				}
				result <- err
			}()
			select {
			case <-sent:
			case <-time.After(time.Second):
				t.Fatal("proxy did not send informational response")
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case err := <-result:
				if !errors.Is(err, wantErr) {
					t.Fatalf("dial error = %v, want %v", err, wantErr)
				}
			case <-time.After(time.Second):
				t.Fatal("dial did not stop at the original cancellation or deadline")
			}
			proxyCONNECTCheckPeer(t, peerDone)
		})
	}
}

func proxyCONNECTExchange(t *testing.T, response, payload string, wantOK bool) {
	t.Helper()
	transport, peerDone := proxyCONNECTPeer(t, func(conn net.Conn) error {
		// One write exercises read-ahead across response and tunnel boundaries.
		if _, err := io.WriteString(conn, response+payload); err != nil {
			return err
		}
		return proxyCONNECTWaitForClose(conn)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := transport.dial(ctx, "origin.invalid:80", false, nil)
	if !wantOK {
		if conn != nil {
			_ = conn.Close()
			t.Fatal("rejected response returned a tunnel")
		}
		if !errors.Is(err, errProxyTunnel) {
			t.Fatalf("dial error = %v, want sanitized proxy failure", err)
		}
	} else {
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != payload {
			t.Fatalf("tunnel payload = %q, err = %v; want %q", got, err, payload)
		}
		_ = conn.Close()
	}
	proxyCONNECTCheckPeer(t, peerDone)
}

func proxyCONNECTPaddedResponse(status string, size int) string {
	prefix, suffix := "HTTP/1.1 "+status+"\r\nX-Padding: ", "\r\n\r\n"
	return prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
}

func proxyCONNECTPeer(t *testing.T, handle func(net.Conn) error) (*proxyContextTransport, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var active net.Conn
	var closing bool
	done, stopped := make(chan error, 1), make(chan struct{})
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		closing = true
		if active != nil {
			_ = active.Close()
		}
		mu.Unlock()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Error("CONNECT peer did not stop during cleanup")
		}
	})
	go func() {
		defer close(stopped)
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		mu.Lock()
		active = conn
		if closing {
			_ = conn.Close()
		}
		mu.Unlock()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		request, err := http.ReadRequest(bufio.NewReader(conn))
		if err == nil && (request.Method != http.MethodConnect || request.Host != "origin.invalid:80") {
			err = fmt.Errorf("unexpected CONNECT request: %s %s", request.Method, request.Host)
		}
		if err == nil {
			err = handle(conn)
		}
		done <- err
	}()
	return &proxyContextTransport{proxy: &url.URL{Scheme: "http", Host: listener.Addr().String()}}, done
}

func proxyCONNECTWaitForClose(conn net.Conn) error {
	var b [1]byte
	n, err := conn.Read(b[:])
	if n == 0 && (errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)) {
		return nil
	}
	return fmt.Errorf("peer connection was not closed cleanly: bytes=%d err=%v", n, err)
}

func proxyCONNECTCheckPeer(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CONNECT peer: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("proxy connection was not released")
	}
}
