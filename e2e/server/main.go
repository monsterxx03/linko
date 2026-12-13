package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/monsterxx03/linko/pkg/admin"
	"github.com/monsterxx03/linko/pkg/mitm"
)

type directUpstream struct {
	addr string
}

func (d directUpstream) Connect(_ string, _ int) (net.Conn, error) {
	return net.DialTimeout("tcp", d.addr, 5*time.Second)
}

func (d directUpstream) IsEnabled() bool {
	return true
}

func newMockOriginMux() *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Content-Encoding", "br")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		bw := brotli.NewWriter(w)

		chunks := []string{
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_e2e_1\",\"type\":\"message\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":42}}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"先检查城市参数\"}}\n\n" +
				"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_weather_1\",\"name\":\"get_weather\"}}\n\n",
			"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\"}}\n\n",
			"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"Beijing\\\"}\"}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"text_delta\",\"text\":\"北京\"}}\n\n",
			"data: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"text_delta\",\"text\":\"今天晴。\"}}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":18}}\n\n",
		}

		for i, chunk := range chunks {
			_, _ = bw.Write([]byte(chunk))
			_ = bw.Flush()
			if flusher != nil {
				flusher.Flush()
			}
			if i < len(chunks)-1 {
				time.Sleep(120 * time.Millisecond)
			}
		}
		_ = bw.Close()
		if flusher != nil {
			flusher.Flush()
		}
	})

	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)

		payload := `{
			"id":"chatcmpl_e2e_1",
			"object":"chat.completion",
			"model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"OpenAI mock reply"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":15,"completion_tokens":9,"total_tokens":24}
		}`

		var gzBuf bytes.Buffer
		zw := gzip.NewWriter(&gzBuf)
		_, _ = zw.Write([]byte(payload))
		_ = zw.Close()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzBuf.Bytes())
	})

	mux.HandleFunc("/v1beta/models/gemini-2.5-flash:streamGenerateContent", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		chunks := []string{
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"规划查询步骤\"},{\"functionCall\":{\"id\":\"call_cal_1\",\"name\":\"list_events\",\"args\":{\"date\":\"today\"}}}]},\"index\":0}]}\n\n",
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"今天安排空闲。\"}]},\"finishReason\":\"STOP\",\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":30,\"candidatesTokenCount\":12,\"totalTokenCount\":42}}\n\n",
		}
		for i, chunk := range chunks {
			_, _ = w.Write([]byte(chunk))
			if flusher != nil {
				flusher.Flush()
			}
			if i < len(chunks)-1 {
				time.Sleep(100 * time.Millisecond)
			}
		}
	})

	return mux
}

func sendThroughMITM(mitmAddr string, caPool *x509.CertPool, hostname, path string, headers map[string]string, body string) error {
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				rawConn, err := dialer.DialContext(ctx, "tcp", mitmAddr)
				if err != nil {
					return nil, err
				}
				tlsConn := tls.Client(rawConn, &tls.Config{
					ServerName: hostname,
					RootCAs:    caPool,
					NextProtos: []string{"http/1.1"},
				})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = rawConn.Close()
					return nil, err
				}
				return tlsConn, nil
			},
		},
	}

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("https://%s%s", hostname, path), bytes.NewBufferString(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Drain response so the MITM relay processes the full body before returning.
	_, err = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}
	return err
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	tmpDir, err := os.MkdirTemp("", "linko-e2e-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpDir)

	mgr, err := mitm.NewManager(mitm.ManagerConfig{
		CACertPath:          filepath.Join(tmpDir, "ca.crt"),
		CAKeyPath:           filepath.Join(tmpDir, "ca.key"),
		CertCacheDir:        filepath.Join(tmpDir, "certs"),
		Enabled:             true,
		EventHistorySize:    100,
		LLMEventHistorySize: 200,
	}, logger)
	if err != nil {
		panic(err)
	}

	caPool := x509.NewCertPool()
	caPool.AddCert(mgr.GetCACertificate())
	mgr.SetServerRootCAs(caPool)

	// Start mock HTTPS origin server using certs signed by the test CA.
	originLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := hello.ServerName
			if name == "" {
				name = "localhost"
			}
			return mgr.GetSiteCertificate(name)
		},
	})
	if err != nil {
		panic(err)
	}
	defer originLn.Close()

	originSrv := &http.Server{Handler: newMockOriginMux()}
	go func() { _ = originSrv.Serve(originLn) }()
	defer originSrv.Close()

	originAddr := originLn.Addr().String()
	originTCP := originLn.Addr().(*net.TCPAddr)

	// Start local MITM listener accepting direct TLS client connections.
	mitmLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer mitmLn.Close()

	mitmAddr := mitmLn.Addr().String()
	upstream := directUpstream{addr: originAddr}
	go func() {
		for {
			conn, err := mitmLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				handler := mgr.ConnectionHandlerWithPeekReader(upstream, nil)
				if err := handler.HandleConnection(c, originTCP.IP, originTCP.Port); err != nil {
					logger.Warn("MITM handle connection error", "error", err)
				}
			}(conn)
		}
	}()

	// Start real AdminServer serving embedded built UI.
	adminSrv := admin.NewAdminServer("127.0.0.1:0", "", true, nil, mgr.GetEventBus(), mgr.GetLLMEventBus())
	if err := adminSrv.Start(); err != nil {
		panic(err)
	}
	defer adminSrv.Stop()

	// Start control HTTP server to trigger simulated client calls through MITM.
	ctrlMux := http.NewServeMux()
	ctrlMux.HandleFunc("/trigger/anthropic-stream", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		err := sendThroughMITM(
			mitmAddr,
			caPool,
			"api.anthropic.com",
			"/v1/messages",
			map[string]string{
				"X-Tachi-Session-Id": "e2e-conv-1",
				"X-Custom-Quote":     "user's-check",
				"X-Api-Key":          "e2e-secret-key",
			},
			`{"model":"claude-3-5-sonnet-20241022","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":"帮我查下天气"}]}`,
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	ctrlMux.HandleFunc("/trigger/openai-chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		err := sendThroughMITM(
			mitmAddr,
			caPool,
			"api.openai.com",
			"/v1/chat/completions",
			map[string]string{
				"X-Tachi-Session-Id": "e2e-conv-2",
			},
			`{"model":"gpt-4o","messages":[{"role":"user","content":"ping openai"}]}`,
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	ctrlMux.HandleFunc("/trigger/gemini-stream", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		err := sendThroughMITM(
			mitmAddr,
			caPool,
			"generativelanguage.googleapis.com",
			"/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
			map[string]string{
				"X-Tachi-Session-Id": "e2e-conv-3",
			},
			`{"model":"gemini-2.5-flash","contents":[{"role":"user","parts":[{"text":"用 Gemini 查一下日程"}]}]}`,
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	ctrlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer ctrlLn.Close()
	ctrlSrv := &http.Server{Handler: ctrlMux}
	go func() { _ = ctrlSrv.Serve(ctrlLn) }()
	defer ctrlSrv.Close()

	readyPayload, _ := json.Marshal(map[string]string{
		"adminUrl":   "http://" + adminSrv.Addr(),
		"controlUrl": "http://" + ctrlLn.Addr().String(),
	})
	fmt.Printf("READY %s\n", readyPayload)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
}
