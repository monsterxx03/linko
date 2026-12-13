package dns

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"
	"github.com/monsterxx03/linko/pkg/config"
	"github.com/monsterxx03/linko/pkg/proxy"
)

func TestDNSSplitter_SplitQuery(t *testing.T) {
	splitter := NewDNSSplitter(
		[]string{"114.114.114.114"},
		[]string{"8.8.8.8"},
		true,
		nil,
	)

	msg := new(dns.Msg)
	msg.SetQuestion("google.com.", dns.TypeA)

	ctx := context.Background()
	resp, err := splitter.SplitQuery(ctx, msg)

	if err != nil {
		t.Logf("Expected error (no real DNS servers configured): %v", err)
		return
	}

	if resp == nil {
		t.Error("Expected response")
	}
}

func TestDNSSplitter_UpstreamTCP_FallbackOnExchangeFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Mock SOCKS5 server: first target port (5301) closes immediately after
	// CONNECT without answering; second target port (5302) returns a valid DNS reply.
	go func() {
		for {
			srv, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var auth [3]byte
				if _, err := io.ReadFull(c, auth[:]); err != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, 0x00})

				var hdr [4]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				var addrLen int
				switch hdr[3] {
				case 0x01:
					addrLen = 4
				case 0x04:
					addrLen = 16
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(c, l[:])
					addrLen = int(l[0])
				}
				addrPort := make([]byte, addrLen+2)
				if _, err := io.ReadFull(c, addrPort); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(addrPort[len(addrPort)-2:])
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

				if port == 5301 {
					// Simulate server dropping connection mid-DNS exchange.
					return
				}

				// Read 2-byte TCP DNS length + query.
				var lenBuf [2]byte
				if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
					return
				}
				qBytes := make([]byte, binary.BigEndian.Uint16(lenBuf[:]))
				if _, err := io.ReadFull(c, qBytes); err != nil {
					return
				}
				q := new(dns.Msg)
				if err := q.Unpack(qBytes); err != nil {
					return
				}
				r := new(dns.Msg)
				r.SetReply(q)
				rr, _ := dns.NewRR("example.com. 60 IN A 93.184.216.34")
				r.Answer = append(r.Answer, rr)
				packed, err := r.Pack()
				if err != nil {
					return
				}
				var outLen [2]byte
				binary.BigEndian.PutUint16(outLen[:], uint16(len(packed)))
				_, _ = c.Write(append(outLen[:], packed...))
			}(srv)
		}
	}()

	upstream := proxy.NewUpstreamClient(config.UpstreamConfig{
		Enable: true,
		Type:   "socks5",
		Addr:   ln.Addr().String(),
	})
	splitter := NewDNSSplitter(nil, []string{"1.1.1.1:5301", "8.8.8.8:5302"}, true, upstream)

	q := new(dns.Msg)
	q.SetQuestion("example.com.", dns.TypeA)
	resp, err := splitter.queryDNS(context.Background(), q, splitter.foreign, true)
	if err != nil {
		t.Fatalf("expected fallback to second foreign DNS server, got error: %v", err)
	}
	if resp == nil || len(resp.Answer) != 1 {
		t.Fatalf("expected 1 DNS answer, got %+v", resp)
	}
}

func TestDNSSplitter_RoutingBehavior(t *testing.T) {
	t.Run("domestic IP skips foreign DNS", func(t *testing.T) {
		var foreignCalled atomic.Bool
		domAddr, domStop := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(r)
			rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A 114.114.114.114")
			resp.Answer = append(resp.Answer, rr)
			_ = w.WriteMsg(resp)
		})
		defer domStop()

		forAddr, forStop := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
			foreignCalled.Store(true)
			dns.HandleFailed(w, r)
		})
		defer forStop()

		s := NewDNSSplitter([]string{domAddr}, []string{forAddr}, false, nil)
		s.isChinaIP = func(ip string) bool { return ip == "114.114.114.114" }

		q := new(dns.Msg)
		q.SetQuestion("baidu.com.", dns.TypeA)
		resp, err := s.SplitQuery(context.Background(), q)
		if err != nil {
			t.Fatalf("SplitQuery failed: %v", err)
		}
		if foreignCalled.Load() {
			t.Fatal("foreign DNS should not be called when domestic DNS returned domestic IP")
		}
		if resp.Answer[0].(*dns.A).A.String() != "114.114.114.114" {
			t.Fatalf("unexpected IP: %v", resp.Answer[0])
		}
	})

	t.Run("foreign IP uses foreign DNS", func(t *testing.T) {
		domAddr, domStop := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(r)
			rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A 1.2.3.4")
			resp.Answer = append(resp.Answer, rr)
			_ = w.WriteMsg(resp)
		})
		defer domStop()

		forAddr, forStop := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(r)
			rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A 93.184.216.34")
			resp.Answer = append(resp.Answer, rr)
			_ = w.WriteMsg(resp)
		})
		defer forStop()

		s := NewDNSSplitter([]string{domAddr}, []string{forAddr}, false, nil)
		s.isChinaIP = func(string) bool { return false }

		q := new(dns.Msg)
		q.SetQuestion("example.com.", dns.TypeA)
		resp, err := s.SplitQuery(context.Background(), q)
		if err != nil {
			t.Fatalf("SplitQuery failed: %v", err)
		}
		if resp.Answer[0].(*dns.A).A.String() != "93.184.216.34" {
			t.Fatalf("expected foreign DNS answer 93.184.216.34, got %v", resp.Answer[0])
		}
	})

	t.Run("foreign failure falls back to domestic result", func(t *testing.T) {
		domAddr, domStop := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(r)
			rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A 1.2.3.4")
			resp.Answer = append(resp.Answer, rr)
			_ = w.WriteMsg(resp)
		})
		defer domStop()

		// Closed port for foreign DNS -> connection error.
		s := NewDNSSplitter([]string{domAddr}, []string{"127.0.0.1:1"}, true, nil)
		s.isChinaIP = func(string) bool { return false }

		q := new(dns.Msg)
		q.SetQuestion("fallback.example.com.", dns.TypeA)
		resp, err := s.SplitQuery(context.Background(), q)
		if err != nil {
			t.Fatalf("expected fallback to domestic result, got err: %v", err)
		}
		if resp.Answer[0].(*dns.A).A.String() != "1.2.3.4" {
			t.Fatalf("expected fallback IP 1.2.3.4, got %v", resp.Answer[0])
		}
	})
}
