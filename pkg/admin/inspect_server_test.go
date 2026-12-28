package admin

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectServer_ServesReadOnlyEndpoints(t *testing.T) {
	dir := t.TempDir()
	recPath := filepath.Join(dir, "sample.linko.jsonl")
	content := "{\"type\":\"meta\",\"version\":1,\"started_at\":\"2026-01-01T00:00:00Z\",\"masked\":true}\n"
	if err := os.WriteFile(recPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	srv := NewInspectServer("127.0.0.1:0", recPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("InspectServer.Start failed: %v", err)
	}
	defer srv.Stop()

	baseURL := srv.URL()
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		t.Fatalf("unexpected URL: %q", baseURL)
	}

	// 1. /api/inspect/info reports offline mode & filename.
	resp, err := http.Get(baseURL + "/api/inspect/info")
	if err != nil {
		t.Fatalf("GET /api/inspect/info failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("info status = %d, want 200", resp.StatusCode)
	}
	var info inspectInfoResponse
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatalf("decode info failed: %v", err)
	}
	if !info.Offline || info.Filename != "sample.linko.jsonl" {
		t.Fatalf("unexpected info: %+v", info)
	}

	// 2. /api/inspect/recording returns exact JSONL contents.
	recResp, err := http.Get(baseURL + "/api/inspect/recording")
	if err != nil {
		t.Fatalf("GET /api/inspect/recording failed: %v", err)
	}
	defer recResp.Body.Close()
	body, _ := io.ReadAll(recResp.Body)
	if string(body) != content {
		t.Fatalf("recording body = %q, want %q", string(body), content)
	}

	// 3. Live capture/record endpoints must NOT exist (read-only server).
	for _, path := range []string{"/api/mitm/traffic/sse", "/api/record/start", "/api/record/status"} {
		r, err := http.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Errorf("read-only inspect server exposed %s (status %d, want 404)", path, r.StatusCode)
		}
	}

	// 4. Root serves embedded HTML UI.
	rootResp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	defer rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rootResp.StatusCode)
	}
}

func TestInspectServer_FallsBackWhenDefaultPortBusy(t *testing.T) {
	// Occupy DefaultInspectWebAddr temporarily if free; either way empty addr
	// must bind successfully without error.
	blocker, err := net.Listen("tcp", DefaultInspectWebAddr)
	if err == nil {
		defer blocker.Close()
	}

	dir := t.TempDir()
	recPath := filepath.Join(dir, "empty.linko.jsonl")
	if err := os.WriteFile(recPath, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	srv := NewInspectServer("", recPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("InspectServer fallback Start failed: %v", err)
	}
	defer srv.Stop()

	if srv.Addr() == DefaultInspectWebAddr {
		t.Fatalf("expected fallback to ephemeral port when %s is busy", DefaultInspectWebAddr)
	}
}
