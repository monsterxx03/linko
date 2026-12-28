package proxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/monsterxx03/linko/pkg/config"
	"github.com/monsterxx03/linko/pkg/mitm"
)

func newTestMITMManager(t *testing.T, serverRootCAs *x509.CertPool) *mitm.Manager {
	t.Helper()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := mitm.NewManager(mitm.ManagerConfig{
		CACertPath:          filepath.Join(dir, "ca.crt"),
		CAKeyPath:           filepath.Join(dir, "ca.key"),
		CertCacheDir:        filepath.Join(dir, "sites"),
		Enabled:             true,
		EventHistorySize:    50,
		LLMEventHistorySize: 50,
		ServerRootCAs:       serverRootCAs,
	}, logger)
	if err != nil {
		t.Fatalf("mitm.NewManager failed: %v", err)
	}
	return mgr
}

// startDummyHTTPConnectUpstream starts a tiny local HTTP CONNECT proxy (like
// Clash on 127.0.0.1:7890) that forwards tunnels to a fixed backend address
// while recording every requested host:port target.
func startDummyHTTPConnectUpstream(t *testing.T, overrideTarget string) (addr string, targets chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	targets = make(chan string, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				br := bufio.NewReader(client)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Method != http.MethodConnect {
					_, _ = io.WriteString(client, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
					return
				}
				targets <- req.Host
				dialAddr := req.Host
				if overrideTarget != "" {
					dialAddr = overrideTarget
				}
				up, err := net.DialTimeout("tcp", dialAddr, 5*time.Second)
				if err != nil {
					_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
				relayRawBidirectional(wrapBufferedConn(client, br), up)
			}(c)
		}
	}()
	return ln.Addr().String(), targets
}

func TestHTTPProxy_HTTPSConnect_MITMThroughUpstream(t *testing.T) {
	// Target HTTPS origin server.
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Origin", "yes")
		_, _ = io.WriteString(w, "hello-from-origin")
	}))
	defer origin.Close()

	originRoots := x509.NewCertPool()
	originRoots.AddCert(origin.Certificate())

	// Upstream HTTP proxy (simulates Clash 127.0.0.1:7890) routing to our origin.
	originAddr := strings.TrimPrefix(origin.URL, "https://")
	upstreamAddr, seenTargets := startDummyHTTPConnectUpstream(t, originAddr)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := newTestMITMManager(t, originRoots)
	upstream := NewUpstreamClient(config.UpstreamConfig{
		Enable: true,
		Type:   "http",
		Addr:   upstreamAddr,
	})

	// Subscribe to traffic events before sending request.
	sub := mgr.GetEventBus().Subscribe()
	defer mgr.GetEventBus().Unsubscribe(sub)

	hp := NewHTTPProxy("127.0.0.1:0", upstream, logger)
	hp.SetMITMHandler(NewMITMHandler(nil, mgr, nil, logger))
	if err := hp.Start(); err != nil {
		t.Fatalf("HTTPProxy.Start failed: %v", err)
	}
	defer hp.Stop()

	// Client trusts linko's CA cert and uses linko's explicit proxy.
	clientRoots := x509.NewCertPool()
	clientRoots.AddCert(mgr.GetCACertificate())
	proxyURL, err := url.Parse(hp.URL())
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: clientRoots},
		},
	}

	// Use example.com (resolved remotely via upstream proxy!) — proves linko
	// passes hostname to upstream instead of requiring local DNS resolution.
	resp, err := client.Get("https://example.com/v1/test")
	if err != nil {
		t.Fatalf("HTTPS request via HTTPProxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || string(body) != "hello-from-origin" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}

	select {
	case target := <-seenTargets:
		if target != "example.com:443" {
			t.Fatalf("upstream saw target %q, want example.com:443", target)
		}
	case <-time.After(time.Second):
		t.Fatal("upstream proxy never received CONNECT request")
	}

	// Verify MITM captured at least one traffic event on EventBus.
	select {
	case ev := <-sub.Channel:
		if ev == nil || ev.Event == nil {
			t.Fatalf("received empty event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected traffic event on EventBus, got none")
	}
}

func TestHTTPProxy_PlainHTTP_Inspected(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "plain-ok:"+r.URL.Path)
	}))
	defer origin.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := newTestMITMManager(t, nil)
	sub := mgr.GetEventBus().Subscribe()
	defer mgr.GetEventBus().Unsubscribe(sub)

	hp := NewHTTPProxy("127.0.0.1:0", NewUpstreamClient(config.UpstreamConfig{Enable: false}), logger)
	hp.SetMITMHandler(NewMITMHandler(nil, mgr, nil, logger))
	if err := hp.Start(); err != nil {
		t.Fatalf("HTTPProxy.Start failed: %v", err)
	}
	defer hp.Stop()

	proxyURL, _ := url.Parse(hp.URL())
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	resp, err := client.Get(origin.URL + "/ping")
	if err != nil {
		t.Fatalf("plain HTTP via proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if string(body) != "plain-ok:/ping" {
		t.Fatalf("body = %q, want plain-ok:/ping", string(body))
	}

	select {
	case <-sub.Channel:
	case <-time.After(2 * time.Second):
		t.Fatal("expected plain HTTP traffic event on EventBus")
	}
}

func TestHTTPProxy_WhitelistPassthrough(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "passthrough-ok")
	}))
	defer origin.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := newTestMITMManager(t, nil)
	hp := NewHTTPProxy("127.0.0.1:0", NewUpstreamClient(config.UpstreamConfig{Enable: false}), logger)
	// Whitelist excludes 127.0.0.1, so origin's real cert should be seen directly.
	hp.SetMITMHandler(NewMITMHandler(nil, mgr, []string{"only.allowed.test"}, logger))
	if err := hp.Start(); err != nil {
		t.Fatalf("HTTPProxy.Start failed: %v", err)
	}
	defer hp.Stop()

	// Client trusts ONLY origin's cert (NOT linko's CA) — succeeds only if MITM was skipped!
	originRoots := x509.NewCertPool()
	originRoots.AddCert(origin.Certificate())
	proxyURL, _ := url.Parse(hp.URL())
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: originRoots},
		},
	}

	resp, err := client.Get(origin.URL + "/check")
	if err != nil {
		t.Fatalf("passthrough HTTPS request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "passthrough-ok" {
		t.Fatalf("body = %q, want passthrough-ok", string(body))
	}
}
