package admin

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/monsterxx03/linko/pkg/dns"
	"github.com/monsterxx03/linko/pkg/mitm"
	"github.com/monsterxx03/linko/pkg/record"
)

func TestSerializeTrafficEvent(t *testing.T) {
	event := &mitm.TrafficEvent{Hostname: "api.example.com", Direction: "client->server"}

	name, data, err := serializeTrafficEvent(event)
	if err != nil {
		t.Fatalf("serializeTrafficEvent failed: %v", err)
	}
	if name != "traffic" {
		t.Errorf("name = %q, want %q", name, "traffic")
	}
	var decoded mitm.TrafficEvent
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("payload is not the event JSON: %v", err)
	}
	if decoded.Hostname != "api.example.com" {
		t.Errorf("hostname = %q, want %q", decoded.Hostname, "api.example.com")
	}
}

func TestSerializeLLMEvent(t *testing.T) {
	extra := map[string]any{"conversation_id": "conv-1", "delta": "hello"}

	t.Run("extra with llm_token direction", func(t *testing.T) {
		event := &mitm.TrafficEvent{Direction: "llm_token", Extra: extra}
		name, data, err := serializeLLMEvent(event)
		if err != nil {
			t.Fatalf("serializeLLMEvent failed: %v", err)
		}
		if name != "llm_token" {
			t.Errorf("name = %q, want %q", name, "llm_token")
		}
		// Payload must be the Extra field itself, not the wrapping TrafficEvent.
		if !strings.Contains(string(data), "conv-1") {
			t.Errorf("payload does not contain Extra content: %s", data)
		}
		if strings.Contains(string(data), "hostname") {
			t.Errorf("payload should not contain TrafficEvent wrapper fields: %s", data)
		}
	})

	t.Run("extra with conversation direction", func(t *testing.T) {
		event := &mitm.TrafficEvent{Direction: "conversation", Extra: extra}
		name, _, err := serializeLLMEvent(event)
		if err != nil {
			t.Fatalf("serializeLLMEvent failed: %v", err)
		}
		if name != "conversation" {
			t.Errorf("name = %q, want %q", name, "conversation")
		}
	})

	t.Run("extra with unknown direction falls back to traffic", func(t *testing.T) {
		event := &mitm.TrafficEvent{Direction: "llm_error", Extra: extra}
		name, data, err := serializeLLMEvent(event)
		if err != nil {
			t.Fatalf("serializeLLMEvent failed: %v", err)
		}
		if name != "traffic" {
			t.Errorf("name = %q, want %q", name, "traffic")
		}
		if !strings.Contains(string(data), "conv-1") {
			t.Errorf("payload does not contain Extra content: %s", data)
		}
	})

	t.Run("no extra falls back to whole event as traffic", func(t *testing.T) {
		event := &mitm.TrafficEvent{Hostname: "api.example.com"}
		name, data, err := serializeLLMEvent(event)
		if err != nil {
			t.Fatalf("serializeLLMEvent failed: %v", err)
		}
		if name != "traffic" {
			t.Errorf("name = %q, want %q", name, "traffic")
		}
		var decoded mitm.TrafficEvent
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("payload is not the event JSON: %v", err)
		}
		if decoded.Hostname != "api.example.com" {
			t.Errorf("hostname = %q, want %q", decoded.Hostname, "api.example.com")
		}
	})
}

func TestAdminServer_HealthAndDNSEndpoints(t *testing.T) {
	// 1. Health endpoint
	srvNoDNS := NewAdminServer("127.0.0.1:0", "", false, nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srvNoDNS.handleHealth(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("/health = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Nil DNS server returns 503 on all DNS endpoints
	for _, tc := range []struct {
		method  string
		path    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{http.MethodGet, "/stats/dns", srvNoDNS.handleDNSStats},
		{http.MethodPost, "/stats/dns/clear", srvNoDNS.handleDNSStatsClear},
		{http.MethodPost, "/cache/dns/clear", srvNoDNS.handleDNSCacheClear},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		tc.handler(w, r)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s with nil dns = %d, want 503", tc.method, tc.path, w.Code)
		}
	}

	// 3. Method not allowed checks
	cache := dns.NewDNSCache(time.Minute, 10)
	dnsSrv := dns.NewDNSServer("127.0.0.1:0", nil, cache)
	t.Cleanup(func() { dnsSrv.Stop() })
	srv := NewAdminServer("127.0.0.1:0", "", false, dnsSrv, nil, nil)

	for _, tc := range []struct {
		method  string
		path    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{http.MethodPost, "/stats/dns", srv.handleDNSStats},
		{http.MethodGet, "/stats/dns/clear", srv.handleDNSStatsClear},
		{http.MethodGet, "/cache/dns/clear", srv.handleDNSCacheClear},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		tc.handler(w, r)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", tc.method, tc.path, w.Code)
		}
	}

	// 4. Success responses with real DNSServer
	for _, tc := range []struct {
		method  string
		path    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{http.MethodGet, "/stats/dns", srv.handleDNSStats},
		{http.MethodPost, "/stats/dns/clear", srv.handleDNSStatsClear},
		{http.MethodPost, "/cache/dns/clear", srv.handleDNSCacheClear},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		tc.handler(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
		var resp StatsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("invalid JSON from %s: %v", tc.path, err)
		}
		if resp.Code != 0 {
			t.Errorf("%s response code = %d, want 0", tc.path, resp.Code)
		}
	}
}

func TestAdminServer_StaticAndEmbedUI(t *testing.T) {
	// Static dir handler
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "hello.txt"), []byte("hi-ui"), 0644); err != nil {
		t.Fatal(err)
	}
	srvStatic := NewAdminServer("127.0.0.1:0", tmpDir, false, nil, nil, nil)
	r := httptest.NewRequest(http.MethodGet, "/hello.txt", nil)
	w := httptest.NewRecorder()
	srvStatic.handleStatic().ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "hi-ui" {
		t.Fatalf("static handler = %d %q", w.Code, w.Body.String())
	}

	// Embedded FS handler
	srvEmbed := NewAdminServer("127.0.0.1:0", "", true, nil, nil, nil)
	wRoot := httptest.NewRecorder()
	srvEmbed.handleEmbed().ServeHTTP(wRoot, httptest.NewRequest(http.MethodGet, "/", nil))
	if wRoot.Code != http.StatusOK || !strings.Contains(wRoot.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("embed root = %d ct=%q", wRoot.Code, wRoot.Header().Get("Content-Type"))
	}

	wMiss := httptest.NewRecorder()
	srvEmbed.handleEmbed().ServeHTTP(wMiss, httptest.NewRequest(http.MethodGet, "/does-not-exist.xyz", nil))
	if wMiss.Code != http.StatusNotFound {
		t.Fatalf("embed missing file = %d, want 404", wMiss.Code)
	}
}

func TestAdminServer_SSEEndpoints(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	trafficBus := mitm.NewEventBus(logger, 10)
	llmBus := mitm.NewEventBus(logger, 10)
	srv := NewAdminServer("127.0.0.1:0", "", false, nil, trafficBus, llmBus)
	if err := srv.Start(); err != nil {
		t.Fatalf("AdminServer.Start failed: %v", err)
	}
	t.Cleanup(func() { srv.Stop() })

	addr := srv.listener.Addr().String()

	checkSSE := func(path string, publish func()) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}

		lines := make(chan string, 16)
		go func() {
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				lines <- scanner.Text()
			}
			close(lines)
		}()

		// Wait for welcome event, then publish a live event.
		var out strings.Builder
		gotWelcome := false
		for !gotWelcome {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("stream %s closed before welcome", path)
				}
				out.WriteString(line + "\n")
				if strings.HasPrefix(line, "data:") {
					gotWelcome = true
				}
			case <-ctx.Done():
				t.Fatalf("timeout waiting for welcome on %s", path)
			}
		}

		publish()

		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("stream %s closed before live event", path)
				}
				out.WriteString(line + "\n")
				if strings.HasPrefix(line, "data:") && !strings.Contains(line, "Connected") {
					return out.String()
				}
			case <-ctx.Done():
				t.Fatalf("timeout waiting for live event on %s, got:\n%s", path, out.String())
			}
		}
	}

	trafficOut := checkSSE("/api/mitm/traffic/sse", func() {
		trafficBus.Publish(&mitm.TrafficEvent{Hostname: "api.test.local", Direction: "client->server"})
	})
	if !strings.Contains(trafficOut, "event: traffic") || !strings.Contains(trafficOut, "api.test.local") {
		t.Fatalf("unexpected traffic SSE output:\n%s", trafficOut)
	}

	llmOut := checkSSE("/api/llm/conversation/sse", func() {
		llmBus.Publish(&mitm.TrafficEvent{
			Direction: "llm_token",
			Extra:     map[string]any{"conversation_id": "c1", "delta": "hi"},
		})
	})
	if !strings.Contains(llmOut, "event: llm_token") || !strings.Contains(llmOut, `"delta":"hi"`) {
		t.Fatalf("unexpected LLM SSE output:\n%s", llmOut)
	}

	// Nil buses return 503
	srvNil := NewAdminServer("127.0.0.1:0", "", false, nil, nil, nil)
	for _, fn := range []func(http.ResponseWriter, *http.Request){
		srvNil.handleMITMTrafficSSE,
		srvNil.handleLLMConversationSSE,
	} {
		w := httptest.NewRecorder()
		fn(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("nil bus SSE status = %d, want 503", w.Code)
		}
	}
}

func TestAdminServer_RecordLifecycle(t *testing.T) {
	logger := slog.Default()
	trafficBus := mitm.NewEventBus(logger, 20)
	llmBus := mitm.NewEventBus(logger, 20)

	srv := NewAdminServer("127.0.0.1:0", "", false, nil, trafficBus, llmBus)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Stop()

	baseURL := "http://" + srv.Addr()

	// Start recording
	resp, err := http.Post(baseURL+"/api/record/start", "application/json", strings.NewReader(`{"masked":true}`))
	if err != nil {
		t.Fatalf("POST /api/record/start failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start status = %d, want 200", resp.StatusCode)
	}

	trafficBus.Publish(&mitm.TrafficEvent{
		ID:       "rec-t1",
		Hostname: "api.anthropic.com",
		Request: &mitm.HTTPRequest{
			Method:  "POST",
			URL:     "/v1/messages",
			Headers: map[string]string{"x-api-key": "top-secret"},
		},
	})
	llmBus.Publish(&mitm.TrafficEvent{
		Direction: "llm_token",
		Extra:     map[string]any{"id": "m1", "conversation_id": "c1", "delta": "hi"},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stResp, err := http.Get(baseURL + "/api/record/status")
		if err == nil {
			var st record.Status
			_ = json.NewDecoder(stResp.Body).Decode(&st)
			stResp.Body.Close()
			if st.EventCount >= 2 {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	stopResp, err := http.Post(baseURL+"/api/record/stop", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/record/stop failed: %v", err)
	}
	var stopped record.Status
	_ = json.NewDecoder(stopResp.Body).Decode(&stopped)
	stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusOK || stopped.Recording || !stopped.HasFile || stopped.EventCount != 2 {
		t.Fatalf("unexpected stop result (HTTP %d): %+v", stopResp.StatusCode, stopped)
	}

	dlResp, err := http.Get(baseURL + "/api/record/download")
	if err != nil {
		t.Fatalf("GET /api/record/download failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d, want 200", dlResp.StatusCode)
	}
	body := string(bodyBytes)
	if !strings.Contains(body, "api.anthropic.com") || strings.Contains(body, "top-secret") {
		t.Fatalf("unexpected downloaded recording:\n%s", body)
	}
}
