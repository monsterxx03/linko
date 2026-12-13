package proxy

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/monsterxx03/linko/pkg/config"
	"github.com/monsterxx03/linko/pkg/mitm"
)

// TestRelayBidirectionalTerminatesWhenPeerCloses verifies that when one peer
// disconnects, relayBidirectional returns promptly instead of leaving the
// opposite copy blocked on Read forever (goroutine/fd leak regression test).
// net.Pipe connections do not implement CloseWrite, so this exercises the
// full-close fallback path of closeWrite.
func TestRelayBidirectionalTerminatesWhenPeerCloses(t *testing.T) {
	p := &TransparentProxy{}

	clientProxy, clientPeer := net.Pipe()
	targetProxy, targetPeer := net.Pipe()
	defer targetPeer.Close()

	done := make(chan struct{})
	go func() {
		_, _ = p.relayBidirectional(clientProxy, targetProxy)
		close(done)
	}()

	// Client disconnects while the target side stays open.
	_ = clientPeer.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relayBidirectional did not return after one peer closed (goroutine leak)")
	}
}

// TestRelayBidirectionalHalfClosePreservesInFlightData verifies the TCP
// half-close path: after the client closes its write side, the target must
// see EOF (so it can finish up) while data it sends afterwards is still
// delivered back to the client without truncation.
func TestRelayBidirectionalHalfClosePreservesInFlightData(t *testing.T) {
	// Backend: drains the request until EOF, then sends a final response.
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backendLn.Close()

	go func() {
		srv, err := backendLn.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, srv) // returns when the relay half-closes the write side
		_, _ = srv.Write([]byte("final-response"))
		_ = srv.Close()
	}()

	// Client-side connection pair.
	clientLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer clientLn.Close()

	proxyClientCh := make(chan net.Conn, 1)
	go func() {
		if c, err := clientLn.Accept(); err == nil {
			proxyClientCh <- c
		}
	}()

	clientApp, err := net.Dial("tcp", clientLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientApp.Close()
	proxyClient := <-proxyClientCh

	target, err := net.Dial("tcp", backendLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	p := &TransparentProxy{}
	done := make(chan struct{})
	go func() {
		_, _ = p.relayBidirectional(proxyClient, target)
		close(done)
	}()

	// Client sends its request, then half-closes the write side but keeps reading.
	if _, err := clientApp.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := clientApp.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}

	// The final response must still arrive intact (no truncation).
	if err := clientApp.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(clientApp)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if string(got) != "final-response" {
		t.Fatalf("response truncated or corrupted: got %q, want %q", got, "final-response")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relayBidirectional did not terminate after both sides closed")
	}
}

func TestTransparentProxy_HandleConnection_DirectAndUpstream(t *testing.T) {
	// Echo backend server.
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backendLn.Close()
	backendAddr := backendLn.Addr().(*net.TCPAddr)

	go func() {
		for {
			srv, err := backendLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(srv)
		}
	}()

	p := NewTransparentProxy("127.0.0.1:0", NewUpstreamClient(config.UpstreamConfig{}))
	p.originalDstFn = func(net.Conn) (OriginalDst, error) {
		return OriginalDst{IP: backendAddr.IP, Port: backendAddr.Port}, nil
	}

	if err := p.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer p.Stop()

	conn, err := net.DialTimeout("tcp", p.server.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("ping-direct")); err != nil {
		t.Fatal(err)
	}
	_ = conn.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if string(got) != "ping-direct" {
		t.Fatalf("got %q, want %q", string(got), "ping-direct")
	}
}

func writeTestCAFiles(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "ca.crt")
	keyPath = filepath.Join(dir, "ca.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestMITMHandler_WhitelistAndFallbackPreservesClientHello(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	certPath, keyPath := writeTestCAFiles(t)
	mgr, err := mitm.NewManager(mitm.ManagerConfig{
		CACertPath:   certPath,
		CAKeyPath:    keyPath,
		CertCacheDir: t.TempDir(),
		Enabled:      true,
	}, logger)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	p := NewTransparentProxy("127.0.0.1:0", NewUpstreamClient(config.UpstreamConfig{}))
	mh := NewMITMHandler(p, mgr, []string{"allowed.example.com", "*.wildcard.test"}, logger)

	if !mh.isInWhitelist("allowed.example.com") {
		t.Error("expected exact domain match")
	}
	if !mh.isInWhitelist("sub.wildcard.test") {
		t.Error("expected wildcard domain match")
	}
	if mh.isInWhitelist("bypass.example.com") {
		t.Error("unexpected match for bypass domain")
	}

	clientConn, clientPeer := net.Pipe()
	defer clientConn.Close()

	errCh := make(chan error, 1)
	go func() {
		tlsConn := tls.Client(clientPeer, &tls.Config{
			InsecureSkipVerify: true,
			ServerName:         "bypass.example.com",
		})
		errCh <- tlsConn.Handshake()
		_ = tlsConn.Close()
	}()

	wrapped, err := mh.HandleConnection(clientConn, OriginalDst{IP: net.IPv4(127, 0, 0, 1), Port: 443})
	if err != nil {
		t.Fatalf("HandleConnection failed: %v", err)
	}
	if wrapped == nil {
		t.Fatal("expected non-nil wrapped BufferedConn when domain is not in whitelist")
	}

	// Reading from wrapped must replay the TLS ClientHello record intact.
	var peek [5]byte
	if _, err := io.ReadFull(wrapped, peek[:]); err != nil {
		t.Fatalf("ReadFull from wrapped BufferedConn failed: %v", err)
	}
	if peek[0] != 0x16 {
		t.Fatalf("first byte = 0x%x, want 0x16 (TLS Handshake)", peek[0])
	}
	_ = clientPeer.Close()
	<-errCh
}
