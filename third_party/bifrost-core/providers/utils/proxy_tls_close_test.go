package utils

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A completed TLS connection must relinquish its proxy capacity promptly even
// when its peer never reads close_notify. net.Pipe supplies deterministic write
// backpressure without an external service or a kernel socket-buffer race.
func TestProxyTLSCloseReleasesLeaseWhenPeerStopsReading(t *testing.T) {
	certificate, roots := proxyCloseTestCertificate(t)
	clientRaw, peerRaw := net.Pipe()
	var closeDone <-chan struct{}
	t.Cleanup(func() {
		// Close the raw pipes first: TLS Close itself is the behavior under test
		// and cannot be relied on to clean up a failed regression promptly.
		_ = clientRaw.Close()
		_ = peerRaw.Close()
		if closeDone != nil {
			select {
			case <-closeDone:
			case <-time.After(time.Second):
				t.Error("cleanup: TLS close did not exit after raw pipes closed")
			}
		}
	})

	observed := &proxyCloseObservedConn{Conn: clientRaw, writeStarted: make(chan struct{})}
	clientTLS := tls.Client(observed, &tls.Config{
		RootCAs: roots, ServerName: "proxy-close.test",
		MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
	})
	peerTLS := tls.Server(peerRaw, &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	handshakes := make(chan error, 2)
	go func() { handshakes <- clientTLS.HandshakeContext(ctx) }()
	go func() { handshakes <- peerTLS.HandshakeContext(ctx) }()
	for range 2 {
		select {
		case err := <-handshakes:
			if err != nil {
				t.Fatalf("TLS handshake: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("TLS handshake did not complete before its deadline")
		}
	}
	if !clientTLS.ConnectionState().HandshakeComplete || !peerTLS.ConnectionState().HandshakeComplete {
		t.Fatal("both TLS endpoints must complete their handshake")
	}
	// Neither endpoint performs another read. Any TLS shutdown write is now
	// guaranteed to block until its deadline or until the raw pipe is closed.
	observed.observe.Store(true)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	released := make(chan struct{})
	var releaseOnce sync.Once
	lease := &proxyLeaseConn{Conn: clientTLS, release: func() {
		releaseOnce.Do(func() { <-slots; close(released) })
	}}
	done := make(chan struct{})
	closeDone = done
	start := time.Now()
	go func() {
		_ = lease.Close()
		close(done)
	}()

	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	closeSignal, releaseSignal, writeSignal := (<-chan struct{})(done), (<-chan struct{})(released), (<-chan struct{})(observed.writeStarted)
	var returned, capacityReleased, shutdownWrite bool
	for !returned || !capacityReleased {
		select {
		case <-closeSignal:
			returned = true
			closeSignal = nil
		case <-releaseSignal:
			capacityReleased = true
			releaseSignal = nil
		case <-writeSignal:
			shutdownWrite = true
			writeSignal = nil
		case <-timer.C:
			t.Errorf("TLS close exceeded 1.2s: returned=%v capacity_released=%v blocked_shutdown_write=%v occupied_slots=%d elapsed=%s", returned, capacityReleased, shutdownWrite, len(slots), time.Since(start))
			return
		}
	}
	if len(slots) != 0 {
		t.Fatal("TLS close returned without releasing proxy capacity")
	}
	t.Logf("TLS close and capacity release completed in %s", time.Since(start))
}

type proxyCloseObservedConn struct {
	net.Conn
	observe      atomic.Bool
	writeStarted chan struct{}
	writeOnce    sync.Once
}

func (c *proxyCloseObservedConn) Write(p []byte) (int, error) {
	if c.observe.Load() {
		c.writeOnce.Do(func() { close(c.writeStarted) })
	}
	return c.Conn.Write(p)
}

func proxyCloseTestCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"proxy-close.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:        true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}
