package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/monsterxx03/linko/pkg/dns"
	"github.com/monsterxx03/linko/pkg/mitm"
	"github.com/monsterxx03/linko/pkg/record"
	"github.com/monsterxx03/linko/pkg/ui"
)

type AdminServer struct {
	addr        string
	uiPath      string
	uiEmbed     bool
	server      *http.Server
	listener    net.Listener
	wg          sync.WaitGroup
	dnsServer   *dns.DNSServer
	eventBus    *mitm.EventBus
	llmEventBus *mitm.EventBus
	recorder    *record.BusRecorder
	recordMu    sync.Mutex
}

type StatsResponse struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
}

// ConfigureEventBusSerializers registers SSE-compatible event serializers on
// the traffic and LLM event buses so events are encoded once at publish time.
func ConfigureEventBusSerializers(eventBus *mitm.EventBus, llmEventBus *mitm.EventBus) {
	if eventBus != nil {
		eventBus.SetSerializer(serializeTrafficEvent)
	}
	if llmEventBus != nil {
		llmEventBus.SetSerializer(serializeLLMEvent)
	}
}

func NewAdminServer(addr string, uiPath string, uiEmbed bool, dnsServer *dns.DNSServer, eventBus *mitm.EventBus, llmEventBus *mitm.EventBus) *AdminServer {
	ConfigureEventBusSerializers(eventBus, llmEventBus)
	return &AdminServer{
		addr:        addr,
		uiPath:      uiPath,
		uiEmbed:     uiEmbed,
		dnsServer:   dnsServer,
		eventBus:    eventBus,
		llmEventBus: llmEventBus,
		recorder:    record.NewBusRecorder(eventBus, llmEventBus),
	}
}

// serializeTrafficEvent serializes a traffic event for the MITM traffic SSE
// stream: the whole event as JSON, under the "traffic" event name.
func serializeTrafficEvent(event *mitm.TrafficEvent) (string, []byte, error) {
	data, err := json.Marshal(event)
	return "traffic", data, err
}

// serializeLLMEvent serializes an event from the LLM event bus for the
// conversation SSE stream: the payload is the Extra field, and the event
// name is derived from Direction (llm_message / llm_token / conversation).
func serializeLLMEvent(event *mitm.TrafficEvent) (string, []byte, error) {
	if event.Extra != nil {
		name := event.Direction
		switch name {
		case "llm_message", "llm_token", "conversation":
			// valid event name
		default:
			name = "traffic"
		}
		data, err := json.Marshal(event.Extra)
		return name, data, err
	}
	// Backward compatibility: no Extra field, send the event itself.
	data, err := json.Marshal(event)
	return "traffic", data, err
}

func (s *AdminServer) Start() error {
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.listener = listener

	mux := http.NewServeMux()

	// Serve UI files or embedded HTML
	if s.uiEmbed {
		mux.Handle("/", s.handleEmbed())
	} else if s.uiPath != "" {
		mux.Handle("/", s.handleStatic())
	}

	// API endpoints
	mux.HandleFunc("/stats/dns", s.handleDNSStats)
	mux.HandleFunc("/stats/dns/clear", s.handleDNSStatsClear)
	mux.HandleFunc("/cache/dns/clear", s.handleDNSCacheClear)
	mux.HandleFunc("/health", s.handleHealth)

	// MITM traffic SSE endpoint
	mux.HandleFunc("/api/mitm/traffic/sse", s.handleMITMTrafficSSE)

	// LLM conversation SSE endpoint
	mux.HandleFunc("/api/llm/conversation/sse", s.handleLLMConversationSSE)

	// Recording control & download endpoints
	mux.HandleFunc("/api/record/status", s.handleRecordStatus)
	mux.HandleFunc("/api/record/start", s.handleRecordStart)
	mux.HandleFunc("/api/record/stop", s.handleRecordStop)
	mux.HandleFunc("/api/record/download", s.handleRecordDownload)

	s.server = &http.Server{
		Handler: mux,
	}

	s.wg.Go(func() {
		slog.Info("Admin server listening", "address", s.addr)
		if err := s.server.Serve(s.listener); err != nil && err != http.ErrServerClosed {
			slog.Error("Admin server error", "error", err)
		}
	})

	return nil
}

func (s *AdminServer) Stop() {
	if s.recorder != nil {
		s.recorder.Cleanup()
	}
	if s.server != nil {
		s.server.Close()
	}
	s.wg.Wait()
}

// Addr returns the listener's bound address after Start has succeeded.
func (s *AdminServer) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// handleStatic serves static files from the UI directory
func (s *AdminServer) handleStatic() http.Handler {
	return http.FileServer(http.Dir(s.uiPath))
}

// handleEmbed serves the embedded static files
func (s *AdminServer) handleEmbed() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Remove leading slash
		path := r.URL.Path
		if path == "/" {
			path = "/admin.html"
		}

		// Try to open the file from embedded FS (embed path is dist/admin)
		data, err := ui.AdminFS.ReadFile("dist/admin" + path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				http.NotFound(w, r)
			} else {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
			return
		}

		// Set content type based on extension
		contentType := "application/octet-stream"
		switch {
		case hasExt(path, ".html"):
			contentType = "text/html; charset=utf-8"
		case hasExt(path, ".js"):
			contentType = "application/javascript"
		case hasExt(path, ".css"):
			contentType = "text/css"
		case hasExt(path, ".json"):
			contentType = "application/json"
		case hasExt(path, ".png"):
			contentType = "image/png"
		case hasExt(path, ".svg"):
			contentType = "image/svg+xml"
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		reader := bytes.NewReader(data)
		http.ServeContent(w, r, path, time.Time{}, reader)
	})
}

func hasExt(path string, ext string) bool {
	return len(path) >= len(ext) && path[len(path)-len(ext):] == ext
}

func (s *AdminServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"status": "ok",
	})
}

func (s *AdminServer) writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(StatsResponse{
		Code:    status,
		Message: msg,
	})
}

func (s *AdminServer) writeServiceUnavailable(w http.ResponseWriter, msg string) {
	s.writeJSONError(w, http.StatusServiceUnavailable, msg)
}

func (s *AdminServer) handleDNSStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if s.dnsServer == nil {
		s.writeServiceUnavailable(w, "DNS server not available")
		return
	}

	cacheStats := s.dnsServer.GetCacheStats()

	response := StatsResponse{
		Code:    0,
		Message: "success",
		Data:    cacheStats,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func (s *AdminServer) handleDNSPostAction(w http.ResponseWriter, r *http.Request, action func()) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if s.dnsServer == nil {
		s.writeServiceUnavailable(w, "DNS server not available")
		return
	}

	action()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(StatsResponse{
		Code:    0,
		Message: "success",
		Data:    nil,
	})
}

func (s *AdminServer) handleDNSStatsClear(w http.ResponseWriter, r *http.Request) {
	s.handleDNSPostAction(w, r, func() { s.dnsServer.ClearStats() })
}

func (s *AdminServer) handleDNSCacheClear(w http.ResponseWriter, r *http.Request) {
	s.handleDNSPostAction(w, r, func() { s.dnsServer.ClearCache() })
}

// handleMITMTrafficSSE handles the SSE endpoint for MITM traffic
func (s *AdminServer) handleMITMTrafficSSE(w http.ResponseWriter, r *http.Request) {
	s.serveSSEStream(w, r, s.eventBus, "mitm-traffic-sse", "Connected to MITM traffic stream")
}

// handleLLMConversationSSE handles the SSE endpoint for LLM conversation events
func (s *AdminServer) handleLLMConversationSSE(w http.ResponseWriter, r *http.Request) {
	s.serveSSEStream(w, r, s.llmEventBus, "llm-conversation-sse", "Connected to LLM conversation stream")
}

func (s *AdminServer) serveSSEStream(w http.ResponseWriter, r *http.Request, bus *mitm.EventBus, subscriberName, welcomeText string) {
	if bus == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	flusher, ok := w.(http.Flusher)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	var subscriber *mitm.Subscriber
	if r.URL.Query().Get("live") == "1" {
		subscriber = bus.SubscribeLiveWithName(subscriberName)
	} else {
		subscriber = bus.SubscribeWithName(subscriberName)
	}
	defer bus.Unsubscribe(subscriber)

	welcomeMsg := "event: welcome\ndata: {\"message\":\"" + welcomeText + "\"}\n\n"
	if _, err := w.Write([]byte(welcomeMsg)); err != nil {
		return
	}
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case published, ok := <-subscriber.Channel:
			if !ok {
				return
			}
			if published.Err != nil {
				continue
			}
			eventMsg := "event: " + published.Name + "\ndata: " + string(published.Data) + "\n\n"
			if _, err := w.Write([]byte(eventMsg)); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *AdminServer) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *AdminServer) handleRecordStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.recorder == nil {
		s.writeServiceUnavailable(w, "recorder not initialized")
		return
	}
	s.writeJSON(w, http.StatusOK, s.recorder.Status())
}

func (s *AdminServer) handleRecordStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.recorder == nil {
		s.writeServiceUnavailable(w, "recorder not initialized")
		return
	}

	reqBody := struct {
		Masked *bool `json:"masked"`
	}{}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&reqBody)
	}
	masked := true
	if reqBody.Masked != nil {
		masked = *reqBody.Masked
	}

	s.recordMu.Lock()
	defer s.recordMu.Unlock()

	prev := s.recorder.Status()
	if prev.Recording {
		s.writeJSONError(w, http.StatusConflict, "recording is already active")
		return
	}
	if prev.HasFile && prev.FilePath != "" {
		_ = os.Remove(prev.FilePath)
	}

	outPath := filepath.Join(os.TempDir(), fmt.Sprintf("linko-recording-%d.linko.jsonl", time.Now().UnixNano()))
	if err := s.recorder.Start(outPath, masked); err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, s.recorder.Status())
}

func (s *AdminServer) handleRecordStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.recorder == nil {
		s.writeServiceUnavailable(w, "recorder not initialized")
		return
	}

	s.recordMu.Lock()
	defer s.recordMu.Unlock()

	st, err := s.recorder.Stop()
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, st)
}

func (s *AdminServer) handleRecordDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.recorder == nil {
		s.writeServiceUnavailable(w, "recorder not initialized")
		return
	}

	st := s.recorder.Status()
	if st.Recording {
		s.writeJSONError(w, http.StatusConflict, "stop recording before downloading")
		return
	}
	if !st.HasFile || st.FilePath == "" {
		s.writeJSONError(w, http.StatusNotFound, "no recording available")
		return
	}

	f, err := os.Open(st.FilePath)
	if err != nil {
		s.writeJSONError(w, http.StatusNotFound, "recording file missing")
		return
	}
	defer f.Close()

	filename := fmt.Sprintf("linko-recording-%s.linko.jsonl", st.StartedAt.Local().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}
