package utils

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	xproxy "golang.org/x/net/proxy"
)

// Explicit proxies use request-owned acquisition: fasthttp's pooled AcquireConn
// has no context argument. Never change a shared Dial per request. Established
// HTTP parsing, limits and streamed-body ownership remain in contextTransport.
// The shared slots retain the connection limit even for long-lived streams.
type proxyContextTransport struct {
	proxy *url.URL
	slots chan struct{}
}

func (t *proxyContextTransport) RoundTrip(hc *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (retry bool, err error) {
	ctx := lookupRequestContext(req)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case t.slots <- struct{}{}:
	default:
		if hc.MaxConnWaitTimeout <= 0 {
			return false, fasthttp.ErrNoFreeConns
		}
		timer := time.NewTimer(hc.MaxConnWaitTimeout)
		defer timer.Stop()
		select {
		case t.slots <- struct{}{}:
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return false, fasthttp.ErrNoFreeConns
		}
	}
	var once sync.Once
	release := func() { once.Do(func() { <-t.slots }) }
	defer func() {
		if err != nil {
			release()
		}
	}()
	scoped := &fasthttp.HostClient{
		Addr: fasthttp.AddMissingPort(hc.Addr, hc.IsTLS),
		Name: hc.Name, MaxConns: 1, MaxIdemponentCallAttempts: 1,
		ReadBufferSize: hc.ReadBufferSize, WriteBufferSize: hc.WriteBufferSize,
		ReadTimeout: hc.ReadTimeout, WriteTimeout: hc.WriteTimeout,
		MaxResponseBodySize:           hc.MaxResponseBodySize,
		DisableHeaderNamesNormalizing: hc.DisableHeaderNamesNormalizing,
		DisablePathNormalizing:        hc.DisablePathNormalizing,
		NoDefaultUserAgentHeader:      hc.NoDefaultUserAgentHeader,
		SecureErrorLogMessage:         hc.SecureErrorLogMessage,
		StreamResponseBody:            hc.StreamResponseBody,
		MaxIdleConnDuration:           time.Millisecond,
	}
	// TLS completes inside Dial. IsTLS stays false to prevent a second handshake.
	scoped.Dial = func(addr string) (net.Conn, error) {
		limit := 30 * time.Second
		for _, timeout := range []time.Duration{hc.ReadTimeout, hc.WriteTimeout} {
			if timeout > 0 && timeout < limit {
				limit = timeout
			}
		}
		dialCtx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		conn, err := t.dial(dialCtx, addr, hc.IsTLS, hc.TLSConfig)
		if err != nil {
			return nil, err
		}
		return &proxyLeaseConn{Conn: conn, release: release}, nil
	}
	closeBefore := req.ConnectionClose()
	req.SetConnectionClose()
	defer func() {
		if !closeBefore {
			req.Header.ResetConnectionClose()
		}
		scoped.CloseIdleConnections()
	}()
	// streamBody captures closeConn=true before returning, retaining its lease.
	return (&contextTransport{}).RoundTrip(scoped, req, resp)
}

// Preserve the network-error boundary without retaining proxy addresses or
// response details. Callers must not mistake a CONNECT rejection for an API reply.
var errProxyTunnel = &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("proxy connection failed")}

func (t *proxyContextTransport) dial(ctx context.Context, target string, targetTLS bool, config *tls.Config) (result net.Conn, err error) {
	if t.proxy == nil {
		return nil, errProxyTunnel
	}
	var conn net.Conn
	dialer := &net.Dialer{KeepAlive: 10 * time.Second}
	switch t.proxy.Scheme {
	case "http":
		conn, err = dialer.DialContext(ctx, "tcp", t.proxy.Host)
	case "socks5", "socks5h":
		var auth *xproxy.Auth
		if t.proxy.User != nil {
			password, _ := t.proxy.User.Password()
			auth = &xproxy.Auth{User: t.proxy.User.Username(), Password: password}
		}
		var proxy xproxy.Dialer
		proxy, err = xproxy.SOCKS5("tcp", t.proxy.Host, auth, dialer)
		if err == nil {
			conn, err = proxy.(xproxy.ContextDialer).DialContext(ctx, "tcp", target)
		}
	default:
		return nil, errProxyTunnel
	}
	if err != nil {
		return nil, proxyDialError(ctx, err)
	}
	// The callback captures the original socket, never the mutable wrapper.
	rawConn := conn
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close(); close(closed) })
	defer func() {
		if !stop() {
			<-closed
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			_ = rawConn.Close()
			_ = conn.Close()
			result = nil
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		if err = conn.SetDeadline(deadline); err != nil {
			return nil, proxyDialError(ctx, err)
		}
	}
	if t.proxy.Scheme == "http" {
		connect := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: make(http.Header)}
		if t.proxy.User != nil {
			password, _ := t.proxy.User.Password()
			value := t.proxy.User.Username() + ":" + password
			connect.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(value)))
		}
		if err = connect.Write(conn); err != nil {
			return nil, proxyDialError(ctx, err)
		}
		reader := bufio.NewReader(io.LimitReader(conn, 64<<10))
		for interim := 0; ; {
			response, readErr := http.ReadResponse(reader, connect)
			if readErr != nil {
				return nil, proxyDialError(ctx, readErr)
			}
			// Interim responses share the original deadline and header budget.
			// CONNECT does not negotiate Upgrade, so 101 is not informational here.
			if response.StatusCode >= 100 && response.StatusCode < 200 && response.StatusCode != http.StatusSwitchingProtocols {
				interim++
				if interim > 10 {
					return nil, proxyDialError(ctx, nil)
				}
				continue
			}
			if response.StatusCode < 200 || response.StatusCode > 299 {
				return nil, proxyDialError(ctx, nil)
			}
			break
		}
		// Preserve early tunnel bytes without applying the header limit to bodies.
		if reader.Buffered() > 0 {
			pending, _ := reader.Peek(reader.Buffered())
			conn = &proxyBufferedConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(bytes.Clone(pending)), conn)}
		}
	}
	if targetTLS {
		tlsConfig := &tls.Config{}
		if config != nil {
			tlsConfig = config.Clone()
		}
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName, _, err = net.SplitHostPort(target)
			if err != nil {
				return nil, errProxyTunnel
			}
		}
		tlsConn := tls.Client(conn, tlsConfig)
		if err = tlsConn.HandshakeContext(ctx); err != nil {
			return nil, proxyDialError(ctx, err)
		}
		conn = tlsConn
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return nil, proxyDialError(ctx, err)
	}
	return conn, nil
}

func proxyDialError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return context.DeadlineExceeded
	}
	return errProxyTunnel
}

type proxyBufferedConn struct {
	net.Conn
	reader io.Reader
}

func (c *proxyBufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

type proxyLeaseConn struct {
	net.Conn
	release func()
}

func (c *proxyLeaseConn) Close() error {
	// These tunnels are never pooled. Abort the underlying connection before
	// TLS shutdown: close_notify can otherwise wait five seconds on a peer that
	// stopped reading, retaining both the socket and the concurrency slot.
	var err error
	if secure, ok := c.Conn.(*tls.Conn); ok {
		err = secure.NetConn().Close()
		_ = secure.Close()
	} else {
		err = c.Conn.Close()
	}
	c.release()
	return err
}
