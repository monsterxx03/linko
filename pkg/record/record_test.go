package record

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/monsterxx03/linko/pkg/mitm"
)

func TestMaskTrafficJSON(t *testing.T) {
	raw := []byte(`{
		"id":"ev-1",
		"request":{"method":"POST","headers":{"Authorization":"Bearer secret-jwt","X-Api-Key":"sk-123","Content-Type":"application/json"}},
		"response":{"status_code":200,"headers":{"Set-Cookie":"sid=xyz","Content-Type":"text/event-stream"}}
	}`)

	masked := MaskTrafficJSON(raw)
	var decoded map[string]any
	if err := json.Unmarshal(masked, &decoded); err != nil {
		t.Fatalf("unmarshal masked JSON: %v", err)
	}

	reqHeaders := decoded["request"].(map[string]any)["headers"].(map[string]any)
	if reqHeaders["Authorization"] != "Bearer ***" {
		t.Errorf("Authorization = %v, want %q", reqHeaders["Authorization"], "Bearer ***")
	}
	if reqHeaders["X-Api-Key"] != "***" {
		t.Errorf("X-Api-Key = %v, want %q", reqHeaders["X-Api-Key"], "***")
	}
	if reqHeaders["Content-Type"] != "application/json" {
		t.Errorf("Content-Type = %v, want preserved", reqHeaders["Content-Type"])
	}

	respHeaders := decoded["response"].(map[string]any)["headers"].(map[string]any)
	if respHeaders["Set-Cookie"] != "***" {
		t.Errorf("Set-Cookie = %v, want %q", respHeaders["Set-Cookie"], "***")
	}
}

func TestBusRecorder_RecordsLiveEventsOnlyAndMasksHeaders(t *testing.T) {
	logger := slog.Default()
	trafficBus := mitm.NewEventBus(logger, 10)
	llmBus := mitm.NewEventBus(logger, 10)

	// Publish pre-recording historical events that must NOT appear in a live recording.
	trafficBus.Publish(&mitm.TrafficEvent{ID: "old-traffic", Hostname: "old.example.com"})
	llmBus.Publish(&mitm.TrafficEvent{ID: "old-llm", Direction: "llm_token", Extra: map[string]any{"delta": "stale"}})

	outPath := filepath.Join(t.TempDir(), "session.linko.jsonl")
	rec := NewBusRecorder(trafficBus, llmBus)

	if err := rec.Start(outPath, true); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	trafficBus.Publish(&mitm.TrafficEvent{
		ID:       "live-traffic",
		Hostname: "api.anthropic.com",
		Request: &mitm.HTTPRequest{
			Method:  "POST",
			URL:     "/v1/messages",
			Headers: map[string]string{"x-api-key": "secret-token", "Host": "api.anthropic.com"},
		},
	})
	llmBus.Publish(&mitm.TrafficEvent{
		ID:        "live-llm",
		Direction: "llm_token",
		Extra:     map[string]any{"conversation_id": "c1", "delta": "hello"},
	})

	// Wait briefly for pump goroutines to consume from bus channels.
	deadline := time.Now().Add(2 * time.Second)
	for rec.Status().EventCount < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	st, err := rec.Stop()
	if err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if st.Recording {
		t.Error("expected Recording=false after Stop")
	}
	if !st.HasFile || st.EventCount != 2 {
		t.Fatalf("status = %+v, want HasFile=true EventCount=2", st)
	}

	lines := readNonEmptyLines(t, outPath)
	if len(lines) != 3 {
		t.Fatalf("got %d JSONL lines, want 3 (meta + 2 events)", len(lines))
	}

	var meta MetaLine
	if err := json.Unmarshal([]byte(lines[0]), &meta); err != nil || meta.Type != "meta" || !meta.Masked || meta.Version != FormatVersion {
		t.Fatalf("unexpected meta line: %s (%v)", lines[0], err)
	}

	joined := strings.Join(lines[1:], "\n")
	if strings.Contains(joined, "old-traffic") || strings.Contains(joined, "stale") {
		t.Errorf("historical events leaked into live recording: %s", joined)
	}
	if strings.Contains(joined, "secret-token") {
		t.Errorf("unmasked API key leaked into recording: %s", joined)
	}
}

func TestRecordSSEStreams(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/mitm/traffic/sse", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("live") != "1" {
			t.Errorf("expected live=1 query parameter on traffic SSE")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: welcome\ndata: {\"message\":\"ok\"}\n\n"))
		_, _ = w.Write([]byte("event: traffic\ndata: {\"id\":\"t1\",\"hostname\":\"api.openai.com\"}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/api/llm/conversation/sse", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("live") != "1" {
			t.Errorf("expected live=1 query parameter on llm SSE")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: welcome\ndata: {\"message\":\"ok\"}\n\n"))
		_, _ = w.Write([]byte("event: llm_token\ndata: {\"id\":\"m1\",\"conversation_id\":\"c1\",\"delta\":\"hi\"}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	outPath := filepath.Join(t.TempDir(), "remote.linko.jsonl")
	writer, err := NewFileWriter(outPath, true)
	if err != nil {
		t.Fatalf("NewFileWriter failed: %v", err)
	}
	defer writer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RecordSSEStreams(ctx, srv.URL, writer)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for writer.EventCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	if err := <-done; err != nil {
		t.Fatalf("RecordSSEStreams error: %v", err)
	}
	if writer.EventCount() != 2 {
		t.Fatalf("EventCount = %d, want 2", writer.EventCount())
	}

	lines := readNonEmptyLines(t, outPath)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
}

func TestFileWriterStartsTimelineAtFirstEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trim.linko.jsonl")
	w, err := NewFileWriter(path, false)
	if err != nil {
		t.Fatalf("NewFileWriter failed: %v", err)
	}
	createdAt := w.createdAt

	// Idle time between pressing record and the first traffic must not be recorded.
	time.Sleep(120 * time.Millisecond)
	if err := w.WriteEvent(ChannelTraffic, "traffic", []byte(`{"id":"t1"}`)); err != nil {
		t.Fatalf("WriteEvent failed: %v", err)
	}
	if err := w.WriteEvent(ChannelTraffic, "traffic", []byte(`{"id":"t2"}`)); err != nil {
		t.Fatalf("WriteEvent failed: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	lines := readNonEmptyLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3 (meta + 2 events)", len(lines))
	}

	var meta MetaLine
	if err := json.Unmarshal([]byte(lines[0]), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if !meta.StartedAt.After(createdAt.Add(100 * time.Millisecond)) {
		t.Errorf("meta started_at = %v, want timeline origin after the 120ms idle, createdAt = %v", meta.StartedAt, createdAt)
	}

	var first EventLine
	if err := json.Unmarshal([]byte(lines[1]), &first); err != nil {
		t.Fatalf("unmarshal first event: %v", err)
	}
	if first.OffsetMs != 0 {
		t.Errorf("first event offset = %d, want 0", first.OffsetMs)
	}

	var second EventLine
	if err := json.Unmarshal([]byte(lines[2]), &second); err != nil {
		t.Fatalf("unmarshal second event: %v", err)
	}
	if second.OffsetMs < first.OffsetMs {
		t.Errorf("second event offset = %d, want >= %d", second.OffsetMs, first.OffsetMs)
	}
}

func TestFileWriterWithoutEventsWritesMetaOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.linko.jsonl")
	w, err := NewFileWriter(path, true)
	if err != nil {
		t.Fatalf("NewFileWriter failed: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	lines := readNonEmptyLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1 (meta only)", len(lines))
	}
	var meta MetaLine
	if err := json.Unmarshal([]byte(lines[0]), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta.Type != "meta" || !meta.Masked {
		t.Errorf("unexpected meta: %+v", meta)
	}
	if !meta.StartedAt.Equal(w.createdAt) {
		t.Errorf("meta started_at = %v, want createdAt %v", meta.StartedAt, w.createdAt)
	}
}

func readNonEmptyLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if txt := strings.TrimSpace(sc.Text()); txt != "" {
			lines = append(lines, txt)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return lines
}
