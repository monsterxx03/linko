package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/monsterxx03/linko/pkg/dns"
	"github.com/monsterxx03/linko/pkg/mitm"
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
}

type StatsResponse struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
}

func NewAdminServer(addr string, uiPath string, uiEmbed bool, dnsServer *dns.DNSServer, eventBus *mitm.EventBus, llmEventBus *mitm.EventBus) *AdminServer {
	// Register SSE serializers so each event is serialized exactly once at
	// publish time, regardless of subscriber count.
	if eventBus != nil {
		eventBus.SetSerializer(serializeTrafficEvent)
	}
	if llmEventBus != nil {
		llmEventBus.SetSerializer(serializeLLMEvent)
	}
	return &AdminServer{
		addr:        addr,
		uiPath:      uiPath,
		uiEmbed:     uiEmbed,
		dnsServer:   dnsServer,
		eventBus:    eventBus,
		llmEventBus: llmEventBus,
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

	subscriber := bus.SubscribeWithName(subscriberName)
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
