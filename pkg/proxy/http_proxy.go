package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/monsterxx03/linko/pkg/mitm"
)

// HTTPProxy is an explicit HTTP/HTTPS forward proxy that performs MITM
// inspection using the same MITMHandler and UpstreamClient as TransparentProxy.
// It is used when launching a target CLI with HTTP_PROXY / HTTPS_PROXY env vars
// so proxy-aware requests are intercepted and forwarded to the upstream proxy.
type HTTPProxy struct {
	listenAddr  string
	listener    net.Listener
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	upstream    *UpstreamClient
	mitmHandler *MITMHandler
	logger      *slog.Logger
}

// NewHTTPProxy creates a new explicit HTTP/HTTPS proxy bound to listenAddr
// (typically "127.0.0.1:0" for an ephemeral port).
func NewHTTPProxy(listenAddr string, upstream *UpstreamClient, logger *slog.Logger) *HTTPProxy {
	ctx, cancel := context.WithCancel(context.Background())
	if logger == nil {
		logger = slog.Default()
	}
	return &HTTPProxy{
		listenAddr: listenAddr,
		ctx:        ctx,
		cancel:     cancel,
		upstream:   upstream,
		logger:     logger,
	}
}

// SetMITMHandler attaches the MITM handler used to decrypt and inspect traffic.
func (p *HTTPProxy) SetMITMHandler(handler *MITMHandler) {
	p.mitmHandler = handler
}

// Start starts listening and accepting proxy connections.
func (p *HTTPProxy) Start() error {
	ln, err := net.Listen("tcp", p.listenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", p.listenAddr, err)
	}
	p.listener = ln
	p.wg.Go(p.acceptLoop)
	p.logger.Info("Explicit HTTP proxy listening", "address", ln.Addr().String())
	return nil
}

// Addr returns the bound listen address (host:port), or empty if not started.
func (p *HTTPProxy) Addr() string {
	if p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

// URL returns the http:// URL clients should use for HTTP_PROXY / HTTPS_PROXY.
func (p *HTTPProxy) URL() string {
	addr := p.Addr()
	if addr == "" {
		return ""
	}
	return "http://" + addr
}

// Stop closes the listener and cancels the proxy context.
func (p *HTTPProxy) Stop() {
	p.cancel()
	if p.listener != nil {
		_ = p.listener.Close()
	}
}

func (p *HTTPProxy) acceptLoop() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			select {
			case <-p.ctx.Done():
				return
			default:
				p.logger.Debug("explicit proxy accept error", "error", err)
				continue
			}
		}
		p.wg.Go(func() { p.handleConn(conn) })
	}
}

func (p *HTTPProxy) handleConn(clientConn net.Conn) {
	defer clientConn.Close()

	_ = clientConn.SetReadDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(clientConn)
	req, err := http.ReadRequest(br)
	if err != nil {
		if err != io.EOF {
			p.logger.Debug("explicit proxy failed to read request", "error", err)
		}
		return
	}
	_ = clientConn.SetReadDeadline(time.Time{})

	if req.Method == http.MethodConnect {
		p.handleConnect(clientConn, br, req)
		return
	}
	p.handlePlainHTTP(clientConn, br, req)
}

func (p *HTTPProxy) handleConnect(clientConn net.Conn, br *bufio.Reader, req *http.Request) {
	host, port, err := parseHostPort(req.Host, 443)
	if err != nil {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return
	}

	// Acknowledge the tunnel before inspecting the tunneled bytes.
	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// Preserve any bytes already buffered by bufio.Reader.
	conn := wrapBufferedConn(clientConn, br)

	// Peek the first byte to see whether the tunnel carries TLS (record type 0x16).
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	peekReader := mitm.NewPeekReader(conn)
	firstByte, err := peekReader.Peek(1)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	buffered := drainPeekReader(peekReader)
	conn = &BufferedConn{Conn: conn, buffered: buffered}

	if firstByte[0] == 0x16 && p.mitmHandler != nil && p.mitmHandler.IsEnabled() {
		passthru, err := p.mitmHandler.HandleHostConnection(conn, host, port, p.upstream)
		if err != nil {
			p.logger.Debug("explicit proxy MITM error", "host", host, "port", port, "error", err)
			return
		}
		if passthru == nil {
			// MITM handled the connection to completion.
			return
		}
		conn = passthru
	}

	// Non-TLS or non-whitelisted: relay directly (via upstream if enabled).
	targetConn, err := p.dialTarget(host, port)
	if err != nil {
		p.logger.Debug("explicit proxy dial failed", "host", host, "port", port, "error", err)
		return
	}
	defer targetConn.Close()

	relayRawBidirectional(conn, targetConn)
}

func (p *HTTPProxy) handlePlainHTTP(clientConn net.Conn, br *bufio.Reader, req *http.Request) {
	hostHeader := req.URL.Host
	if hostHeader == "" {
		hostHeader = req.Host
	}
	host, port, err := parseHostPort(hostHeader, 80)
	if err != nil {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return
	}

	targetConn, err := p.dialTarget(host, port)
	if err != nil {
		p.logger.Debug("explicit proxy plain HTTP dial failed", "host", host, "port", port, "error", err)
		_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer targetConn.Close()

	// Rewrite proxy-form request to origin-form HTTP/1.1 with Connection: close
	// so the inspected bidirectional relay terminates cleanly after the response.
	outReq := req.Clone(p.ctx)
	outReq.RequestURI = ""
	outReq.URL.Scheme = ""
	outReq.URL.Host = ""
	if outReq.URL.Path == "" {
		outReq.URL.Path = "/"
	}
	outReq.Host = hostHeader
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Del("Proxy-Authorization")
	outReq.Header.Set("Connection", "close")
	outReq.Close = true

	var reqBuf bytes.Buffer
	if err := outReq.Write(&reqBuf); err != nil {
		p.logger.Debug("explicit proxy failed to serialize HTTP request", "error", err)
		return
	}

	// Use a one-shot reader for the client->server direction so the relay ends
	// immediately after sending this request + receiving the response, without
	// blocking on a keep-alive client that holds its socket open in a pool.
	wrappedClient := &oneShotReadConn{Conn: clientConn, reader: bytes.NewReader(reqBuf.Bytes())}

	if p.mitmHandler != nil && p.mitmHandler.IsEnabled() {
		inspected, err := p.mitmHandler.RelayPlainHTTP(wrappedClient, targetConn, host)
		if err != nil {
			p.logger.Debug("explicit proxy plain HTTP inspect error", "host", host, "error", err)
			return
		}
		if inspected {
			return
		}
	}

	relayRawBidirectional(wrappedClient, targetConn)
}

// oneShotReadConn serves Read exclusively from an in-memory reader and returns
// io.EOF once drained, while delegating Write/Close/etc. to the underlying conn.
type oneShotReadConn struct {
	net.Conn
	reader *bytes.Reader
}

func (c *oneShotReadConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (p *HTTPProxy) dialTarget(host string, port int) (net.Conn, error) {
	if p.upstream != nil && p.upstream.IsEnabled() {
		return p.upstream.Connect(host, port)
	}
	return net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 15*time.Second)
}

func parseHostPort(raw string, defaultPort int) (string, int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, fmt.Errorf("empty host")
	}
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		// Handle bare host or bracketed IPv6 without port.
		host = strings.TrimPrefix(strings.TrimSuffix(raw, "]"), "[")
		if host == "" {
			return "", 0, fmt.Errorf("invalid host %q", raw)
		}
		return host, defaultPort, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, port, nil
}

func wrapBufferedConn(conn net.Conn, br *bufio.Reader) net.Conn {
	n := br.Buffered()
	if n <= 0 {
		return conn
	}
	leftover := make([]byte, n)
	_, _ = io.ReadFull(br, leftover)
	return &BufferedConn{Conn: conn, buffered: leftover}
}

func drainPeekReader(r *mitm.PeekReader) []byte {
	n := r.Buffered()
	if n <= 0 {
		return nil
	}
	buf := make([]byte, n)
	_, _ = r.Read(buf)
	return buf
}

func relayRawBidirectional(client, target net.Conn) {
	var wg sync.WaitGroup
	relay := func(dst, src net.Conn) {
		buf := bufferPool.Get().([]byte)
		defer bufferPool.Put(buf)
		_, _ = io.CopyBuffer(dst, src, buf)
		closeWrite(dst)
	}
	wg.Go(func() { relay(target, client) })
	wg.Go(func() { relay(client, target) })
	wg.Wait()
}
