package dns

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

type mockDNSResponseWriter struct {
	msg *dns.Msg
}

func (m *mockDNSResponseWriter) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53}
}
func (m *mockDNSResponseWriter) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53000}
}
func (m *mockDNSResponseWriter) WriteMsg(msg *dns.Msg) error {
	m.msg = msg.Copy()
	return nil
}
func (m *mockDNSResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (m *mockDNSResponseWriter) Close() error                { return nil }
func (m *mockDNSResponseWriter) TsigStatus() error           { return nil }
func (m *mockDNSResponseWriter) TsigTimersOnly(bool)         {}
func (m *mockDNSResponseWriter) Hijack()                     {}

func startMockUDPDNSServer(t *testing.T, handler func(w dns.ResponseWriter, r *dns.Msg)) (string, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket failed: %v", err)
	}
	started := make(chan struct{})
	srv := &dns.Server{
		PacketConn:        pc,
		Handler:           dns.HandlerFunc(handler),
		NotifyStartedFunc: func() { close(started) },
	}
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	return pc.LocalAddr().String(), func() { _ = srv.Shutdown() }
}

func TestDNSServer_ServeDNS_CacheHitMissAndStats(t *testing.T) {
	var queries atomic.Int32
	addr, shutdown := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
		queries.Add(1)
		resp := new(dns.Msg)
		resp.SetReply(r)
		rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A 114.114.114.114")
		resp.Answer = append(resp.Answer, rr)
		_ = w.WriteMsg(resp)
	})
	defer shutdown()

	splitter := NewDNSSplitter([]string{addr}, []string{addr}, false, nil)
	splitter.isChinaIP = func(ip string) bool { return ip == "114.114.114.114" }

	cache := NewDNSCache(time.Minute, 100)
	srv := NewDNSServer("127.0.0.1:0", splitter, cache)
	srv.clearOSCache = func() {}
	defer srv.Stop()

	q := new(dns.Msg)
	q.SetQuestion("cn.example.com.", dns.TypeA)

	// 1. First query misses cache and hits upstream splitter.
	w1 := &mockDNSResponseWriter{}
	srv.ServeDNS(w1, q)
	if w1.msg == nil || len(w1.msg.Answer) != 1 {
		t.Fatalf("first query got %+v", w1.msg)
	}
	if queries.Load() != 1 {
		t.Fatalf("upstream queries = %d, want 1", queries.Load())
	}

	// 2. Second query hits cache (upstream count stays 1).
	w2 := &mockDNSResponseWriter{}
	srv.ServeDNS(w2, q)
	if w2.msg == nil || len(w2.msg.Answer) != 1 {
		t.Fatalf("cached query got %+v", w2.msg)
	}
	if queries.Load() != 1 {
		t.Fatalf("upstream queries after cache hit = %d, want 1", queries.Load())
	}

	// Wait briefly for async stats goroutine to process both records.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		stats := srv.GetCacheStats()
		dnsMap := stats["dns"].(map[string]any)
		if dnsMap["total_queries"].(uint64) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	stats := srv.GetCacheStats()
	dnsMap := stats["dns"].(map[string]any)
	if dnsMap["total_queries"].(uint64) != 2 {
		t.Fatalf("total_queries = %v, want 2", dnsMap["total_queries"])
	}

	srv.ClearCache()
	srv.ClearStats()
	statsAfter := srv.GetCacheStats()
	if statsAfter["cache"].(map[string]any)["size"].(int) != 0 {
		t.Errorf("expected cache size 0 after ClearCache")
	}
	if statsAfter["dns"].(map[string]any)["total_queries"].(uint64) != 0 {
		t.Errorf("expected total_queries 0 after ClearStats")
	}
}

func TestDNSServer_StartStopAndNilCacheStats(t *testing.T) {
	srv := NewDNSServer("127.0.0.1:0", nil, nil)
	cleared := false
	srv.clearOSCache = func() { cleared = true }

	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if !cleared {
		t.Error("expected clearOSCache hook to be invoked on Start")
	}

	stats := srv.GetCacheStats()
	cacheMap := stats["cache"].(map[string]any)
	if cacheMap["max_size"].(int) != 0 {
		t.Errorf("expected max_size=0 when cache is nil, got %v", cacheMap["max_size"])
	}
	srv.Stop()
}

func TestDNSStatsCollector_ResponseTimeSortZeroQueries(t *testing.T) {
	c := NewDNSStatsCollector()
	defer c.Shutdown()

	c.domainsMu.Lock()
	c.domains["zero.com"] = &DomainStats{Domain: "zero.com"}
	c.domains["one.com"] = &DomainStats{Domain: "one.com", TotalQueries: 1, TotalResponseNs: 1000}
	c.domainsMu.Unlock()

	top := c.GetTopDomains(10, "response_time")
	if len(top) != 2 || top[0].Domain != "one.com" {
		t.Fatalf("unexpected response_time sort order: %+v", top)
	}
}

func TestDNSServer_ForceIPv4DropsAAAA(t *testing.T) {
	var upstreamCalled atomic.Bool
	upstreamSrv, shutdown := startMockUDPDNSServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
		upstreamCalled.Store(true)
		resp := new(dns.Msg)
		resp.SetReply(r)
		resp.Answer = append(resp.Answer, &dns.AAAA{
			Hdr:  dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 60},
			AAAA: net.ParseIP("2001:db8::1"),
		})
		_ = w.WriteMsg(resp)
	})
	defer shutdown()

	splitter := NewDNSSplitter([]string{upstreamSrv}, []string{upstreamSrv}, false, nil)
	srv := NewDNSServer("127.0.0.1:0", splitter, nil)
	defer srv.Stop()

	req := new(dns.Msg)
	req.SetQuestion("api.anthropic.com.", dns.TypeAAAA)

	// Default ForceIPv4 = true returns empty NOERROR without querying upstream.
	rw := &mockDNSResponseWriter{}
	srv.ServeDNS(rw, req)
	if upstreamCalled.Load() {
		t.Fatal("upstream DNS should not be called for AAAA when forceIPv4 is true")
	}
	if rw.msg == nil || rw.msg.Rcode != dns.RcodeSuccess || len(rw.msg.Answer) != 0 {
		t.Fatalf("unexpected AAAA reply when forceIPv4=true: %+v", rw.msg)
	}

	// Disabling ForceIPv4 forwards AAAA upstream normally.
	srv.SetForceIPv4(false)
	rw2 := &mockDNSResponseWriter{}
	srv.ServeDNS(rw2, req)
	if !upstreamCalled.Load() {
		t.Fatal("expected upstream DNS to be called when forceIPv4 is false")
	}
	if rw2.msg == nil || len(rw2.msg.Answer) != 1 {
		t.Fatalf("expected AAAA answer when forceIPv4=false, got %+v", rw2.msg)
	}
}
