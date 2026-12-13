package mitm

import (
	"bytes"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

// TestRelayTrafficTerminatesWhenPeerCloses verifies that when one peer
// disconnects, relayTraffic returns promptly instead of leaving the opposite
// copy blocked on Read forever (goroutine leak regression test).
func TestRelayTrafficTerminatesWhenPeerCloses(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewConnectionHandler(nil, logger, nil, NewInspectorChain(), nil)

	clientProxy, clientPeer := net.Pipe()
	serverProxy, serverPeer := net.Pipe()
	defer serverPeer.Close()

	done := make(chan struct{})
	go func() {
		_ = h.relayTraffic(clientProxy, serverProxy, "example.com")
		close(done)
	}()

	// Client disconnects while the server side stays open.
	_ = clientPeer.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relayTraffic did not return after client closed (goroutine leak)")
	}
}

// newTestSiteCert issues a site certificate for handshake tests.
func newTestSiteCert(t *testing.T, hostname string) *tls.Certificate {
	t.Helper()
	caCert, caKey := generateTestCA(t)
	scm, err := NewSiteCertManager(caCert, caKey, t.TempDir(), time.Hour)
	if err != nil {
		t.Fatalf("failed to create site cert manager: %v", err)
	}
	cert, err := scm.GetCertificate(hostname)
	if err != nil {
		t.Fatalf("failed to get site certificate: %v", err)
	}
	return cert
}

// doHandshake runs a client/server TLS handshake over an in-memory pipe and
// returns both handshake results. The raw pipe connections are closed via
// t.Cleanup: closing a *tls.Conn over a synchronous net.Pipe would block up
// to 5s in closeNotify() waiting for the peer to read the alert.
func doHandshake(t *testing.T, serverCfg, clientCfg *tls.Config) (serverConn, clientConn *tls.Conn, serverErr, clientErr error) {
	t.Helper()
	serverRaw, clientRaw := net.Pipe()
	t.Cleanup(func() {
		serverRaw.Close()
		clientRaw.Close()
	})
	serverConn = tls.Server(serverRaw, serverCfg)
	clientConn = tls.Client(clientRaw, clientCfg)

	sErrCh := make(chan error, 1)
	cErrCh := make(chan error, 1)
	go func() { sErrCh <- serverConn.Handshake() }()
	go func() { cErrCh <- clientConn.Handshake() }()

	deadline := time.After(3 * time.Second)
	for range 2 {
		select {
		case serverErr = <-sErrCh:
		case clientErr = <-cErrCh:
		case <-deadline:
			t.Fatal("TLS handshake timed out")
		}
	}
	return serverConn, clientConn, serverErr, clientErr
}

// TestALPNForcesHTTP11 verifies that a client offering h2 is negotiated down
// to HTTP/1.1 and that a warning is logged about the forced downgrade.
func TestALPNForcesHTTP11(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	h := NewConnectionHandler(nil, logger, nil, NewInspectorChain(), nil)

	serverCfg := h.newClientTLSConfig(newTestSiteCert(t, "example.com"), "example.com")
	if len(serverCfg.NextProtos) != 1 || serverCfg.NextProtos[0] != alpnHTTP11 {
		t.Fatalf("server NextProtos = %v, want [%q]", serverCfg.NextProtos, alpnHTTP11)
	}

	server, client, serverErr, clientErr := doHandshake(t, serverCfg, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "example.com",
		NextProtos:         []string{alpnH2, alpnHTTP11},
	})

	if clientErr != nil {
		t.Fatalf("client handshake failed: %v", clientErr)
	}
	if serverErr != nil {
		t.Fatalf("server handshake failed: %v", serverErr)
	}
	if proto := client.ConnectionState().NegotiatedProtocol; proto != alpnHTTP11 {
		t.Fatalf("client negotiated protocol = %q, want %q", proto, alpnHTTP11)
	}
	if proto := server.ConnectionState().NegotiatedProtocol; proto != alpnHTTP11 {
		t.Fatalf("server negotiated protocol = %q, want %q", proto, alpnHTTP11)
	}
	if !strings.Contains(logBuf.String(), "forcing HTTP/1.1") {
		t.Fatalf("expected warning about forced HTTP/1.1, got logs: %q", logBuf.String())
	}
}

// TestALPNRejectsH2OnlyClient verifies that a client offering only h2 fails
// the handshake explicitly instead of silently bypassing inspection.
func TestALPNRejectsH2OnlyClient(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewConnectionHandler(nil, logger, nil, NewInspectorChain(), nil)
	serverCfg := h.newClientTLSConfig(newTestSiteCert(t, "example.com"), "example.com")

	_, _, serverErr, clientErr := doHandshake(t, serverCfg, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "example.com",
		NextProtos:         []string{alpnH2},
	})

	if clientErr == nil {
		t.Fatal("expected client handshake to fail for h2-only client")
	}
	if serverErr == nil {
		t.Fatal("expected server handshake to fail for h2-only client")
	}
}

// TestALPNAbsentClientStillWorks verifies that a client not offering ALPN at
// all handshakes fine (HTTP/1.1 by default) and triggers no h2 warning.
func TestALPNAbsentClientStillWorks(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	h := NewConnectionHandler(nil, logger, nil, NewInspectorChain(), nil)
	serverCfg := h.newClientTLSConfig(newTestSiteCert(t, "example.com"), "example.com")

	_, client, serverErr, clientErr := doHandshake(t, serverCfg, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "example.com",
	})

	if clientErr != nil {
		t.Fatalf("client handshake failed: %v", clientErr)
	}
	if serverErr != nil {
		t.Fatalf("server handshake failed: %v", serverErr)
	}
	if proto := client.ConnectionState().NegotiatedProtocol; proto != "" {
		t.Fatalf("negotiated protocol = %q, want empty (no ALPN)", proto)
	}
	if strings.Contains(logBuf.String(), "forcing HTTP/1.1") {
		t.Fatalf("unexpected h2 warning for ALPN-less client, got logs: %q", logBuf.String())
	}
}

// closeRecordingInspector records OnConnectionClosed notifications.
type closeRecordingInspector struct {
	*BaseInspector
	closed chan string
}

func (r *closeRecordingInspector) Inspect(direction Direction, data []byte, hostname string, connectionID, requestID string) ([]byte, error) {
	return data, nil
}

func (r *closeRecordingInspector) OnConnectionClosed(connectionID string) {
	r.closed <- connectionID
}

// TestRelayTrafficNotifiesInspectorsOnClose verifies that relayTraffic fans
// out a connection-close notification to inspectors implementing the
// connectionCloseListener interface.
func TestRelayTrafficNotifiesInspectorsOnClose(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	chain := NewInspectorChain()
	recorder := &closeRecordingInspector{
		BaseInspector: NewBaseInspector("recorder", ""),
		closed:        make(chan string, 1),
	}
	chain.Add(recorder)
	h := NewConnectionHandler(nil, logger, nil, chain, nil)

	clientProxy, clientPeer := net.Pipe()
	serverProxy, serverPeer := net.Pipe()
	defer serverPeer.Close()

	done := make(chan struct{})
	go func() {
		_ = h.relayTraffic(clientProxy, serverProxy, "example.com")
		close(done)
	}()
	_ = clientPeer.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relayTraffic did not return after client closed")
	}

	select {
	case connID := <-recorder.closed:
		if connID == "" {
			t.Error("OnConnectionClosed called with empty connectionID")
		}
	case <-time.After(time.Second):
		t.Fatal("OnConnectionClosed was not called")
	}
}

// TestRelayTrafficStripsBrotliFromAcceptEncoding verifies end-to-end that
// relayTraffic strips br from Accept-Encoding on inspected connections before
// forwarding to the upstream server while keeping the request body intact.
func TestRelayTrafficStripsBrotliFromAcceptEncoding(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := NewEventBus(logger, 20)
	chain := NewInspectorChain()
	chain.Add(NewLLMInspector(logger, bus, ""))
	h := NewConnectionHandler(nil, logger, nil, chain, nil)

	clientProxy, clientPeer := net.Pipe()
	serverProxy, serverPeer := net.Pipe()

	relayDone := make(chan struct{})
	go func() {
		_ = h.relayTraffic(clientProxy, serverProxy, "api.anthropic.com")
		close(relayDone)
	}()

	reqBody := `{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"hi"}]}`
	req := "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nAccept-Encoding: gzip, deflate, br, zstd\r\nContent-Type: application/json\r\nContent-Length: " +
		string([]byte{byte('0' + len(reqBody)/10), byte('0' + len(reqBody)%10)}) +
		"\r\n\r\n" + reqBody

	receivedCh := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, serverPeer)
		receivedCh <- buf.String()
	}()

	if _, err := clientPeer.Write([]byte(req)); err != nil {
		t.Fatalf("client write failed: %v", err)
	}
	_ = clientPeer.Close()

	select {
	case got := <-receivedCh:
		if strings.Contains(got, "br") || strings.Contains(got, "zstd") {
			t.Fatalf("upstream received br/zstd in Accept-Encoding:\n%s", got)
		}
		if !strings.Contains(got, "Accept-Encoding: gzip, deflate\r\n") {
			t.Fatalf("expected Accept-Encoding: gzip, deflate, got:\n%s", got)
		}
		if !strings.HasSuffix(got, reqBody) {
			t.Fatalf("request body corrupted:\n%s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serverPeer read")
	}

	_ = serverPeer.Close()
	select {
	case <-relayDone:
	case <-time.After(2 * time.Second):
		t.Fatal("relayTraffic did not return")
	}
}

// TestHandleConnection_ClientHandshakeTimeout verifies that a client opening
// a TCP connection and stalling before sending TLS ClientHello fails cleanly
// within the handshake deadline rather than leaking the goroutine forever.
func TestHandleConnection_ClientHandshakeTimeout(t *testing.T) {
	origHandshake := defaultTLSHandshakeTimeout
	defaultTLSHandshakeTimeout = 80 * time.Millisecond
	t.Cleanup(func() { defaultTLSHandshakeTimeout = origHandshake })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	caCert, caKey := generateTestCA(t)
	scm, err := NewSiteCertManager(caCert, caKey, t.TempDir(), time.Hour)
	if err != nil {
		t.Fatalf("NewSiteCertManager failed: %v", err)
	}

	h := NewConnectionHandler(scm, logger, nil, NewInspectorChain(), nil)
	clientProxy, clientPeer := net.Pipe()
	defer clientPeer.Close()

	done := make(chan error, 1)
	go func() {
		done <- h.HandleConnection(clientProxy, net.ParseIP("127.0.0.1"), 443)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected handshake timeout error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HandleConnection hung without timing out")
	}
}

type splitMethodInspector struct {
	*BaseInspector
	requestIDs []string
	payloads   []string
}

func (s *splitMethodInspector) Inspect(_ Direction, data []byte, _ string, _, requestID string) ([]byte, error) {
	s.requestIDs = append(s.requestIDs, requestID)
	s.payloads = append(s.payloads, string(data))
	return data, nil
}

func TestInspectReader_SplitHTTPMethodPrefix(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	chain := NewInspectorChain()
	rec := &splitMethodInspector{BaseInspector: NewBaseInspector("rec", "")}
	chain.Add(rec)

	chunks := [][]byte{
		[]byte("GET /health HTTP/1.1\r\nHost: a.com\r\n\r\n"),
		[]byte("PO"),
		[]byte("ST /v1/messages HTTP/1.1\r\nHost: a.com\r\nContent-Length: 2\r\n\r\n{}"),
	}
	ir := NewInspectReader(&splitChunksReader{chunks: chunks}, chain, "a.com", DirectionClientToServer, logger, NewRequestIDGenerator("c1"))
	got, err := io.ReadAll(ir)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	wantAll := "GET /health HTTP/1.1\r\nHost: a.com\r\n\r\nPOST /v1/messages HTTP/1.1\r\nHost: a.com\r\nContent-Length: 2\r\n\r\n{}"
	if string(got) != wantAll {
		t.Fatalf("relayed bytes mismatch: got %q", string(got))
	}
	if len(rec.requestIDs) != 2 || rec.requestIDs[0] != "c1-1" || rec.requestIDs[1] != "c1-2" {
		t.Fatalf("requestIDs = %v, want [c1-1 c1-2]", rec.requestIDs)
	}
	if !strings.HasPrefix(rec.payloads[1], "POST ") {
		t.Fatalf("second inspected payload = %q, want prefix 'POST '", rec.payloads[1])
	}
}

type splitChunksReader struct {
	chunks [][]byte
	idx    int
}

func (s *splitChunksReader) Read(p []byte) (int, error) {
	if s.idx >= len(s.chunks) {
		return 0, io.EOF
	}
	n := copy(p, s.chunks[s.idx])
	s.chunks[s.idx] = s.chunks[s.idx][n:]
	if len(s.chunks[s.idx]) == 0 {
		s.idx++
	}
	return n, nil
}
