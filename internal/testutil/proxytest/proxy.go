// Package proxytest provides local socket proxies for transport integration tests.
// It never resolves or dials a public target unless a test supplies its own Dial.
package proxytest

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Mode controls a connection after its CONNECT destination has been received.
type Mode string

const (
	Tunnel  Mode = "tunnel"
	Silent  Mode = "silent"
	Reject  Mode = "reject"
	Trickle Mode = "trickle"
)

type Options struct {
	// Protocol is "http" (CONNECT) or "socks5" (unauthenticated CONNECT).
	Protocol string
	// HTTPConnectStatus overrides the successful CONNECT status; zero means 200.
	HTTPConnectStatus int
	// HTTPResponsePrefix is written before the final HTTP response, or before
	// waiting in Silent mode. It is ignored by SOCKS5 fixtures.
	HTTPResponsePrefix string
	Mode               Mode
	// Dial receives the original target authority, allowing a test to map a
	// synthetic hostname to a local listener without doing DNS. It must honor
	// context cancellation. The default accepts literal loopback addresses only.
	Dial func(context.Context, string, string) (net.Conn, error)
	// RejectBody and RejectHeaders customize the HTTP 407 response. SOCKS5
	// rejection uses reply code 2. These values are copied by Start.
	RejectBody    string
	RejectHeaders http.Header
	// TrickleInterval defaults to 100 ms per handshake-response byte. Trickle
	// never dials a destination, even after finishing its response.
	TrickleInterval time.Duration
}

// Request describes a parsed handshake. Both protocols use Command "CONNECT".
type Request struct {
	Command   string
	Authority string
}

// Proxy owns its listener, accepted sockets, destination sockets and goroutines.
// Start registers Close with t.Cleanup. All exported methods are concurrency-safe.
type Proxy struct {
	listener net.Listener
	protocol string
	dial     func(context.Context, string, string) (net.Conn, error)
	opts     Options
	ctx      context.Context
	cancel   context.CancelFunc

	mu       sync.Mutex
	mode     Mode
	requests []Request
	conns    map[net.Conn]struct{}
	active   int
	closed   int
	stopping bool
	changed  chan struct{}

	acceptDone chan struct{}
	workers    sync.WaitGroup
	closeOnce  sync.Once
	closeErr   error
}

func Start(t testing.TB, opts Options) *Proxy {
	t.Helper()
	if opts.Protocol != "http" && opts.Protocol != "socks5" {
		t.Fatalf("proxytest: unsupported protocol %q", opts.Protocol)
	}
	if opts.HTTPConnectStatus == 0 {
		opts.HTTPConnectStatus = http.StatusOK
	}
	if opts.HTTPConnectStatus < 200 || opts.HTTPConnectStatus > 299 {
		t.Fatalf("proxytest: invalid successful CONNECT status %d", opts.HTTPConnectStatus)
	}
	if opts.Mode == "" {
		opts.Mode = Tunnel
	}
	validateMode(opts.Mode)
	if opts.Dial == nil {
		opts.Dial = dialLoopback
	}
	if opts.TrickleInterval <= 0 {
		opts.TrickleInterval = 100 * time.Millisecond
	}
	if opts.RejectBody == "" {
		opts.RejectBody = "<html>proxy authentication required</html>"
	}
	opts.RejectHeaders = opts.RejectHeaders.Clone()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Proxy{listener: l, protocol: opts.Protocol, dial: opts.Dial, opts: opts,
		ctx: ctx, cancel: cancel, mode: opts.Mode, conns: make(map[net.Conn]struct{}),
		changed: make(chan struct{}), acceptDone: make(chan struct{})}
	go p.accept()
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("proxytest cleanup: %v", err)
		}
	})
	return p
}

func (p *Proxy) URL() string { return p.protocol + "://" + p.listener.Addr().String() }

func (p *Proxy) Requests() []Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Request(nil), p.requests...)
}

// ActiveConnections counts accepted client sockets until their handler and both
// tunnel copy directions finish. Destination sockets are not counted separately.
func (p *Proxy) ActiveConnections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

// SetMode affects handshakes parsed after this call. Existing tunnels retain the
// mode captured when their destination was recorded and are not interrupted.
func (p *Proxy) SetMode(mode Mode) {
	validateMode(mode)
	p.mu.Lock()
	p.mode = mode
	p.mu.Unlock()
}

// WaitForHandshakes waits for count cumulative parsed CONNECT destinations.
// For SOCKS5, greeting negotiation has already completed at this barrier. The
// selected mode has been captured, but a response or target dial may not occur.
func (p *Proxy) WaitForHandshakes(ctx context.Context, count int) error {
	return p.wait(ctx, func() bool { return len(p.requests) >= count })
}

// WaitForClosedConnections waits for count cumulative accepted client handlers
// to finish, including both tunnel directions. Call before Close to prove client
// cancellation released sockets without the fixture forcing cleanup. Incomplete
// or malformed handshakes also contribute to this count when they close.
func (p *Proxy) WaitForClosedConnections(ctx context.Context, count int) error {
	return p.wait(ctx, func() bool { return p.closed >= count })
}

func (p *Proxy) wait(ctx context.Context, reached func() bool) error {
	for {
		p.mu.Lock()
		if reached() {
			p.mu.Unlock()
			return nil
		}
		if p.stopping {
			p.mu.Unlock()
			return net.ErrClosed
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// Close cancels in-progress dials, closes every socket and joins all goroutines.
// A custom Dial must honor its context for this guarantee. Close is idempotent.
func (p *Proxy) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.stopping = true
		p.notifyLocked()
		conns := make([]net.Conn, 0, len(p.conns))
		for c := range p.conns {
			conns = append(conns, c)
		}
		p.mu.Unlock()
		p.cancel()
		p.closeErr = p.listener.Close()
		if errors.Is(p.closeErr, net.ErrClosed) {
			p.closeErr = nil
		}
		for _, c := range conns {
			_ = c.Close()
		}
		<-p.acceptDone // No worker can be added after this point.
		p.workers.Wait()
	})
	return p.closeErr
}

func (p *Proxy) accept() {
	defer close(p.acceptDone)
	for {
		c, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.stopping {
			p.mu.Unlock()
			_ = c.Close()
			return
		}
		p.conns[c] = struct{}{}
		p.active++
		p.workers.Add(1)
		p.mu.Unlock()
		go func() {
			defer p.workers.Done()
			defer func() {
				_ = c.Close()
				p.mu.Lock()
				delete(p.conns, c)
				p.active--
				p.closed++
				p.notifyLocked()
				p.mu.Unlock()
			}()
			p.handle(c)
		}()
	}
}

func (p *Proxy) handle(c net.Conn) {
	r := bufio.NewReader(c)
	request, err := p.readHandshake(c, r)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.requests = append(p.requests, request)
	mode := p.mode
	p.notifyLocked()
	p.mu.Unlock()
	if p.protocol == "http" && p.opts.HTTPResponsePrefix != "" {
		if _, err := io.WriteString(c, p.opts.HTTPResponsePrefix); err != nil {
			return
		}
	}
	switch mode {
	case Silent:
		_, _ = io.Copy(io.Discard, r)
	case Reject:
		p.reject(c)
	case Trickle:
		p.trickle(c, r)
	case Tunnel:
		p.tunnel(c, r, request.Authority)
	}
}

func (p *Proxy) readHandshake(c net.Conn, r *bufio.Reader) (Request, error) {
	if p.protocol == "http" {
		req, err := http.ReadRequest(r)
		if err != nil {
			return Request{}, err
		}
		if req.Method != http.MethodConnect {
			return Request{}, errors.New("CONNECT required")
		}
		return Request{Command: req.Method, Authority: req.Host}, nil
	}
	var greeting [2]byte
	if _, err := io.ReadFull(r, greeting[:]); err != nil {
		return Request{}, err
	}
	if greeting[0] != 5 || greeting[1] == 0 {
		return Request{}, errors.New("invalid SOCKS5 greeting")
	}
	methods := make([]byte, greeting[1])
	if _, err := io.ReadFull(r, methods); err != nil {
		return Request{}, err
	}
	if !strings.ContainsRune(string(methods), 0) {
		_, _ = c.Write([]byte{5, 255})
		return Request{}, errors.New("SOCKS5 no-auth method required")
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return Request{}, err
	}
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return Request{}, err
	}
	if header[0] != 5 || header[1] != 1 || header[2] != 0 {
		return Request{}, errors.New("invalid SOCKS5 CONNECT")
	}
	var host string
	switch header[3] {
	case 1, 4:
		n := net.IPv4len
		if header[3] == 4 {
			n = net.IPv6len
		}
		address := make([]byte, n)
		if _, err := io.ReadFull(r, address); err != nil {
			return Request{}, err
		}
		host = net.IP(address).String()
	case 3:
		n, err := r.ReadByte()
		if err != nil {
			return Request{}, err
		}
		if n == 0 {
			return Request{}, errors.New("empty SOCKS5 hostname")
		}
		address := make([]byte, int(n))
		if _, err := io.ReadFull(r, address); err != nil {
			return Request{}, err
		}
		host = string(address)
	default:
		return Request{}, errors.New("unsupported SOCKS5 address type")
	}
	var port [2]byte
	if _, err := io.ReadFull(r, port[:]); err != nil {
		return Request{}, err
	}
	return Request{Command: "CONNECT", Authority: net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port[:]))))}, nil
}

func (p *Proxy) reject(c net.Conn) {
	if p.protocol == "socks5" {
		_, _ = c.Write([]byte{5, 2, 0, 1, 127, 0, 0, 1, 0, 0})
		return
	}
	headers := p.opts.RejectHeaders.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	if headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", "text/html")
	}
	response := http.Response{StatusCode: http.StatusProxyAuthRequired, ProtoMajor: 1, ProtoMinor: 1,
		Header: headers, Body: io.NopCloser(strings.NewReader(p.opts.RejectBody)), ContentLength: int64(len(p.opts.RejectBody)), Close: true}
	_ = response.Write(c)
}

func (p *Proxy) success() []byte {
	if p.protocol == "http" {
		return []byte(fmt.Sprintf("HTTP/1.1 %d Connection Established\r\n\r\n", p.opts.HTTPConnectStatus))
	}
	return []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}
}

func (p *Proxy) trickle(c net.Conn, r io.Reader) {
	peerClosed := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, r); close(peerClosed) }()
	defer func() { _ = c.Close(); <-peerClosed }()
	for _, b := range p.success() {
		timer := time.NewTimer(p.opts.TrickleInterval)
		select {
		case <-peerClosed:
			timer.Stop()
			return
		case <-p.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if _, err := c.Write([]byte{b}); err != nil {
			return
		}
	}
	<-peerClosed
}

func (p *Proxy) tunnel(c net.Conn, r io.Reader, authority string) {
	up, err := p.dial(p.ctx, "tcp", authority)
	if err != nil {
		if p.protocol == "http" {
			_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		} else {
			_, _ = c.Write([]byte{5, 1, 0, 1, 127, 0, 0, 1, 0, 0})
		}
		return
	}
	p.mu.Lock()
	if p.stopping {
		p.mu.Unlock()
		_ = up.Close()
		return
	}
	p.conns[up] = struct{}{}
	p.mu.Unlock()
	defer func() { _ = up.Close(); p.mu.Lock(); delete(p.conns, up); p.mu.Unlock() }()
	if _, err = c.Write(p.success()); err != nil {
		return
	}
	done := make(chan struct{})
	go func() { _, _ = io.Copy(up, r); _ = up.Close(); close(done) }()
	_, _ = io.Copy(c, up)
	_ = c.Close()
	_ = up.Close()
	<-done
}

func (p *Proxy) notifyLocked() { close(p.changed); p.changed = make(chan struct{}) }

func validateMode(mode Mode) {
	switch mode {
	case Tunnel, Silent, Reject, Trickle:
	default:
		panic(fmt.Sprintf("proxytest: unsupported mode %q", mode))
	}
}

func dialLoopback(ctx context.Context, network, authority string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(authority)
	if err != nil {
		return nil, err
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.IsLoopback() {
		return nil, errors.New("proxytest: default dial requires a literal loopback target")
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, authority)
}
