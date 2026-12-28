package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/monsterxx03/linko/pkg/config"
)

var defaultUpstreamTimeout = 15 * time.Second

// UpstreamClient represents an upstream proxy client
type UpstreamClient struct {
	config config.UpstreamConfig
	client net.Conn
	ctx    context.Context
}

// NewUpstreamClient creates a new upstream client
func NewUpstreamClient(config config.UpstreamConfig) *UpstreamClient {
	return &UpstreamClient{
		config: config,
		ctx:    context.Background(),
	}
}

// Connect establishes a connection to target through upstream proxy.
func (u *UpstreamClient) Connect(targetHost string, targetPort int) (net.Conn, error) {
	if !u.config.Enable {
		// Direct connection if upstream is disabled
		return net.DialTimeout("tcp", net.JoinHostPort(targetHost, fmt.Sprintf("%d", targetPort)), defaultUpstreamTimeout)
	}

	switch u.config.Type {
	case "socks5":
		return u.connectSOCKS5(targetHost, targetPort)
	case "http":
		return u.connectHTTP(targetHost, targetPort)
	default:
		return nil, fmt.Errorf("unsupported upstream proxy type: %s", u.config.Type)
	}
}

// connectSOCKS5 connects through SOCKS5 upstream proxy
func (u *UpstreamClient) connectSOCKS5(targetHost string, targetPort int) (net.Conn, error) {
	// Connect to SOCKS5 proxy
	conn, err := net.DialTimeout("tcp", u.config.Addr, defaultUpstreamTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to SOCKS5 proxy: %w", err)
	}

	_ = conn.SetDeadline(time.Now().Add(defaultUpstreamTimeout))
	// SOCKS5 handshake
	if err := u.socks5Handshake(conn, targetHost, targetPort); err != nil {
		conn.Close()
		return nil, fmt.Errorf("SOCKS5 handshake failed: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})

	return conn, nil
}

// socks5Handshake performs SOCKS5 authentication and connection
func (u *UpstreamClient) socks5Handshake(conn net.Conn, targetHost string, targetPort int) error {
	// Send authentication request (no authentication)
	authReq := []byte{0x05, 0x01, 0x00}
	if _, err := conn.Write(authReq); err != nil {
		return err
	}

	// Read authentication response
	authResp := make([]byte, 2)
	if _, err := io.ReadFull(conn, authResp); err != nil {
		return err
	}
	if authResp[0] != 0x05 || authResp[1] != 0x00 {
		return fmt.Errorf("SOCKS5 authentication failed")
	}

	// Build CONNECT request
	var addr []byte
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip.To4() != nil {
			// IPv4
			addr = append(addr, 0x01)
			addr = append(addr, ip.To4()...)
		} else {
			// IPv6
			addr = append(addr, 0x04)
			addr = append(addr, ip.To16()...)
		}
	} else {
		// Domain name
		if len(targetHost) > 255 {
			return fmt.Errorf("SOCKS5 target hostname too long: %d", len(targetHost))
		}
		addr = append(addr, 0x03)
		addr = append(addr, byte(len(targetHost)))
		addr = append(addr, []byte(targetHost)...)
	}

	// Add port
	portBytes := []byte{byte(targetPort >> 8), byte(targetPort & 0xFF)}
	addr = append(addr, portBytes...)

	// Send CONNECT request
	connectReq := append([]byte{0x05, 0x01, 0x00}, addr...)
	if _, err := conn.Write(connectReq); err != nil {
		return err
	}

	// Read CONNECT response header: VER | REP | RSV | ATYP
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return fmt.Errorf("SOCKS5 CONNECT failed: %d", hdr[1])
	}

	// Consume BND.ADDR + BND.PORT according to ATYP so trailing bytes never
	// leak into the relayed stream.
	var addrLen int
	switch hdr[3] {
	case 0x01: // IPv4
		addrLen = 4
	case 0x04: // IPv6
		addrLen = 16
	case 0x03: // Domain name: 1-byte length prefix followed by name bytes
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return err
		}
		addrLen = int(lenBuf[0])
	default:
		return fmt.Errorf("unsupported SOCKS5 address type: %d", hdr[3])
	}
	if _, err := io.ReadFull(conn, make([]byte, addrLen+2)); err != nil {
		return err
	}

	return nil
}

// connectHTTP connects through HTTP upstream proxy
func (u *UpstreamClient) connectHTTP(targetHost string, targetPort int) (net.Conn, error) {
	// Connect to HTTP proxy
	conn, err := net.DialTimeout("tcp", u.config.Addr, defaultUpstreamTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to HTTP proxy: %w", err)
	}

	_ = conn.SetDeadline(time.Now().Add(defaultUpstreamTimeout))

	// Send CONNECT request (with optional Basic proxy authentication)
	var authHeader string
	if u.config.Username != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(u.config.Username + ":" + u.config.Password))
		authHeader = fmt.Sprintf("Proxy-Authorization: Basic %s\r\n", cred)
	}
	connectReq := fmt.Sprintf("CONNECT %s:%d HTTP/1.1\r\nHost: %s:%d\r\n%s\r\n", targetHost, targetPort, targetHost, targetPort, authHeader)
	if _, err := conn.Write([]byte(connectReq)); err != nil {
		conn.Close()
		return nil, err
	}

	// Read CONNECT response
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("HTTP CONNECT failed: %d", resp.StatusCode)
	}

	_ = conn.SetDeadline(time.Time{})

	// Preserve any extra bytes read ahead into bufio.Reader (e.g. early TLS
	// ServerHello in the same segment) by wrapping the connection.
	if n := br.Buffered(); n > 0 {
		leftover := make([]byte, n)
		if _, err := io.ReadFull(br, leftover); err != nil {
			conn.Close()
			return nil, err
		}
		return &BufferedConn{Conn: conn, buffered: leftover}, nil
	}

	return conn, nil
}

// Close closes the upstream client
func (u *UpstreamClient) Close() error {
	if u.client != nil {
		return u.client.Close()
	}
	return nil
}

// GetConfig returns the upstream configuration
func (u *UpstreamClient) GetConfig() config.UpstreamConfig {
	return u.config
}

// IsEnabled returns whether upstream proxy is enabled
func (u *UpstreamClient) IsEnabled() bool {
	return u.config.Enable
}
