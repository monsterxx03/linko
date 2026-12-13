package proxy

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/monsterxx03/linko/pkg/config"
)

func TestUpstreamClient_SOCKS5_AddressTypes(t *testing.T) {
	tests := []struct {
		name     string
		bndReply []byte // VER REP RSV ATYP BND.ADDR BND.PORT
	}{
		{
			name:     "IPv4 BND.ADDR",
			bndReply: []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0x04, 0x38},
		},
		{
			name:     "IPv6 BND.ADDR",
			bndReply: append([]byte{0x05, 0x00, 0x00, 0x04}, append(net.ParseIP("::1").To16(), 0x04, 0x38)...),
		},
		{
			name:     "Domain BND.ADDR",
			bndReply: append([]byte{0x05, 0x00, 0x00, 0x03, 9}, append([]byte("proxy.dev"), 0x04, 0x38)...),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			const payload = "TLS-CLIENT-HELLO-OR-PAYLOAD"
			go func() {
				srv, err := ln.Accept()
				if err != nil {
					return
				}
				defer srv.Close()

				var auth [3]byte
				if _, err := io.ReadFull(srv, auth[:]); err != nil {
					return
				}
				_, _ = srv.Write([]byte{0x05, 0x00})

				// Read VER CMD RSV ATYP
				var reqHdr [4]byte
				if _, err := io.ReadFull(srv, reqHdr[:]); err != nil {
					return
				}
				var reqAddrLen int
				switch reqHdr[3] {
				case 0x01:
					reqAddrLen = 4
				case 0x04:
					reqAddrLen = 16
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(srv, l[:])
					reqAddrLen = int(l[0])
				}
				_, _ = io.ReadFull(srv, make([]byte, reqAddrLen+2))

				// Send SOCKS5 reply immediately followed by stream payload to ensure
				// no BND.ADDR bytes leak into the relayed stream.
				_, _ = srv.Write(append(append([]byte(nil), tt.bndReply...), payload...))
			}()

			client := NewUpstreamClient(config.UpstreamConfig{
				Enable: true,
				Type:   "socks5",
				Addr:   ln.Addr().String(),
			})
			conn, err := client.Connect("example.com", 443)
			if err != nil {
				t.Fatalf("Connect failed: %v", err)
			}
			defer conn.Close()

			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			got, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("ReadAll failed: %v", err)
			}
			if string(got) != payload {
				t.Fatalf("stream payload = %q, want %q (leaked SOCKS5 reply bytes?)", string(got), payload)
			}
		})
	}
}

func TestUpstreamClient_SOCKS5_HandshakeTimeout(t *testing.T) {
	orig := defaultUpstreamTimeout
	defaultUpstreamTimeout = 80 * time.Millisecond
	t.Cleanup(func() { defaultUpstreamTimeout = orig })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	hold := make(chan struct{})
	defer close(hold)
	go func() {
		srv, err := ln.Accept()
		if err != nil {
			return
		}
		defer srv.Close()
		<-hold
	}()

	client := NewUpstreamClient(config.UpstreamConfig{
		Enable: true,
		Type:   "socks5",
		Addr:   ln.Addr().String(),
	})
	start := time.Now()
	_, err = client.Connect("example.com", 443)
	if err == nil {
		t.Fatal("expected timeout error from stalled SOCKS5 proxy")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("handshake took too long to timeout: %v", time.Since(start))
	}
}

func TestUpstreamClient_HTTPConnect_PreservesBufferedDataAndTimesOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	const earlyPayload = "EARLY-SERVER-BYTES"
	go func() {
		srv, err := ln.Accept()
		if err != nil {
			return
		}
		defer srv.Close()

		buf := make([]byte, 1024)
		_, _ = srv.Read(buf)
		// Coalesce HTTP 200 response and early tunnel payload into one write so
		// bufio.Reader reads ahead past \r\n\r\n.
		_, _ = srv.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n" + earlyPayload))
	}()

	client := NewUpstreamClient(config.UpstreamConfig{
		Enable: true,
		Type:   "http",
		Addr:   ln.Addr().String(),
	})
	conn, err := client.Connect("example.com", 443)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if string(got) != earlyPayload {
		t.Fatalf("got %q, want %q", string(got), earlyPayload)
	}

	// Also verify HTTP CONNECT times out when proxy hangs.
	orig := defaultUpstreamTimeout
	defaultUpstreamTimeout = 80 * time.Millisecond
	t.Cleanup(func() { defaultUpstreamTimeout = orig })

	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	hold := make(chan struct{})
	defer close(hold)
	go func() {
		srv, err := ln2.Accept()
		if err != nil {
			return
		}
		defer srv.Close()
		<-hold
	}()

	client2 := NewUpstreamClient(config.UpstreamConfig{
		Enable: true,
		Type:   "http",
		Addr:   ln2.Addr().String(),
	})
	if _, err := client2.Connect("example.com", 443); err == nil {
		t.Fatal("expected timeout error from stalled HTTP proxy")
	}
}
