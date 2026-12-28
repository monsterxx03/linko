package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/monsterxx03/linko/pkg/ui"
)

const DefaultInspectWebAddr = "127.0.0.1:9810"

// InspectServer serves the embedded Linko Web UI in pure read-only offline mode
// for a single .linko.jsonl recording file. It never starts a proxy, DNS server,
// firewall rules, or live capture/recording endpoints.
type InspectServer struct {
	addr          string
	recordingPath string
	server        *http.Server
	listener      net.Listener
	wg            sync.WaitGroup
}

type inspectInfoResponse struct {
	Offline  bool   `json:"offline"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
}

// NewInspectServer creates a read-only web server for viewing recordingPath.
// When addr is empty, Start binds DefaultInspectWebAddr and automatically falls
// back to an ephemeral localhost port if that port is already in use.
func NewInspectServer(addr, recordingPath string) *InspectServer {
	return &InspectServer{
		addr:          addr,
		recordingPath: recordingPath,
	}
}

// Start binds the TCP listener and begins serving the read-only inspect UI.
func (s *InspectServer) Start() error {
	ln, err := s.listen()
	if err != nil {
		return err
	}
	s.listener = ln

	mux := http.NewServeMux()
	mux.Handle("/", serveEmbeddedAdminUI())
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/api/inspect/info", s.handleInfo)
	mux.HandleFunc("/api/inspect/recording", s.handleRecording)

	s.server = &http.Server{Handler: mux}
	s.wg.Go(func() {
		_ = s.server.Serve(s.listener)
	})
	return nil
}

func (s *InspectServer) listen() (net.Listener, error) {
	if s.addr != "" {
		ln, err := net.Listen("tcp", s.addr)
		if err != nil {
			return nil, fmt.Errorf("listen on %s: %w", s.addr, err)
		}
		return ln, nil
	}

	ln, err := net.Listen("tcp", DefaultInspectWebAddr)
	if err == nil {
		return ln, nil
	}
	// Fall back to a free ephemeral port if 9810 is occupied (e.g. live linko running).
	ln, fallbackErr := net.Listen("tcp", "127.0.0.1:0")
	if fallbackErr != nil {
		return nil, fmt.Errorf("listen on %s (%v) and fallback 127.0.0.1:0 (%w)", DefaultInspectWebAddr, err, fallbackErr)
	}
	return ln, nil
}

// Addr returns the bound host:port after Start succeeds.
func (s *InspectServer) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// URL returns the http:// URL for opening the inspect UI in a browser.
func (s *InspectServer) URL() string {
	addr := s.Addr()
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	return "http://" + addr
}

// Stop shuts down the HTTP server and waits for its serving goroutine to exit.
func (s *InspectServer) Stop() {
	if s.server != nil {
		_ = s.server.Close()
	}
	s.wg.Wait()
}

func (s *InspectServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status": "ok",
		"mode":   "inspect",
	})
}

func (s *InspectServer) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(inspectInfoResponse{
		Offline:  true,
		Filename: filepath.Base(s.recordingPath),
		Path:     s.recordingPath,
	})
}

func (s *InspectServer) handleRecording(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, err := os.ReadFile(s.recordingPath)
	if err != nil {
		http.Error(w, "Failed to read recording file", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func serveEmbeddedAdminUI() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/" {
			path = "/admin.html"
		}

		data, err := ui.AdminFS.ReadFile("dist/admin" + path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				http.NotFound(w, r)
			} else {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
			return
		}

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
		http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(data))
	})
}
