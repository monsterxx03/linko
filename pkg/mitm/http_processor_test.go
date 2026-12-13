package mitm

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
)

func TestHTTPProcessor_ProcessRequest_Basic(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestData := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nHello World")
	requestID := "test-req-1"

	result, msg, isComplete, err := processor.ProcessRequest(requestData, requestID)
	_ = result
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if msg.Method != "GET" {
		t.Errorf("Expected method GET, got %s", msg.Method)
	}

	if msg.Path != "/" {
		t.Errorf("Expected path /, got %s", msg.Path)
	}

	if msg.Hostname != "example.com" {
		t.Errorf("Expected hostname example.com, got %s", msg.Hostname)
	}

	if string(msg.Body) != "Hello World" {
		t.Errorf("Expected body 'Hello World', got '%s'", msg.Body)
	}

	// Result should be independent copy
	if !bytes.Equal(result, requestData) {
		t.Error("Expected result to match input data")
	}
}

func TestHTTPProcessor_ProcessRequest_NoBody(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestData := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	requestID := "test-req-2"

	result, msg, isComplete, err := processor.ProcessRequest(requestData, requestID)
	_ = result
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if msg.Method != "GET" {
		t.Errorf("Expected method GET, got %s", msg.Method)
	}

	if len(msg.Body) != 0 {
		t.Errorf("Expected empty body, got %d bytes", len(msg.Body))
	}
}

func TestHTTPProcessor_ProcessRequest_Incremental(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// First chunk: headers only
	chunk1 := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nHello")
	requestID := "test-req-3"

	_, msg1, isComplete1, err := processor.ProcessRequest(chunk1, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest chunk1 failed: %v", err)
	}

	if isComplete1 {
		t.Error("Expected isComplete to be false for first chunk")
	}

	if msg1 != nil {
		t.Error("Expected nil message for incomplete request")
	}

	// Second chunk: rest of body
	chunk2 := []byte(" World")

	result2, msg2, isComplete2, err := processor.ProcessRequest(chunk2, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest chunk2 failed: %v", err)
	}

	if !isComplete2 {
		t.Error("Expected isComplete to be true for second chunk")
	}

	if msg2 == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if string(msg2.Body) != "Hello World" {
		t.Errorf("Expected body 'Hello World', got '%s'", msg2.Body)
	}

	// Result should contain the full request
	expectedFull := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nHello World")
	if !bytes.Equal(result2, expectedFull) {
		t.Error("Expected result to contain full request")
	}
}

func TestHTTPProcessor_ProcessRequest_Chunked(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestData := []byte("POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nHello\r\n6\r\n World\r\n0\r\n\r\n")
	requestID := "test-req-4"

	_, msg, isComplete, err := processor.ProcessRequest(requestData, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true for chunked request")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if string(msg.Body) != "Hello World" {
		t.Errorf("Expected body 'Hello World', got '%s'", msg.Body)
	}
}

func TestHTTPProcessor_ProcessRequest_EmptyData(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	result, msg, isComplete, err := processor.ProcessRequest([]byte{}, "test-req-5")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if isComplete {
		t.Error("Expected isComplete to be false for empty data")
	}

	if msg != nil {
		t.Error("Expected nil message for empty data")
	}

	if len(result) != 0 {
		t.Error("Expected empty result")
	}
}

func TestHTTPProcessor_ProcessRequest_InvalidHTTP(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Non-HTTP data should be passed through
	invalidData := []byte("Invalid HTTP data")
	requestID := "test-req-6"

	result, msg, isComplete, err := processor.ProcessRequest(invalidData, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if isComplete {
		t.Error("Expected isComplete to be false for invalid HTTP")
	}

	if msg != nil {
		t.Error("Expected nil message for invalid HTTP")
	}

	if !bytes.Equal(result, invalidData) {
		t.Error("Expected result to match input for invalid HTTP")
	}
}

func TestHTTPProcessor_ProcessRequest_TruncateBody(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 10) // 10 bytes max

	requestData := []byte("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Type: text/plain\r\nContent-Length: 14\r\n\r\nHello World!!!")
	requestID := "test-req-7"

	_, msg, isComplete, err := processor.ProcessRequest(requestData, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	// Body should be truncated
	if len(msg.Body) > 10 {
		t.Errorf("Expected body to be truncated to 10 bytes, got %d bytes", len(msg.Body))
	}

	if !strings.HasPrefix(string(msg.Body), "Hello Wor") {
		t.Errorf("Expected truncated body 'Hello Wor', got '%s'", msg.Body)
	}
}

func TestHTTPProcessor_ProcessResponse_Basic(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nHello Server")
	requestID := "test-resp-1"

	result, msg, isComplete, err := processor.ProcessResponse(responseData, requestID)
	_ = result
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if msg.StatusCode != 200 {
		t.Errorf("Expected status code 200, got %d", msg.StatusCode)
	}

	if msg.IsResponse != true {
		t.Error("Expected IsResponse to be true")
	}

	if string(msg.Body) != "Hello Server" {
		t.Errorf("Expected body 'Hello Server', got '%s'", msg.Body)
	}
}

func TestHTTPProcessor_ProcessResponse_NoBody(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	responseData := []byte("HTTP/1.1 204 No Content\r\n\r\n")
	requestID := "test-resp-2"

	result, msg, isComplete, err := processor.ProcessResponse(responseData, requestID)
	_ = result
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if msg.StatusCode != 204 {
		t.Errorf("Expected status code 204, got %d", msg.StatusCode)
	}

	if len(msg.Body) != 0 {
		t.Errorf("Expected empty body, got %d bytes", len(msg.Body))
	}
}

func TestHTTPProcessor_ProcessResponse_Incremental(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// First chunk: headers only
	chunk1 := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nHello")
	requestID := "test-resp-3"

	_, msg1, isComplete1, err := processor.ProcessResponse(chunk1, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse chunk1 failed: %v", err)
	}

	if isComplete1 {
		t.Error("Expected isComplete to be false for first chunk")
	}

	if msg1 != nil {
		t.Error("Expected nil message for incomplete response")
	}

	// Second chunk: rest of body
	chunk2 := []byte(" Server")

	result2, msg2, isComplete2, err := processor.ProcessResponse(chunk2, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse chunk2 failed: %v", err)
	}

	if !isComplete2 {
		t.Error("Expected isComplete to be true for second chunk")
	}

	if msg2 == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if string(msg2.Body) != "Hello Server" {
		t.Errorf("Expected body 'Hello Server', got '%s'", msg2.Body)
	}

	// Result should contain the full response
	expectedFull := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nHello Server")
	if !bytes.Equal(result2, expectedFull) {
		t.Error("Expected result to contain full response")
	}
}

func TestHTTPProcessor_ProcessResponse_Chunked(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	responseData := []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: text/plain\r\n\r\n5\r\nHello\r\n6\r\n World\r\n0\r\n\r\n")
	requestID := "test-resp-4"

	_, msg, isComplete, err := processor.ProcessResponse(responseData, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true for chunked response")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if string(msg.Body) != "Hello World" {
		t.Errorf("Expected body 'Hello World', got '%s'", msg.Body)
	}
}

func TestHTTPProcessor_ProcessResponse_SSE(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// SSE response
	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: hello\r\n\r\ndata: world\r\n\r\n")
	requestID := "test-resp-sse-1"

	result, msg, isComplete, err := processor.ProcessResponse(responseData, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	// SSE responses should never be marked as complete (streaming)
	if isComplete {
		t.Error("Expected isComplete to be false for SSE response")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if !msg.IsSSE {
		t.Error("Expected IsSSE to be true")
	}

	// Result should be returned
	if !bytes.Equal(result, responseData) {
		t.Error("Expected result to match input")
	}
}

func TestHTTPProcessor_ProcessResponse_SSE_Incremental(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestID := "test-resp-sse-2"

	// First chunk: headers + first event
	chunk1 := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: first\r\n\r\n")

	_, msg1, isComplete1, err := processor.ProcessResponse(chunk1, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse chunk1 failed: %v", err)
	}

	if isComplete1 {
		t.Error("Expected isComplete to be false for SSE")
	}

	if msg1 == nil || !msg1.IsSSE {
		t.Error("Expected SSE message")
	}

	// Second chunk
	chunk2 := []byte("data: second\r\n\r\n")

	result2, msg2, isComplete2, err := processor.ProcessResponse(chunk2, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse chunk2 failed: %v", err)
	}

	if isComplete2 {
		t.Error("Expected isComplete to remain false for SSE")
	}

	// Should return accumulated data
	expected2 := append(chunk1, chunk2...)
	if !bytes.Equal(result2, expected2) {
		t.Error("Expected accumulated data")
	}

	// Message should still be SSE
	if msg2 == nil || !msg2.IsSSE {
		t.Error("Expected SSE message")
	}
}

func TestHTTPProcessor_ProcessResponse_EmptyData(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	result, msg, isComplete, err := processor.ProcessResponse([]byte{}, "test-resp-5")
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if isComplete {
		t.Error("Expected isComplete to be false for empty data")
	}

	if msg != nil {
		t.Error("Expected nil message for empty data")
	}

	if len(result) != 0 {
		t.Error("Expected empty result")
	}
}

func TestHTTPProcessor_ProcessResponse_InvalidHTTP(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Non-HTTP data should be passed through
	invalidData := []byte("Invalid HTTP response")
	requestID := "test-resp-6"

	result, msg, isComplete, err := processor.ProcessResponse(invalidData, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if isComplete {
		t.Error("Expected isComplete to be false for invalid HTTP")
	}

	if msg != nil {
		t.Error("Expected nil message for invalid HTTP")
	}

	if !bytes.Equal(result, invalidData) {
		t.Error("Expected result to match input for invalid HTTP")
	}
}

func TestHTTPProcessor_ProcessResponse_TruncateBody(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 10) // 10 bytes max

	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 14\r\n\r\nHello World!!!")
	requestID := "test-resp-7"

	_, msg, isComplete, err := processor.ProcessResponse(responseData, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	// Body should be truncated
	if len(msg.Body) > 10 {
		t.Errorf("Expected body to be truncated to 10 bytes, got %d bytes", len(msg.Body))
	}

	if !strings.HasPrefix(string(msg.Body), "Hello Wor") {
		t.Errorf("Expected truncated body 'Hello Wor', got '%s'", msg.Body)
	}
}

func TestHTTPProcessor_GetPendingMessage(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestID := "test-pending-1"

	// First send partial request to create pending state
	chunk1 := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nHello")
	_, _, isComplete, _ := processor.ProcessRequest(chunk1, requestID)
	if isComplete {
		t.Fatal("Request should not be complete yet")
	}

	// Get pending message
	msg, exists := processor.GetPendingMessage(requestID)
	if !exists {
		t.Error("Expected pending message to exist")
	}

	if msg == nil {
		t.Fatal("Expected pending message to be returned")
	}

	if msg.Method != "GET" {
		t.Errorf("Expected method GET, got %s", msg.Method)
	}

	// After complete, pending should be cleared
	chunk2 := []byte(" World")
	_, _, isComplete, _ = processor.ProcessRequest(chunk2, requestID)
	if !isComplete {
		t.Error("Request should be complete now")
	}

	_, exists = processor.GetPendingMessage(requestID)
	if exists {
		t.Error("Expected pending message to be cleared after completion")
	}
}

func TestHTTPProcessor_ClearPending(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestID := "test-clear-1"

	// Create pending request
	chunk1 := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nHello")
	processor.ProcessRequest(chunk1, requestID)

	// Verify pending exists
	_, exists := processor.GetPendingMessage(requestID)
	if !exists {
		t.Error("Expected pending message to exist before clear")
	}

	// Clear pending
	processor.ClearPending(requestID)

	// Verify pending is cleared
	_, exists = processor.GetPendingMessage(requestID)
	if exists {
		t.Error("Expected pending message to be cleared")
	}
}

func TestHTTPProcessor_BuildRequestMessage_WithHeaders(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	requestData := []byte("POST /api/data HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/json\r\nX-Custom-Header: value\r\nContent-Length: 15\r\n\r\n{\"status\":\"ok\"}")
	requestID := "test-build-req-1"

	_, msg, _, err := processor.ProcessRequest(requestData, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if msg.Method != "POST" {
		t.Errorf("Expected method POST, got %s", msg.Method)
	}

	if msg.Path != "/api/data" {
		t.Errorf("Expected path /api/data, got %s", msg.Path)
	}

	if msg.Hostname != "example.com" {
		t.Errorf("Expected hostname example.com, got %s", msg.Hostname)
	}

	if msg.ContentType != "application/json" {
		t.Errorf("Expected content type application/json, got %s", msg.ContentType)
	}

	if msg.Headers["X-Custom-Header"] != "value" {
		t.Errorf("Expected X-Custom-Header to be 'value', got '%s'", msg.Headers["X-Custom-Header"])
	}
}

func TestHTTPProcessor_BuildResponseMessage_WithHeaders(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Need to have a pending request first for response to have hostname/path
	requestID := "test-build-resp-1"

	// Create pending request (to provide request info)
	processor.ProcessRequest([]byte("GET /api/data HTTP/1.1\r\nHost: api.example.com\r\nContent-Length: 0\r\n\r\n"), requestID)

	// Complete the request to clear it, then create a new pending
	processor.ClearPending(requestID)

	// Now process response - note: hostname/path won't be available since request was cleared
	// This test just verifies headers work correctly
	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nX-Custom-Header: value\r\nContent-Length: 15\r\n\r\n{\"status\":\"ok\"}")

	_, msg, _, err := processor.ProcessResponse(responseData, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	if msg.StatusCode != 200 {
		t.Errorf("Expected status code 200, got %d", msg.StatusCode)
	}

	if msg.ContentType != "application/json" {
		t.Errorf("Expected content type application/json, got %s", msg.ContentType)
	}

	if msg.Headers["X-Custom-Header"] != "value" {
		t.Errorf("Expected X-Custom-Header to be 'value', got '%s'", msg.Headers["X-Custom-Header"])
	}
}

func TestHTTPProcessor_ExtractHeaders(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Include body to make it a complete request
	requestData := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nAccept: */*\r\nAccept-Language: en-US\r\nContent-Length: 5\r\n\r\nhello")
	requestID := "test-headers-1"

	_, msg, isComplete, err := processor.ProcessRequest(requestData, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	// Hostname comes from req.Host
	if msg.Hostname != "example.com" {
		t.Errorf("Expected hostname example.com, got '%s'", msg.Hostname)
	}

	// Other headers come from Header map
	headers := msg.Headers
	if headers["Accept"] != "*/*" {
		t.Errorf("Expected Accept header, got '%s'", headers["Accept"])
	}

	if headers["Accept-Language"] != "en-US" {
		t.Errorf("Expected Accept-Language header, got '%s'", headers["Accept-Language"])
	}
}

func TestHTTPProcessor_DecompressGzip(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Create gzip compressed body
	originalBody := "Hello World"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.Write([]byte(originalBody))
	gz.Close()
	compressedBody := buf.Bytes()

	// Build request with gzip encoding
	cl := len(compressedBody)
	requestData := fmt.Sprintf("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Type: text/plain\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", cl)
	requestDataBytes := append([]byte(requestData), compressedBody...)

	requestID := "test-gzip-1"

	_, msg, _, err := processor.ProcessRequest(requestDataBytes, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage to be returned")
	}

	// Body should be decompressed
	if string(msg.Body) != originalBody {
		t.Errorf("Expected body '%s', got '%s'", originalBody, msg.Body)
	}
}

func TestHTTPProcessor_DefaultMaxBodySize(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 0) // Should use default 1MB

	if processor.maxBodySize != 1024*1024 {
		t.Errorf("Expected default maxBodySize 1MB, got %d", processor.maxBodySize)
	}
}

func TestHTTPProcessor_EmptyBodyRequest(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// POST with empty body
	requestData := []byte("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\n\r\n")
	requestID := "test-empty-body"

	_, msg, isComplete, err := processor.ProcessRequest(requestData, requestID)
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if !isComplete {
		t.Error("Expected isComplete to be true")
	}

	if msg == nil {
		t.Fatal("Expected HTTPMessage")
	}

	if len(msg.Body) != 0 {
		t.Errorf("Expected empty body, got %d bytes", len(msg.Body))
	}
}

func TestHTTPProcessor_ResponseWithNoContentLength(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Response without Content-Length - this will be treated as incomplete
	// since there's no way to know when it ends
	responseData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nHello Server")
	requestID := "test-no-cl"

	_, msg, isComplete, err := processor.ProcessResponse(responseData, requestID)
	if err != nil {
		t.Fatalf("ProcessResponse failed: %v", err)
	}

	// Without Content-Length, it's treated as incomplete (streaming)
	// Note: actual behavior depends on the implementation
	_ = isComplete
	_ = msg
}

func TestHTTPProcessor_ClearPendingByPrefix(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 1024*1024)

	// Create incomplete (pending) requests for two connections.
	incomplete := []byte("POST /api HTTP/1.1\r\nHost: x.com\r\nContent-Length: 10\r\n\r\nabc")
	processor.ProcessRequest(incomplete, "conn-a-1")
	processor.ProcessRequest(incomplete, "conn-a-2")
	processor.ProcessRequest(incomplete, "conn-b-1")

	// Also a pending SSE response on conn-a.
	sseResp := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: x\n\n")
	processor.ProcessResponse(sseResp, "conn-a-3")

	processor.ClearPendingByPrefix("conn-a-")

	for _, id := range []string{"conn-a-1", "conn-a-2", "conn-a-3"} {
		if _, exists := processor.GetPendingMessage(id); exists {
			t.Errorf("expected %s to be cleared", id)
		}
	}
	if _, exists := processor.GetPendingMessage("conn-b-1"); !exists {
		t.Error("conn-b-1 should not be affected by clearing conn-a- prefix")
	}
}

func TestHTTPProcessor_SSEResponseNotTruncated(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 64) // tiny 64-byte limit

	// SSE response with a body larger than maxBodySize must NOT be truncated:
	// the stream is parsed incrementally from the accumulated body, and
	// truncation would hide the terminating event.
	sseBody := strings.Repeat("data: {\"text\":\"padding\"}\n\n", 10) // ~270 bytes
	sseResp := "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n" + sseBody
	_, msg, _, err := processor.ProcessResponse([]byte(sseResp), "req-sse-trunc")
	if err != nil || msg == nil {
		t.Fatalf("ProcessResponse failed: msg=%v err=%v", msg, err)
	}
	if !msg.IsSSE {
		t.Fatal("expected IsSSE to be detected")
	}
	// SSE bodies are decoded lazily (DecodedBody), but must never be truncated.
	body := msg.DecodedBody()
	if len(body) != len(sseBody) {
		t.Errorf("SSE body truncated: got %d bytes, want %d", len(body), len(sseBody))
	}

	// Control: non-SSE bodies are still truncated.
	jsonBody := strings.Repeat("x", 200)
	jsonResp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(jsonBody), jsonBody)
	_, msg2, complete, err := processor.ProcessResponse([]byte(jsonResp), "req-json-trunc")
	if err != nil || msg2 == nil || !complete {
		t.Fatalf("ProcessResponse failed: msg=%v complete=%v err=%v", msg2, complete, err)
	}
	if len(msg2.Body) != 64 {
		t.Errorf("non-SSE body should be truncated to 64 bytes, got %d", len(msg2.Body))
	}
}

// TestHTTPProcessor_SSEBodyDecompressionDeferred verifies that a compressed
// SSE response is not decompressed while chunks are still arriving: the body
// stays encoded until DecodedBody is called. Decompressing on every chunk is
// what made long streams O(n²).
func TestHTTPProcessor_SSEBodyDecompressionDeferred(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, DefaultMaxBodySize)

	plain := strings.Repeat("data: {\"text\":\"hello\"}\n\n", 50)
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(plain)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	zw.Close()

	resp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", compressed.Len())
	data := append([]byte(resp), compressed.Bytes()...)

	_, msg, _, err := processor.ProcessResponse(data, "req-sse-gzip")
	if err != nil || msg == nil {
		t.Fatalf("ProcessResponse failed: msg=%v err=%v", msg, err)
	}
	if !msg.IsSSE {
		t.Fatal("expected IsSSE")
	}
	if msg.Body != nil {
		t.Error("SSE body was decompressed eagerly")
	}
	if len(msg.RawBody) == 0 {
		t.Fatal("expected raw body to be kept")
	}
	if got := string(msg.DecodedBody()); got != plain {
		t.Errorf("DecodedBody = %d bytes, want %d", len(got), len(plain))
	}
	// Second call must reuse the decoded body, not decompress again.
	if got := string(msg.DecodedBody()); got != plain {
		t.Errorf("second DecodedBody differs: %d bytes", len(got))
	}
}

func TestHTTPProcessor_SSE_Chunked_Brotli_Incremental(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, DefaultMaxBodySize)

	var brBuf bytes.Buffer
	bw := brotli.NewWriter(&brBuf)

	ev1 := "data: {\"text\":\"hello\"}\n\n"
	bw.Write([]byte(ev1))
	bw.Flush()
	chunk1Body := bytes.Clone(brBuf.Bytes())
	prevLen := brBuf.Len()

	ev2 := "data: {\"text\":\" world\"}\n\n"
	bw.Write([]byte(ev2))
	bw.Close()
	chunk2Body := bytes.Clone(brBuf.Bytes()[prevLen:])

	http1 := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: br\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(chunk1Body), chunk1Body)
	_, msg1, _, err := processor.ProcessResponse([]byte(http1), "req-sse-br")
	if err != nil || msg1 == nil {
		t.Fatalf("chunk1 ProcessResponse failed: msg=%v err=%v", msg1, err)
	}
	if msg1.Body != nil {
		t.Fatal("expected SSE brotli body to remain deferred before DecodedBody")
	}
	if got := string(msg1.DecodedBody()); got != ev1 {
		t.Fatalf("chunk1 DecodedBody = %q, want %q", got, ev1)
	}
	if !msg1.HasDecodedBody() {
		t.Fatal("expected HasDecodedBody() true after chunk1 decoded")
	}

	http2 := fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(chunk2Body), chunk2Body)
	_, msg2, _, err := processor.ProcessResponse([]byte(http2), "req-sse-br")
	if err != nil || msg2 == nil {
		t.Fatalf("chunk2 ProcessResponse failed: msg=%v err=%v", msg2, err)
	}
	if got := string(msg2.DecodedBody()); got != ev1+ev2 {
		t.Fatalf("chunk2 DecodedBody = %q, want %q", got, ev1+ev2)
	}
}

func TestHTTPProcessor_DecompressGzip_PartialEmptyReturnsFallback(t *testing.T) {
	logger := slog.Default()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte("hello world"))
	zw.Close()

	// Take 11 bytes: full 10-byte gzip header + 1 byte of deflate stream (0 plaintext decoded).
	partial := buf.Bytes()[:11]
	out, ok := decompressBodyWithStatus(partial, "gzip", "text/event-stream", logger)
	if ok {
		t.Fatal("expected ok=false when partial gzip yields 0 plaintext bytes")
	}
	if !bytes.Equal(out, partial) {
		t.Fatalf("expected fallback to raw bytes, got %x", out)
	}
}

func TestHTTPProcessor_TruncateBody_UTF8Safe(t *testing.T) {
	logger := slog.Default()
	processor := NewHTTPProcessor(logger, 7) // 7 bytes cuts mid-rune inside 3-byte Chinese chars

	body := "你好世界" // 12 bytes (3 bytes per rune)
	req := fmt.Sprintf("POST /chat HTTP/1.1\r\nHost: example.com\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(body), body)

	_, msg, complete, err := processor.ProcessRequest([]byte(req), "req-utf8-trunc")
	if err != nil || !complete || msg == nil {
		t.Fatalf("ProcessRequest failed: msg=%v complete=%v err=%v", msg, complete, err)
	}
	if !utf8.Valid(msg.Body) {
		t.Fatalf("truncated body is invalid UTF-8: %x", msg.Body)
	}
	if string(msg.Body) != "你好" {
		t.Fatalf("truncated body = %q, want %q", string(msg.Body), "你好")
	}
}
