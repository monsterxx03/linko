package mitm

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/monsterxx03/linko/pkg/mitm/llm"
)

// mockHTTPProcessor implements HTTPProcessorInterface for testing
type mockHTTPProcessor struct {
	t                   *testing.T
	pendingReqs         map[string]*HTTPMessage
	pendingResps        map[string]*HTTPMessage
	processRequestFunc  func(data []byte, requestID string) ([]byte, *HTTPMessage, bool, error)
	processResponseFunc func(data []byte, requestID string) ([]byte, *HTTPMessage, bool, error)
}

func newMockHTTPProcessor(t *testing.T) *mockHTTPProcessor {
	return &mockHTTPProcessor{
		t:            t,
		pendingReqs:  make(map[string]*HTTPMessage),
		pendingResps: make(map[string]*HTTPMessage),
	}
}

func (m *mockHTTPProcessor) ProcessRequest(inputData []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
	if m.processRequestFunc != nil {
		return m.processRequestFunc(inputData, requestID)
	}
	// Default: return the input data as-is, with no message
	return inputData, nil, false, nil
}

func (m *mockHTTPProcessor) ProcessResponse(inputData []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
	if m.processResponseFunc != nil {
		return m.processResponseFunc(inputData, requestID)
	}
	// Default: return the input data as-is, with no message
	return inputData, nil, false, nil
}

func (m *mockHTTPProcessor) ClearPending(requestID string) {
	delete(m.pendingReqs, requestID)
	delete(m.pendingResps, requestID)
}

func (m *mockHTTPProcessor) ClearPendingByPrefix(prefix string) {
	for id := range m.pendingReqs {
		if strings.HasPrefix(id, prefix) {
			delete(m.pendingReqs, id)
		}
	}
	for id := range m.pendingResps {
		if strings.HasPrefix(id, prefix) {
			delete(m.pendingResps, id)
		}
	}
}

func (m *mockHTTPProcessor) GetPendingMessage(requestID string) (*HTTPMessage, bool) {
	if msg, ok := m.pendingReqs[requestID]; ok {
		return msg, true
	}
	if msg, ok := m.pendingResps[requestID]; ok {
		return msg, true
	}
	return nil, false
}

// mockProvider implements llm.Provider for testing
type mockProvider struct {
	t          *testing.T
	matched    bool
	matchFunc  func(hostname, path string, body []byte) bool
	resp       *llm.LLMResponse
	respErr    error
	reqInfo    *llm.RequestInfo
	reqInfoErr error
	deltas     []llm.TokenDelta
}

func newMockProvider(t *testing.T) *mockProvider {
	return &mockProvider{t: t}
}

func (m *mockProvider) Match(hostname, path string, body []byte) bool {
	if m.matchFunc != nil {
		return m.matchFunc(hostname, path, body)
	}
	return m.matched
}

func (m *mockProvider) ParseResponse(path string, body []byte) (*llm.LLMResponse, error) {
	return m.resp, m.respErr
}

func (m *mockProvider) ParseSSEStreamFrom(body []byte, startPos int) []llm.TokenDelta {
	return m.deltas
}

func (m *mockProvider) ParseFullRequest(hostname string, headers map[string]string, body []byte) (*llm.RequestInfo, error) {
	return m.reqInfo, m.reqInfoErr
}

func TestLLMInspector_InspectRequest_Basic(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")

	// Setup mock HTTP processor
	mockProc := newMockHTTPProcessor(t)
	mockProc.processRequestFunc = func(data []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			Method:      "POST",
			ContentType: "application/json",
			Body:        []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		}
		return data, msg, true, nil
	}
	inspector.httpProc = mockProc

	// Setup mock provider
	mockProvider := newMockProvider(t)
	mockProvider.matched = true
	mockProvider.reqInfo = &llm.RequestInfo{
		ConversationID: "conv-123",
		Model:          "gpt-4",
		Messages: []llm.LLMMessage{
			{Role: "user", Content: []string{"hello"}},
		},
	}
	// Override FindProvider to return our mock
	// Note: We can't easily override FindProvider, so we test the flow indirectly

	// Process request
	requestData := []byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Length: 50\r\n\r\n{\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
	result, err := inspector.Inspect(DirectionClientToServer, requestData, "api.openai.com", "conn-1", "req-1")

	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	// Result should be unchanged
	if !bytesEqual(result, requestData) {
		t.Error("Expected result to match input")
	}
}

func TestLLMInspector_InspectRequest_NoProvider(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "unknown.com")

	// Setup mock HTTP processor that returns a valid message
	mockProc := newMockHTTPProcessor(t)
	mockProc.processRequestFunc = func(data []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "unknown.com",
			Path:        "/unknown",
			Method:      "POST",
			ContentType: "application/json",
			Body:        []byte(`{}`),
		}
		return data, msg, true, nil
	}
	inspector.httpProc = mockProc

	// Process request - should not panic even without a matching provider
	requestData := []byte("POST /unknown HTTP/1.1\r\nHost: unknown.com\r\nContent-Length: 2\r\n\r\n{}")
	result, err := inspector.Inspect(DirectionClientToServer, requestData, "unknown.com", "conn-1", "req-2")

	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	_ = result // Should be unchanged
}

func TestLLMInspector_InspectRequest_EmptyBody(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")

	// Setup mock HTTP processor that returns empty body
	mockProc := newMockHTTPProcessor(t)
	mockProc.processRequestFunc = func(data []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			Method:      "POST",
			ContentType: "application/json",
			Body:        []byte{},
		}
		return data, msg, true, nil
	}
	inspector.httpProc = mockProc

	// Process request with empty body - should not panic
	requestData := []byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Length: 0\r\n\r\n")
	result, err := inspector.Inspect(DirectionClientToServer, requestData, "api.openai.com", "conn-1", "req-3")

	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	_ = result
}

func TestLLMInspector_InspectResponse_Basic(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")
	requestID := "req-4"

	// First, process a request to set up the conversation
	mockProc := newMockHTTPProcessor(t)
	mockProc.processRequestFunc = func(data []byte, rid string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			Method:      "POST",
			ContentType: "application/json",
			Body:        []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		}
		return data, msg, true, nil
	}
	inspector.httpProc = mockProc

	requestData := []byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Length: 50\r\n\r\n{\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
	_, _ = inspector.Inspect(DirectionClientToServer, requestData, "api.openai.com", "conn-1", requestID)

	// Now process response - setup mock to return a complete response
	mockProc.processResponseFunc = func(data []byte, rid string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			StatusCode:  200,
			ContentType: "application/json",
			Body:        []byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`),
		}
		return data, msg, true, nil
	}

	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 60\r\n\r\n{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}")
	result, err := inspector.Inspect(DirectionServerToClient, responseData, "api.openai.com", "conn-1", requestID)

	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	_ = result
}

func TestLLMInspector_InspectResponse_SSE(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")
	requestID := "req-5"

	// First process a request
	mockProc := newMockHTTPProcessor(t)
	mockProc.processRequestFunc = func(data []byte, rid string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			Method:      "POST",
			ContentType: "application/json",
			Body:        []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		}
		return data, msg, true, nil
	}
	inspector.httpProc = mockProc

	requestData := []byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Length: 50\r\n\r\n{\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
	_, _ = inspector.Inspect(DirectionClientToServer, requestData, "api.openai.com", "conn-1", requestID)

	// Now process SSE response
	mockProc.processResponseFunc = func(data []byte, rid string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			StatusCode:  200,
			ContentType: "text/event-stream",
			Body:        []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"),
			IsSSE:       true,
		}
		return data, msg, false, nil
	}

	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	result, err := inspector.Inspect(DirectionServerToClient, responseData, "api.openai.com", "conn-1", requestID)

	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	_ = result
}

func TestLLMInspector_InspectResponse_EmptyData(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")

	// Process empty data - should not panic
	result, err := inspector.Inspect(DirectionServerToClient, []byte{}, "api.openai.com", "conn-1", "req-6")

	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	if len(result) != 0 {
		t.Error("Expected empty result for empty input")
	}
}

func TestLLMInspector_InspectRequest_Incremental(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")
	requestID := "req-7"

	// First chunk - incomplete request
	mockProc := newMockHTTPProcessor(t)
	mockProc.processRequestFunc = func(data []byte, rid string) ([]byte, *HTTPMessage, bool, error) {
		// Return incomplete (no message)
		return data, nil, false, nil
	}
	inspector.httpProc = mockProc

	chunk1 := []byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Length: 50\r\n\r\n{\"mess")
	result1, err := inspector.Inspect(DirectionClientToServer, chunk1, "api.openai.com", "conn-1", requestID)

	if err != nil {
		t.Fatalf("Inspect chunk1 failed: %v", err)
	}

	_ = result1

	// Second chunk - complete request
	mockProc.processRequestFunc = func(data []byte, rid string) ([]byte, *HTTPMessage, bool, error) {
		msg := &HTTPMessage{
			Hostname:    "api.openai.com",
			Path:        "/v1/chat/completions",
			Method:      "POST",
			ContentType: "application/json",
			Body:        []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		}
		return data, msg, true, nil
	}

	chunk2 := []byte("ages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
	result2, err := inspector.Inspect(DirectionClientToServer, chunk2, "api.openai.com", "conn-1", requestID)

	if err != nil {
		t.Fatalf("Inspect chunk2 failed: %v", err)
	}

	_ = result2
}

// bytesEqual compares two byte slices
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- SSE stream state cleanup tests (real HTTPProcessor + real Anthropic parser) ---

// newAnthropicRequest builds a complete raw HTTP request for the Anthropic
// Messages API.
func newAnthropicRequest(body string) []byte {
	return fmt.Appendf(nil, "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
}

const anthropicTestBody = `{"model":"claude-3-5-sonnet-20241022","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

const sseResponseHeaders = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n"

// assertLLMStateCleared asserts that no per-request state is left behind in
// the inspector or its HTTP processor.
func assertLLMStateCleared(t *testing.T, inspector *LLMInspector, requestID string) {
	t.Helper()
	if _, ok := inspector.requestPaths.Load(requestID); ok {
		t.Error("requestPaths entry not cleared")
	}
	if _, ok := inspector.conversationIDs.Load(requestID); ok {
		t.Error("conversationIDs entry not cleared")
	}
	if _, ok := inspector.processedBytes.Load(requestID); ok {
		t.Error("processedBytes entry not cleared")
	}
	if _, ok := inspector.accumulatedContent.Load(requestID); ok {
		t.Error("accumulatedContent entry not cleared")
	}
	if _, ok := inspector.accumulatedThinking.Load(requestID); ok {
		t.Error("accumulatedThinking entry not cleared")
	}
	if _, ok := inspector.toolCalls.Load(requestID); ok {
		t.Error("toolCalls entry not cleared")
	}
	if _, ok := inspector.streamStates.Load(requestID); ok {
		t.Error("streamStates entry not cleared")
	}
	if _, ok := inspector.ignoredRequests.Load(requestID); ok {
		t.Error("ignoredRequests entry not cleared")
	}
	if _, ok := inspector.httpProc.GetPendingMessage(requestID); ok {
		t.Error("httpProc pending entry not cleared")
	}
}

// TestLLMInspector_SSEStreamCleanupOnComplete verifies that a cleanly
// terminated SSE stream (message_delta with stop_reason) releases all
// per-request state immediately.
func TestLLMInspector_SSEStreamCleanupOnComplete(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "") // real HTTPProcessor
	const connID = "conn-cleanup"
	requestID := connID + "-1"

	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}
	if _, ok := inspector.requestPaths.Load(requestID); !ok {
		t.Fatal("expected requestPaths entry after request")
	}

	chunk1 := sseResponseHeaders +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":10}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n"
	chunk2 := "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" world\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"

	if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk1), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk1 inspect failed: %v", err)
	}
	// Mid-stream: state must still be present.
	if _, ok := inspector.processedBytes.Load(requestID); !ok {
		t.Fatal("expected processedBytes entry mid-stream")
	}

	if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk2), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk2 inspect failed: %v", err)
	}

	assertLLMStateCleared(t, inspector, requestID)
}

// TestLLMInspector_OnConnectionClosedPurgesAbortedStream verifies the
// connection-close backstop: a stream that never terminates (client abort)
// leaves state behind, and OnConnectionClosed must purge it.
func TestLLMInspector_OnConnectionClosedPurgesAbortedStream(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "")
	const connID = "conn-abort"
	requestID := connID + "-1"

	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	// Stream starts but never terminates.
	chunk1 := sseResponseHeaders +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk1), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk inspect failed: %v", err)
	}

	// Sanity: leaked state exists before the hook runs.
	if _, ok := inspector.accumulatedContent.Load(requestID); !ok {
		t.Fatal("expected accumulatedContent entry before abort")
	}
	if _, ok := inspector.httpProc.GetPendingMessage(requestID); !ok {
		t.Fatal("expected pending response before abort")
	}

	inspector.OnConnectionClosed(connID)

	assertLLMStateCleared(t, inspector, requestID)
}

// TestLLMInspector_SSEStreamLargerThanMaxBodyCompletes verifies that streams
// larger than maxBodySize (1MB default) are not truncated, so the terminating
// event is still seen and state is cleaned up. Before the truncation fix,
// token parsing stalled at 1MB and the stream never completed.
func TestLLMInspector_SSEStreamLargerThanMaxBodyCompletes(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 10)
	inspector := NewLLMInspector(logger, eventBus, "")
	const connID = "conn-big"
	requestID := connID + "-1"

	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	// ~1.2MB of text deltas, beyond the 1MB default maxBodySize.
	var sb strings.Builder
	sb.WriteString(sseResponseHeaders)
	text := strings.Repeat("x", 4096)
	for sb.Len() < 1200*1024 {
		sb.WriteString(fmt.Sprintf("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text))
	}
	chunk2 := "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"

	if _, err := inspector.Inspect(DirectionServerToClient, []byte(sb.String()), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk1 inspect failed: %v", err)
	}
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk2), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk2 inspect failed: %v", err)
	}

	assertLLMStateCleared(t, inspector, requestID)
}

// TestLLMInspector_StreamingToolCallAcrossReads verifies that a streamed tool
// call announced in one read keeps its name, ID and arguments when the
// arguments arrive in later reads. The provider parsers only see the bytes of
// a single read, so the inspector has to carry the call forward itself;
// before this, every multi-read tool call reached the UI with no arguments.
func TestLLMInspector_StreamingToolCallAcrossReads(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "api.openai.com")
	const connID = "conn-tool"
	requestID := connID + "-1"

	reqBody := `{"messages":[{"role":"user","content":"weather?"}]}`
	req := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(reqBody), reqBody)
	if _, err := inspector.Inspect(DirectionClientToServer, []byte(req), "api.openai.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	sub := eventBus.SubscribeWithName("test")
	defer eventBus.Unsubscribe(sub)

	callStart := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather"}}]}}]}` + "\n\n"
	callArgs1 := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}` + "\n\n"
	callArgs2 := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"SF\"}"}}]}}]}` + "\n\n"
	finish := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"

	// Three separate reads: announcement, then the arguments in two pieces.
	for i, chunk := range []string{sseResponseHeaders + callStart, callArgs1, callArgs2, finish} {
		if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk), "api.openai.com", connID, requestID); err != nil {
			t.Fatalf("chunk %d inspect failed: %v", i, err)
		}
	}

	var msg *llm.LLMMessageEvent
	timeout := time.After(2 * time.Second)
	for msg == nil {
		select {
		case pe := <-sub.Channel:
			if pe.Err != nil {
				t.Fatalf("serialization error: %v", pe.Err)
			}
			var event TrafficEvent
			if err := json.Unmarshal(pe.Data, &event); err != nil {
				t.Fatalf("bad payload: %v", err)
			}
			if event.Direction != "llm_message" {
				continue
			}
			raw, err := json.Marshal(event.Extra)
			if err != nil {
				t.Fatalf("re-marshal extra: %v", err)
			}
			ev := &llm.LLMMessageEvent{}
			if err := json.Unmarshal(raw, ev); err != nil {
				t.Fatalf("decode message event: %v", err)
			}
			if ev.Message.Role == "assistant" {
				msg = ev
			}
		case <-timeout:
			t.Fatal("no assistant llm_message event published")
		}
	}

	if len(msg.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want 1: %+v", len(msg.Message.ToolCalls), msg.Message.ToolCalls)
	}
	call := msg.Message.ToolCalls[0]
	if call.ID != "call_1" || call.Function.Name != "get_weather" {
		t.Errorf("tool call = %+v, want call_1/get_weather", call)
	}
	if want := `{"city":"SF"}`; call.Function.Arguments != want {
		t.Errorf("arguments = %q, want %q", call.Function.Arguments, want)
	}

	assertLLMStateCleared(t, inspector, requestID)
}

func decodeLLMEvents(t *testing.T, sub *Subscriber) (tokens []llm.LLMTokenEvent, messages []llm.LLMMessageEvent) {
	t.Helper()
	for {
		select {
		case pe := <-sub.Channel:
			if pe.Err != nil {
				t.Fatalf("serialization error: %v", pe.Err)
			}
			var event TrafficEvent
			if err := json.Unmarshal(pe.Data, &event); err != nil {
				t.Fatalf("bad payload: %v", err)
			}
			raw, err := json.Marshal(event.Extra)
			if err != nil {
				t.Fatalf("re-marshal extra: %v", err)
			}
			switch event.Direction {
			case "llm_token":
				var ev llm.LLMTokenEvent
				if err := json.Unmarshal(raw, &ev); err != nil {
					t.Fatalf("decode token: %v", err)
				}
				tokens = append(tokens, ev)
			case "llm_message":
				var ev llm.LLMMessageEvent
				if err := json.Unmarshal(raw, &ev); err != nil {
					t.Fatalf("decode message: %v", err)
				}
				if ev.Message.Role == "assistant" {
					messages = append(messages, ev)
				}
			}
		default:
			return tokens, messages
		}
	}
}

func TestLLMInspector_SSE_SplitLinePreserved(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "")
	const connID = "conn-split"
	requestID := connID + "-1"

	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	sub := eventBus.SubscribeWithName("test-split")
	defer eventBus.Unsubscribe(sub)

	// Chunk 1 has one complete event plus a second event split mid-JSON (no trailing \n).
	chunk1 := sseResponseHeaders +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_del"
	chunk2 := "ta\",\"text\":\" world\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"

	if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk1), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk1 inspect failed: %v", err)
	}
	tokens1, _ := decodeLLMEvents(t, sub)
	if len(tokens1) != 1 || tokens1[0].Delta != "Hello" {
		t.Fatalf("after chunk1 got tokens %+v, want single 'Hello'", tokens1)
	}

	if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk2), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("chunk2 inspect failed: %v", err)
	}
	tokens2, msgs2 := decodeLLMEvents(t, sub)
	if len(tokens2) != 1 || tokens2[0].Delta != " world" || !tokens2[0].IsComplete {
		t.Fatalf("after chunk2 got tokens %+v, want ' world' with IsComplete=true", tokens2)
	}
	if len(msgs2) != 1 || len(msgs2[0].Message.Content) != 1 || msgs2[0].Message.Content[0] != "Hello world" {
		t.Fatalf("got assistant messages %+v, want 'Hello world'", msgs2)
	}
	assertLLMStateCleared(t, inspector, requestID)
}

func TestLLMInspector_SSE_Brotli_IncrementalStreaming(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "")
	const connID = "conn-br"
	requestID := connID + "-1"

	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	sub := eventBus.SubscribeWithName("test-br")
	defer eventBus.Unsubscribe(sub)

	var brBuf bytes.Buffer
	bw := brotli.NewWriter(&brBuf)

	writeFlushedChunk := func(s string, finish bool) []byte {
		prev := brBuf.Len()
		bw.Write([]byte(s))
		if finish {
			bw.Close()
		} else {
			bw.Flush()
		}
		payload := brBuf.Bytes()[prev:]
		if finish {
			return []byte(fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(payload), payload))
		}
		return []byte(fmt.Sprintf("%x\r\n%s\r\n", len(payload), payload))
	}

	headers := "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: br\r\nTransfer-Encoding: chunked\r\n\r\n"
	c1 := append([]byte(headers), writeFlushedChunk("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"One \"}}\n\n", false)...)
	c2 := writeFlushedChunk("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Two\"}}\n\n", false)
	c3 := writeFlushedChunk("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n", true)

	if _, err := inspector.Inspect(DirectionServerToClient, c1, "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("c1 failed: %v", err)
	}
	t1, _ := decodeLLMEvents(t, sub)
	if len(t1) != 1 || t1[0].Delta != "One " {
		t.Fatalf("chunk1 tokens = %+v, want incremental 'One '", t1)
	}

	if _, err := inspector.Inspect(DirectionServerToClient, c2, "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("c2 failed: %v", err)
	}
	t2, _ := decodeLLMEvents(t, sub)
	if len(t2) != 1 || t2[0].Delta != "Two" {
		t.Fatalf("chunk2 tokens = %+v, want incremental 'Two'", t2)
	}

	if _, err := inspector.Inspect(DirectionServerToClient, c3, "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("c3 failed: %v", err)
	}
	t3, m3 := decodeLLMEvents(t, sub)
	if len(t3) != 1 || !t3[0].IsComplete {
		t.Fatalf("chunk3 tokens = %+v, want IsComplete=true", t3)
	}
	if len(m3) != 1 || len(m3[0].Message.Content) != 1 || m3[0].Message.Content[0] != "One Two" {
		t.Fatalf("final message = %+v, want 'One Two'", m3)
	}
	assertLLMStateCleared(t, inspector, requestID)
}

func TestLLMInspector_SSE_Gzip_PartialHeaderDoesNotAdvanceProcessedBytes(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "")
	const connID = "conn-gzip-partial"
	requestID := connID + "-1"

	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	sub := eventBus.SubscribeWithName("test-gzip-partial")
	defer eventBus.Unsubscribe(sub)

	plain := "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Streamed\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	zw.Write([]byte(plain))
	zw.Close()
	gz := gzBuf.Bytes()

	// Chunk 1 sends headers + only 4 bytes of the 10-byte gzip header.
	headers := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(gz))
	c1 := append([]byte(headers), gz[:4]...)
	if _, err := inspector.Inspect(DirectionServerToClient, c1, "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("c1 failed: %v", err)
	}
	if _, ok := inspector.processedBytes.Load(requestID); ok {
		t.Fatal("processedBytes must not advance while gzip stream has not decoded plaintext")
	}

	if _, err := inspector.Inspect(DirectionServerToClient, gz[4:], "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("c2 failed: %v", err)
	}
	_, msgs := decodeLLMEvents(t, sub)
	if len(msgs) != 1 || len(msgs[0].Message.Content) != 1 || msgs[0].Message.Content[0] != "Streamed" {
		t.Fatalf("final message = %+v, want 'Streamed'", msgs)
	}
	assertLLMStateCleared(t, inspector, requestID)
}

func TestLLMInspector_ErrorAndNonLLMResponseClearState(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 20)
	inspector := NewLLMInspector(logger, eventBus, "")

	// 1. Anthropic API error response clears all per-request state.
	const errReqID = "conn-err-1"
	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", "conn-err", errReqID); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	errBody := `{"type":"error","error":{"type":"rate_limit_error","message":"too many requests"}}`
	errResp := fmt.Sprintf("HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(errBody), errBody)
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(errResp), "api.anthropic.com", "conn-err", errReqID); err != nil {
		t.Fatalf("error response failed: %v", err)
	}
	assertLLMStateCleared(t, inspector, errReqID)

	// 2. Non-LLM response clears cached requestPaths/conversationIDs immediately.
	const nonLLMReqID = "conn-other-1"
	otherReq := "POST /v1/messages HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"
	if _, err := inspector.Inspect(DirectionClientToServer, []byte(otherReq), "example.com", "conn-other", nonLLMReqID); err != nil {
		t.Fatalf("non-llm request failed: %v", err)
	}
	otherResp := "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: 2\r\n\r\nok"
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(otherResp), "example.com", "conn-other", nonLLMReqID); err != nil {
		t.Fatalf("non-llm response failed: %v", err)
	}
	assertLLMStateCleared(t, inspector, nonLLMReqID)
}

func TestInspectorChain_SharedHTTPProcessorParsesOnce(t *testing.T) {
	logger := slog.Default()
	trafficBus := NewEventBus(logger, 20)
	llmBus := NewEventBus(logger, 20)

	sharedProc := NewHTTPProcessor(logger, DefaultMaxBodySize)
	llmInsp := NewLLMInspector(logger, llmBus, "")
	sseInsp := NewSSEInspector(logger, trafficBus, "", DefaultMaxBodySize)

	chain := NewInspectorChain()
	chain.SetHTTPProcessor(sharedProc)
	chain.Add(llmInsp)
	chain.Add(sseInsp)

	llmSub := llmBus.SubscribeWithName("test-shared-llm")
	defer llmBus.Unsubscribe(llmSub)
	trafficSub := trafficBus.SubscribeWithName("test-shared-traffic")
	defer trafficBus.Unsubscribe(trafficSub)

	const connID = "conn-shared"
	const requestID = connID + "-1"

	if err := chain.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("Inspect request failed: %v", err)
	}
	chunk1 := sseResponseHeaders +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Shared\"}}\n\n"
	chunk2 := "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"

	if err := chain.Inspect(DirectionServerToClient, []byte(chunk1), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("Inspect chunk1 failed: %v", err)
	}
	if err := chain.Inspect(DirectionServerToClient, []byte(chunk2), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("Inspect chunk2 failed: %v", err)
	}

	_, msgs := decodeLLMEvents(t, llmSub)
	if len(msgs) != 1 || msgs[0].Message.Content[0] != "Shared" {
		t.Fatalf("LLM messages = %+v, want 'Shared'", msgs)
	}
	select {
	case ev := <-trafficSub.Channel:
		if ev.Event == nil || ev.Event.Request == nil {
			t.Fatalf("expected traffic event with request, got %+v", ev)
		}
	default:
		t.Fatal("expected traffic event on trafficBus")
	}

	// Individual inspectors' private HTTPProcessors must remain untouched.
	if _, ok := llmInsp.httpProc.GetPendingMessage(requestID); ok {
		t.Error("llmInsp.httpProc should not be populated when chain shares HTTPProcessor")
	}
	if _, ok := sseInsp.httpProc.GetPendingMessage(requestID); ok {
		t.Error("sseInsp.httpProc should not be populated when chain shares HTTPProcessor")
	}
	// Shared HTTPProcessor must be cleared as soon as the LLM stream completes.
	if _, ok := sharedProc.GetPendingMessage(requestID); ok {
		t.Error("sharedProc pending entry was not cleared on stream completion")
	}
	assertLLMStateCleared(t, llmInsp, requestID)
}

func TestLLMInspector_StreamingPreservesInputTokensAndThinking(t *testing.T) {
	logger := slog.Default()
	bus := NewEventBus(logger, 100)
	insp := NewLLMInspector(logger, bus, "")
	sub := bus.SubscribeWithName("test-usage")
	defer bus.Unsubscribe(sub)

	const connID = "conn-usage"
	const requestID = connID + "-1"

	if _, err := insp.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("Inspect request failed: %v", err)
	}

	chunk1 := sseResponseHeaders +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":80}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"step 1\"}}\n\n"
	chunk2 := "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Done\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":20}}\n\n"

	if _, err := insp.Inspect(DirectionServerToClient, []byte(chunk1), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("Inspect chunk1 failed: %v", err)
	}
	if _, err := insp.Inspect(DirectionServerToClient, []byte(chunk2), "api.anthropic.com", connID, requestID); err != nil {
		t.Fatalf("Inspect chunk2 failed: %v", err)
	}

	_, msgs := decodeLLMEvents(t, sub)
	if len(msgs) != 1 {
		t.Fatalf("got %d assistant llm_message events, want 1", len(msgs))
	}
	finalMsg := msgs[0]
	if finalMsg.TotalTokens != 100 || finalMsg.TokenCount != 20 {
		t.Errorf("finalMsg tokens = (TokenCount=%d, TotalTokens=%d), want (20, 100)", finalMsg.TokenCount, finalMsg.TotalTokens)
	}
	if finalMsg.Message.Thinking != "step 1" {
		t.Errorf("finalMsg.Message.Thinking = %q, want %q", finalMsg.Message.Thinking, "step 1")
	}
	assertLLMStateCleared(t, insp, requestID)
}

func TestLLMInspector_ResponsesSSEStream(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "") // real HTTPProcessor
	const connID = "conn-resp"
	requestID := connID + "-1"

	reqBody := `{"model":"gpt-5-codex","instructions":"You are Codex.","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"weather?"}]}]}`
	req := fmt.Sprintf("POST /v1/responses HTTP/1.1\r\nHost: chatgpt.com\r\nContent-Type: application/json\r\nSession_id: 019be154-1c16-71c2-8759-c3314ed74fa9\r\nContent-Length: %d\r\n\r\n%s", len(reqBody), reqBody)
	if _, err := inspector.Inspect(DirectionClientToServer, []byte(req), "chatgpt.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}

	sub := eventBus.SubscribeWithName("test")
	defer eventBus.Unsubscribe(sub)

	chunk1 := sseResponseHeaders +
		"event: response.reasoning_summary_text.delta\n" +
		"data: {\"type\":\"response.reasoning_summary_text.delta\",\"output_index\":0,\"delta\":\"Checking weather.\"}\n\n" +
		"event: response.output_item.added\n" +
		"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_w1\",\"name\":\"get_weather\",\"arguments\":\"\"}}\n\n" +
		"event: response.function_call_arguments.delta\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{\\\"city\\\":\"}\n\n"
	chunk2 := "event: response.function_call_arguments.delta\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"\\\"SF\\\"}\"}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"output_index\":2,\"delta\":\"It's sunny.\"}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":36,\"output_tokens\":8,\"total_tokens\":44}}}\n\n"

	for i, chunk := range []string{chunk1, chunk2} {
		if _, err := inspector.Inspect(DirectionServerToClient, []byte(chunk), "chatgpt.com", connID, requestID); err != nil {
			t.Fatalf("chunk %d inspect failed: %v", i, err)
		}
	}

	_, messages := decodeLLMEvents(t, sub)
	if len(messages) == 0 {
		t.Fatal("no assistant llm_message event published")
	}
	finalMsg := messages[len(messages)-1]
	const wantConv = "openai-019be154-1c16-71c2-8759-c3314ed74fa9"
	if finalMsg.ConversationID != wantConv {
		t.Errorf("ConversationID = %q, want %q", finalMsg.ConversationID, wantConv)
	}
	if finalMsg.TotalTokens != 44 {
		t.Errorf("TotalTokens = %d, want 44", finalMsg.TotalTokens)
	}
	if len(finalMsg.Message.Content) != 1 || finalMsg.Message.Content[0] != "It's sunny." {
		t.Errorf("Content = %#v, want It's sunny.", finalMsg.Message.Content)
	}
	if finalMsg.Message.Thinking != "Checking weather." {
		t.Errorf("Thinking = %q, want Checking weather.", finalMsg.Message.Thinking)
	}
	if len(finalMsg.Message.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %#v, want 1 call", finalMsg.Message.ToolCalls)
	}
	call := finalMsg.Message.ToolCalls[0]
	if call.ID != "call_w1" || call.Function.Name != "get_weather" || call.Function.Arguments != `{"city":"SF"}` {
		t.Errorf("tool call = %+v, want call_w1 get_weather {\"city\":\"SF\"}", call)
	}

	assertLLMStateCleared(t, inspector, requestID)
}

func TestLLMInspector_AntigravitySkipsNoiseRequests(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "") // real HTTPProcessor

	sub := eventBus.Subscribe()
	defer eventBus.Unsubscribe(sub)

	// Title generation (requestType checkpoint) on the same endpoint as chat.
	const connID = "conn-agy"
	requestID := connID + "-1"
	reqBody := `{"project":"aicode-consumers","requestType":"checkpoint","model":"gemini-4-flash-lite","request":{"contents":[{"role":"user","parts":[{"text":"Fix bug"}]}]}}`
	req := fmt.Sprintf("POST /v1internal:streamGenerateContent?alt=sse HTTP/1.1\r\nHost: daily-cloudcode-pa.googleapis.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(reqBody), reqBody)
	if _, err := inspector.Inspect(DirectionClientToServer, []byte(req), "daily-cloudcode-pa.googleapis.com", connID, requestID); err != nil {
		t.Fatalf("request inspect failed: %v", err)
	}
	if _, ok := inspector.ignoredRequests.Load(requestID); !ok {
		t.Fatal("expected checkpoint request to be marked ignored")
	}
	if _, ok := inspector.conversationIDs.Load(requestID); ok {
		t.Error("ignored request must not cache a conversation ID")
	}

	stream := sseResponseHeaders +
		"data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Fix bug\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2,\"totalTokenCount\":12}}}\n\n"
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(stream), "daily-cloudcode-pa.googleapis.com", connID, requestID); err != nil {
		t.Fatalf("stream inspect failed: %v", err)
	}

	// Tab completion with a plain JSON response must be dropped as well.
	const connID2 = "conn-agy2"
	requestID2 := connID2 + "-1"
	reqBody2 := `{"project":"aicode-consumers","requestType":"tab","model":"tab_flash_lite_preview","request":{"contents":[{"role":"user","parts":[{"text":"func main() {"}]}]}}`
	req2 := fmt.Sprintf("POST /v1internal:streamGenerateContent HTTP/1.1\r\nHost: daily-cloudcode-pa.googleapis.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(reqBody2), reqBody2)
	if _, err := inspector.Inspect(DirectionClientToServer, []byte(req2), "daily-cloudcode-pa.googleapis.com", connID2, requestID2); err != nil {
		t.Fatalf("request2 inspect failed: %v", err)
	}
	resp2Body := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"}"}]},"finishReason":"STOP"}]}}`
	resp2 := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(resp2Body), resp2Body)
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(resp2), "daily-cloudcode-pa.googleapis.com", connID2, requestID2); err != nil {
		t.Fatalf("response2 inspect failed: %v", err)
	}
	assertLLMStateCleared(t, inspector, requestID2)

	if got := countLLMEvents(t, sub); got != 0 {
		t.Fatalf("published %d LLM events for ignored requests, want 0", got)
	}

	// The ignored SSE stream keeps its marker until the connection closes.
	inspector.OnConnectionClosed(connID)
	assertLLMStateCleared(t, inspector, requestID)
}

func TestLLMInspector_PropagatesRequestID(t *testing.T) {
	logger := slog.Default()
	eventBus := NewEventBus(logger, 50)
	inspector := NewLLMInspector(logger, eventBus, "")

	sub := eventBus.Subscribe()
	defer eventBus.Unsubscribe(sub)

	drainMsgRequestIDs := func() []string {
		var ids []string
		for {
			select {
			case pe := <-sub.Channel:
				if pe.Err != nil {
					t.Fatalf("serialization error: %v", pe.Err)
				}
				var event TrafficEvent
				if err := json.Unmarshal(pe.Data, &event); err != nil {
					t.Fatalf("bad payload: %v", err)
				}
				if event.Direction != "llm_message" {
					continue
				}
				extraBytes, err := json.Marshal(event.Extra)
				if err != nil {
					t.Fatalf("marshal extra: %v", err)
				}
				var msgEvent llm.LLMMessageEvent
				if err := json.Unmarshal(extraBytes, &msgEvent); err != nil {
					t.Fatalf("unmarshal LLMMessageEvent: %v", err)
				}
				ids = append(ids, msgEvent.RequestID)
			default:
				return ids
			}
		}
	}

	assertAllEqual := func(label string, got []string, want string) {
		t.Helper()
		if len(got) == 0 {
			t.Fatalf("%s: expected at least 1 llm_message event", label)
		}
		for i, id := range got {
			if id != want {
				t.Errorf("%s: message[%d].RequestID = %q, want %q", label, i, id, want)
			}
		}
	}

	// 1. Streaming Anthropic request + response
	const streamReqID = "conn-rid-1"
	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", "conn-rid", streamReqID); err != nil {
		t.Fatalf("stream request failed: %v", err)
	}
	streamResp := sseResponseHeaders +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(streamResp), "api.anthropic.com", "conn-rid", streamReqID); err != nil {
		t.Fatalf("stream response failed: %v", err)
	}
	assertAllEqual("stream", drainMsgRequestIDs(), streamReqID)

	// 2. Non-streaming OpenAI request + response
	const nonStreamReqID = "conn-rid2-1"
	openaiBody := `{"model":"gpt-4o","messages":[{"role":"user","content":"ping"}]}`
	openaiReq := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(openaiBody), openaiBody)
	if _, err := inspector.Inspect(DirectionClientToServer, []byte(openaiReq), "api.openai.com", "conn-rid2", nonStreamReqID); err != nil {
		t.Fatalf("non-stream request failed: %v", err)
	}
	openaiRespBody := `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
	openaiResp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(openaiRespBody), openaiRespBody)
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(openaiResp), "api.openai.com", "conn-rid2", nonStreamReqID); err != nil {
		t.Fatalf("non-stream response failed: %v", err)
	}
	assertAllEqual("non-stream", drainMsgRequestIDs(), nonStreamReqID)

	// 3. API error response
	const errReqID = "conn-rid3-1"
	if _, err := inspector.Inspect(DirectionClientToServer, newAnthropicRequest(anthropicTestBody), "api.anthropic.com", "conn-rid3", errReqID); err != nil {
		t.Fatalf("error request failed: %v", err)
	}
	errBody := `{"type":"error","error":{"type":"rate_limit_error","message":"too many requests"}}`
	errResp := fmt.Sprintf("HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(errBody), errBody)
	if _, err := inspector.Inspect(DirectionServerToClient, []byte(errResp), "api.anthropic.com", "conn-rid3", errReqID); err != nil {
		t.Fatalf("error response failed: %v", err)
	}
	assertAllEqual("error", drainMsgRequestIDs(), errReqID)
}

func countLLMEvents(t *testing.T, sub *Subscriber) int {
	t.Helper()
	count := 0
	for {
		select {
		case pe := <-sub.Channel:
			if pe.Err != nil {
				t.Fatalf("serialization error: %v", pe.Err)
			}
			var event TrafficEvent
			if err := json.Unmarshal(pe.Data, &event); err != nil {
				t.Fatalf("bad payload: %v", err)
			}
			switch event.Direction {
			case "llm_token", "llm_message", "llm_error", "conversation":
				count++
			}
		default:
			return count
		}
	}
}
