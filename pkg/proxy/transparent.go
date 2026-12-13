package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

// bufferPool reduces allocations for relay buffers.
var bufferPool = &sync.Pool{
	New: func() any {
		return make([]byte, 16*1024)
	},
}

type OriginalDst struct {
	IP   net.IP
	Port int
}

// TransparentProxy represents a transparent proxy
type TransparentProxy struct {
	listenAddr    string
	server        net.Listener
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	upstream      *UpstreamClient
	mitmHandler   *MITMHandler        // MITM handler for HTTPS traffic
	mitmEnabled   bool                // Whether MITM is enabled
	onPanic       func(recovered any) // Callback when a goroutine panics
	originalDstFn func(net.Conn) (OriginalDst, error)
}

// NewTransparentProxy creates a new transparent proxy
func NewTransparentProxy(listenAddr string, upstream *UpstreamClient) *TransparentProxy {
	ctx, cancel := context.WithCancel(context.Background())
	return &TransparentProxy{
		listenAddr: listenAddr,
		ctx:        ctx,
		cancel:     cancel,
		upstream:   upstream,
	}
}

// Start starts the transparent proxy
func (p *TransparentProxy) Start() error {
	listener, err := net.Listen("tcp", p.listenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", p.listenAddr, err)
	}

	p.server = listener

	p.wg.Go(p.acceptLoop)

	if p.upstream.IsEnabled() {
		slog.Info("Transparent proxy listening", "address", p.listenAddr, "upstream_type", p.upstream.GetConfig().Type, "upstream_addr", p.upstream.GetConfig().Addr, "mode", "proxy")
	} else {
		slog.Info("Transparent proxy listening", "address", p.listenAddr, "mode", "direct")
	}
	return nil
}

// Stop stops the transparent proxy
func (p *TransparentProxy) Stop() {
	p.cancel()

	if p.server != nil {
		p.server.Close()
	}

	slog.Info("Transparent proxy stopped")
}

// acceptLoop accepts incoming connections
func (p *TransparentProxy) acceptLoop() {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic in acceptLoop", "panic", r)
			if p.onPanic != nil {
				p.onPanic(r)
			}
		}
	}()

	for {
		conn, err := p.server.Accept()
		if err != nil {
			select {
			case <-p.ctx.Done():
				return
			default:
				slog.Error("Accept error", "error", err)
				continue
			}
		}

		p.wg.Go(func() { p.handleConnection(conn) })
	}
}

// handleConnection handles a single connection
func (p *TransparentProxy) handleConnection(clientConn net.Conn) {
	defer clientConn.Close()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic in handleConnection", "panic", r, "remote", clientConn.RemoteAddr())
			if p.onPanic != nil {
				p.onPanic(r)
			}
		}
	}()

	// Get original destination from connection
	dstFn := p.originalDstFn
	if dstFn == nil {
		dstFn = p.getOriginalDestination
	}
	originalDst, err := dstFn(clientConn)
	if err != nil {
		slog.Error("Failed to get original destination", "error", err)
		return
	}

	slog.Debug("Proxying connection", "from", clientConn.RemoteAddr(), "to", "dst", "ip", originalDst.IP, "port", originalDst.Port)

	// For HTTPS (443) traffic, check if MITM is enabled
	if originalDst.Port == 443 && p.mitmEnabled && p.mitmHandler != nil {
		// Try MITM, if it fails (e.g., not in whitelist), continue with normal TCP proxy
		mitmConn, err := p.mitmHandler.HandleConnection(clientConn, originalDst)
		if err != nil {
			slog.Debug("MITM skipped, using normal TCP proxy", "target", originalDst, "error", err)
			// Continue to normal TCP proxy below
		} else if mitmConn == nil {
			// MITM succeeded, connection handled
			return
		} else {
			// MITM skipped but returned a wrapped connection with buffered data
			// Use this connection for normal TCP proxy
			clientConn = mitmConn
		}
	}

	// Connect to target
	var targetConn net.Conn
	targetHost := originalDst.IP.String()
	targetPort := originalDst.Port
	if p.upstream != nil && p.upstream.IsEnabled() {
		targetConn, err = p.upstream.Connect(targetHost, targetPort)
		if err != nil {
			slog.Error("Failed to connect via upstream proxy", "target", originalDst, "error", err)
			return
		}
	} else {
		targetConn, err = net.DialTimeout("tcp", net.JoinHostPort(targetHost, fmt.Sprintf("%d", targetPort)), 15*time.Second)
		if err != nil {
			slog.Error("Failed to connect to target", "target", originalDst, "error", err)
			return
		}
	}
	defer targetConn.Close()

	// Relay data
	p.relayBidirectional(clientConn, targetConn)
}

// relayBidirectional relays data between client and target.
// When one direction finishes, EOF is propagated to the other connection
// (TCP half-close when supported) so its copy can terminate. Without this,
// a peer closing one direction would leave the other copy blocked on Read
// forever, leaking goroutines and file descriptors.
func (p *TransparentProxy) relayBidirectional(client, target net.Conn) (int64, error) {
	var (
		totalBytes int64
		firstErr   error
		mu         sync.Mutex
		wg         sync.WaitGroup
	)

	relay := func(dst, src net.Conn) {
		buf := bufferPool.Get().([]byte)
		defer bufferPool.Put(buf)
		n, err := io.CopyBuffer(dst, src, buf)
		mu.Lock()
		totalBytes += n
		if err != nil && firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		closeWrite(dst)
	}

	wg.Go(func() { relay(target, client) })
	wg.Go(func() { relay(client, target) })

	wg.Wait()
	return totalBytes, firstErr
}

// closeWrite shuts down the write side of c when the connection type
// supports half-close (e.g. *net.TCPConn, *tls.Conn), signaling EOF
// (TCP FIN or TLS close_notify) to the peer while still allowing
// in-flight data to be read back. For connection types without
// half-close support it falls back to closing the whole connection.
// Close errors are intentionally ignored: this is a best-effort
// teardown of an already-finished stream.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// isLocalHost checks if an IP address is localhost
func isLocalHost(ip string) bool {
	return ip == "127.0.0.1" || ip == "::1" || ip == "localhost"
}

// SetMITMHandler sets the MITM handler for HTTPS traffic
func (p *TransparentProxy) SetMITMHandler(handler *MITMHandler) {
	p.mitmHandler = handler
	p.mitmEnabled = handler != nil && handler.IsEnabled()
}

// SetOnPanic sets a callback that will be invoked when a goroutine panics.
// This allows the caller to trigger a graceful shutdown and firewall cleanup.
func (p *TransparentProxy) SetOnPanic(fn func(recovered any)) {
	p.onPanic = fn
}
