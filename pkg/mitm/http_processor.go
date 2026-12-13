package mitm

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

type pendingHTTPRequest struct {
	data          []byte
	headers       []byte
	contentLength int64
	isWebSocket   bool
}

type pendingHTTPResponse struct {
	data          []byte
	headers       []byte
	contentLength int64
	isSSE         bool
	sseState      *pendingSSEState
}

// HTTPProcessorInterface defines the interface for HTTP message processing
type HTTPProcessorInterface interface {
	ProcessRequest(inputData []byte, requestID string) ([]byte, *HTTPMessage, bool, error)
	ProcessResponse(inputData []byte, requestID string) ([]byte, *HTTPMessage, bool, error)
	ClearPending(requestID string)
	ClearPendingByPrefix(prefix string)
	GetPendingMessage(requestID string) (*HTTPMessage, bool)
}

// HTTPProcessor provides common HTTP protocol parsing capabilities
type HTTPProcessor struct {
	logger       *slog.Logger
	pendingReqs  sync.Map // requestID -> *pendingHTTPRequest
	pendingResps sync.Map // requestID -> *pendingHTTPResponse
	maxBodySize  int64
}

// HTTPMessage represents a complete HTTP message
type HTTPMessage struct {
	Hostname    string
	Path        string
	Method      string
	Headers     map[string]string
	Body        []byte
	ContentType string
	IsResponse  bool
	StatusCode  int
	IsSSE       bool

	// RawBody holds the body as received (still compressed) for streamed
	// responses, whose decompression is deferred until the body is actually
	// needed. Nil for non-SSE messages, where Body is already decoded.
	RawBody         []byte
	ContentEncoding string

	decodeMu         sync.Mutex
	bodyDecoded      bool
	bodyDecompressed bool
	decodeLogger     *slog.Logger
	sseState         *pendingSSEState
}

// DecodedBody returns the message body, decompressing it on first use when
// decompression was deferred (SSE responses). For non-SSE messages it is
// simply Body.
//
// Streamed responses are rebuilt on every chunk, and decompressing the whole
// accumulated body each time is O(n²) over the life of the stream. Deferring
// it lets callers that only need the body when they publish a throttled
// snapshot pay for decompression once per snapshot instead of once per chunk.
func (m *HTTPMessage) DecodedBody() []byte {
	if m.RawBody == nil {
		return m.Body
	}

	m.decodeMu.Lock()
	defer m.decodeMu.Unlock()

	if !m.bodyDecoded {
		if m.sseState != nil {
			m.Body, m.bodyDecompressed = m.sseState.decodeUpTo(m.RawBody, m.ContentEncoding, m.ContentType, m.decodeLogger)
		} else {
			m.Body, m.bodyDecompressed = decompressBodyWithStatus(m.RawBody, m.ContentEncoding, m.ContentType, m.decodeLogger)
		}
		m.bodyDecoded = true
	}
	return m.Body
}

// HasDecodedBody reports whether the body returned by DecodedBody is plaintext
// rather than raw compressed bytes falling back while a stream is incomplete.
func (m *HTTPMessage) HasDecodedBody() bool {
	if m.ContentEncoding == "" {
		return true
	}
	if m.RawBody == nil {
		return true
	}
	m.decodeMu.Lock()
	defer m.decodeMu.Unlock()
	return m.bodyDecompressed
}

// NewHTTPProcessor creates a new HTTPProcessor
func NewHTTPProcessor(logger *slog.Logger, maxBodySize int64) *HTTPProcessor {
	if maxBodySize == 0 {
		maxBodySize = 1024 * 1024 // 1MB default
	}
	return &HTTPProcessor{
		logger:      logger,
		maxBodySize: maxBodySize,
	}
}

// ProcessRequest processes incoming request data incrementally
// Returns: (completeMessage, isComplete, error)
func (p *HTTPProcessor) ProcessRequest(inputData []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
	if len(inputData) == 0 {
		return inputData, nil, false, nil
	}

	pending := p.loadOrCreatePendingRequest(requestID)

	// If we already have headers, just append the data
	// Otherwise, check if this is the start of a new request
	if pending.headers == nil && !isHTTPPrefix(inputData) {
		p.logger.Warn("not http request", "msg", string(inputData), "request_id", requestID)
		return inputData, nil, false, nil
	}

	pending.data = append(pending.data, inputData...)

	if pending.headers == nil {
		idx := bytes.Index(pending.data, []byte("\r\n\r\n"))
		if idx < 0 {
			p.logger.Warn("no http header found", "msg", pending.data)
			return inputData, nil, false, nil
		}
		pending.headers = make([]byte, idx+4)
		copy(pending.headers, pending.data[:idx+4])
		pending.contentLength, pending.isWebSocket = parseRequestHeaderMeta(pending.headers)
		if pending.isWebSocket {
			p.logger.Warn("websocket request detected, not support", "request_id", requestID)
		}
	}

	headerLen := len(pending.headers)

	switch pending.contentLength {
	case 0:
		// No body - request is complete
		p.pendingReqs.Delete(requestID)
		msg := p.buildRequestMessage(pending.data)
		if msg == nil {
			return pending.data, nil, true, nil
		}
		return pending.data, msg, true, nil
	case -1:
		// Chunked transfer encoding
		bodyEndIdx := bytes.Index(pending.data, []byte("\r\n0\r\n\r\n"))
		if bodyEndIdx < 0 {
			p.logger.Warn("no body found in transfer encoding chunk")
			return inputData, nil, false, nil
		}
		p.pendingReqs.Delete(requestID)
		msg := p.buildRequestMessage(pending.data)
		if msg == nil {
			return pending.data, nil, true, nil
		}
		return pending.data, msg, true, nil
	default:
		needed := int(pending.contentLength) + headerLen
		if len(pending.data) < needed {
			// Data incomplete, keep pending and return false
			return inputData, nil, false, nil
		}
		p.pendingReqs.Delete(requestID)
		// Make a copy to ensure the returned data is independent
		fullData := make([]byte, needed)
		copy(fullData, pending.data[:needed])
		msg := p.buildRequestMessage(fullData)
		if msg == nil {
			return fullData, nil, true, nil
		}
		return fullData, msg, true, nil
	}
}

// ProcessResponse processes incoming response data incrementally
// Returns: (completeMessage, isComplete, error)
// For SSE responses, always returns accumulated data (for streaming inspection)
func (p *HTTPProcessor) ProcessResponse(inputData []byte, requestID string) ([]byte, *HTTPMessage, bool, error) {
	if len(inputData) == 0 {
		return inputData, nil, false, nil
	}

	pending := p.loadOrCreatePendingResponse(requestID)

	// If we already have headers, just append the data
	// Otherwise, check if this is the start of a new response
	if pending.headers == nil && !isHTTPResponsePrefix(inputData) {
		return inputData, nil, false, nil
	}

	pending.data = append(pending.data, inputData...)

	headersJustParsed := false
	if pending.headers == nil {
		idx := bytes.Index(pending.data, []byte("\r\n\r\n"))
		if idx < 0 {
			return inputData, nil, false, nil
		}
		headersJustParsed = true
		pending.headers = make([]byte, idx+4)
		copy(pending.headers, pending.data[:idx+4])
		var resp *http.Response
		pending.contentLength, pending.isSSE, resp = parseResponseHeaderMeta(pending.headers)
		if pending.isSSE && resp != nil {
			pending.sseState = newPendingSSEStateFromResp(resp, pending.data[len(pending.headers):])
			_ = resp.Body.Close()
		} else if resp != nil {
			_ = resp.Body.Close()
		}
	}

	// For SSE responses, unframe only newly arrived bytes incrementally and
	// return accumulated raw HTTP bytes for passthrough compatibility.
	if pending.isSSE {
		if pending.sseState == nil {
			return pending.data, nil, false, nil
		}
		if !headersJustParsed {
			pending.sseState.appendRawInput(inputData)
		}
		return pending.data, pending.sseState.snapshotMsg(p.logger), false, nil
	}

	headerLen := len(pending.headers)

	switch pending.contentLength {
	case 0:
		// No body - response is complete
		p.pendingResps.Delete(requestID)
		msg := p.buildResponseMessage(pending.data)
		if msg == nil {
			return pending.data, nil, true, nil
		}
		return pending.data, msg, true, nil
	case -1:
		// Chunked transfer encoding
		bodyEndIdx := bytes.Index(pending.data, []byte("\r\n0\r\n\r\n"))
		if bodyEndIdx < 0 {
			return inputData, nil, false, nil
		}
		p.pendingResps.Delete(requestID)
		msg := p.buildResponseMessage(pending.data)
		if msg == nil {
			return pending.data, nil, true, nil
		}
		return pending.data, msg, true, nil
	default:
		needed := int(pending.contentLength) + headerLen
		if len(pending.data) < needed {
			// Data incomplete, keep pending and return false
			return inputData, nil, false, nil
		}
		p.pendingResps.Delete(requestID)
		// Make a copy to ensure the returned data is independent
		fullData := make([]byte, needed)
		copy(fullData, pending.data[:needed])
		msg := p.buildResponseMessage(fullData)
		if msg == nil {
			return fullData, nil, true, nil
		}
		return fullData, msg, true, nil
	}
}

// GetPendingMessage gets a pending request/response by requestID
func (p *HTTPProcessor) GetPendingMessage(requestID string) (*HTTPMessage, bool) {
	if val, exists := p.pendingReqs.Load(requestID); exists {
		pending := val.(*pendingHTTPRequest)
		msg := p.buildRequestMessage(pending.data)
		return msg, true
	}
	if val, exists := p.pendingResps.Load(requestID); exists {
		pending := val.(*pendingHTTPResponse)
		if pending.isSSE && pending.sseState != nil {
			return pending.sseState.snapshotMsg(p.logger), true
		}
		msg := p.buildResponseMessage(pending.data)
		return msg, true
	}
	return nil, false
}

// ClearPending clears pending state for a requestID
func (p *HTTPProcessor) ClearPending(requestID string) {
	p.pendingReqs.Delete(requestID)
	p.pendingResps.Delete(requestID)
}

// ClearPendingByPrefix clears pending state for all requestIDs starting with
// prefix (e.g. "connectionID-"), used when a connection closes.
func (p *HTTPProcessor) ClearPendingByPrefix(prefix string) {
	deleteKeysByPrefix(&p.pendingReqs, prefix)
	deleteKeysByPrefix(&p.pendingResps, prefix)
}

// deleteKeysByPrefix deletes all string keys with the given prefix from m.
func deleteKeysByPrefix(m *sync.Map, prefix string) {
	m.Range(func(key, _ any) bool {
		if id, ok := key.(string); ok && strings.HasPrefix(id, prefix) {
			m.Delete(key)
		}
		return true
	})
}

func (p *HTTPProcessor) loadOrCreatePendingRequest(requestID string) *pendingHTTPRequest {
	if val, exists := p.pendingReqs.Load(requestID); exists {
		return val.(*pendingHTTPRequest)
	}
	pending := &pendingHTTPRequest{contentLength: -2}
	p.pendingReqs.Store(requestID, pending)
	return pending
}

func (p *HTTPProcessor) loadOrCreatePendingResponse(requestID string) *pendingHTTPResponse {
	if val, exists := p.pendingResps.Load(requestID); exists {
		return val.(*pendingHTTPResponse)
	}
	pending := &pendingHTTPResponse{contentLength: -2}
	p.pendingResps.Store(requestID, pending)
	return pending
}

func parseRequestHeaderMeta(headerData []byte) (contentLength int64, isWebSocket bool) {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(headerData)))
	if err != nil {
		return 0, false
	}
	defer req.Body.Close()

	if slices.Contains(req.TransferEncoding, "chunked") ||
		strings.Contains(strings.ToLower(req.Header.Get("Transfer-Encoding")), "chunked") {
		contentLength = -1
	} else {
		contentLength = req.ContentLength
	}
	upgrade := strings.ToLower(req.Header.Get("Upgrade"))
	connection := strings.ToLower(req.Header.Get("Connection"))
	return contentLength, upgrade == "websocket" && strings.Contains(connection, "upgrade")
}

func parseResponseHeaderMeta(headerData []byte) (contentLength int64, isSSE bool, resp *http.Response) {
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(headerData)), nil)
	if err != nil {
		return 0, false, nil
	}

	if slices.Contains(resp.TransferEncoding, "chunked") ||
		strings.Contains(strings.ToLower(resp.Header.Get("Transfer-Encoding")), "chunked") {
		contentLength = -1
	} else {
		contentLength = resp.ContentLength
	}
	isSSE = strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	return contentLength, isSSE, resp
}

func (p *HTTPProcessor) buildRequestMessage(data []byte) *HTTPMessage {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(data)))
	if err != nil {
		p.logger.Warn("invalid http request", "err", err, "msg", string(data))
		return nil
	}
	defer req.Body.Close()

	bodyBytes, _ := io.ReadAll(req.Body)

	contentType := req.Header.Get("Content-Type")
	// Only decompress readable content types, but always apply body size limit
	if isReadableTextType(contentType) {
		// Decompress if needed
		contentEncoding := getContentEncoding(req.Header)
		decompressed := decompressBody(bodyBytes, contentEncoding, contentType, p.logger)
		bodyBytes = p.truncateBody(decompressed)
	} else {
		// Apply body size limit even for non-readable types
		bodyBytes = p.truncateBody(bodyBytes)
	}

	return &HTTPMessage{
		Hostname:    req.Host,
		Path:        req.URL.RequestURI(),
		Method:      req.Method,
		Headers:     extractHeaders(req.Header),
		Body:        bodyBytes,
		ContentType: contentType,
		IsResponse:  false,
	}
}

func (p *HTTPProcessor) buildResponseMessage(data []byte) *HTTPMessage {
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(data)), nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(resp.Body)

	contentType := resp.Header.Get("Content-Type")
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream")

	hostname := ""
	path := ""
	if resp.Request != nil && resp.Request.URL != nil {
		hostname = resp.Request.Host
		path = resp.Request.URL.Path
	}

	if isSSE {
		// Defer decompression: the body is rebuilt on every chunk, and only a
		// throttled snapshot actually needs the decoded form. SSE bodies are
		// never truncated (truncation would hide the stream's terminating
		// event for responses over maxBodySize, stalling delta parsing).
		return &HTTPMessage{
			Hostname:        hostname,
			Path:            path,
			Headers:         extractHeaders(resp.Header),
			ContentType:     contentType,
			IsResponse:      true,
			StatusCode:      resp.StatusCode,
			IsSSE:           true,
			RawBody:         bodyBytes,
			ContentEncoding: getContentEncoding(resp.Header),
			decodeLogger:    p.logger,
		}
	}

	// Only decompress readable content types
	if isReadableTextType(contentType) {
		// Decompress if needed
		contentEncoding := getContentEncoding(resp.Header)
		bodyBytes = decompressBody(bodyBytes, contentEncoding, contentType, p.logger)
	}

	// Apply body size limit
	bodyBytes = p.truncateBody(bodyBytes)

	return &HTTPMessage{
		Hostname:    hostname,
		Path:        path,
		Headers:     extractHeaders(resp.Header),
		Body:        bodyBytes,
		ContentType: contentType,
		IsResponse:  true,
		StatusCode:  resp.StatusCode,
		IsSSE:       isSSE,
	}
}

func (p *HTTPProcessor) truncateBody(body []byte) []byte {
	if p.maxBodySize <= 0 || len(body) <= int(p.maxBodySize) {
		return body
	}
	limit := int(p.maxBodySize)
	if !utf8.RuneStart(body[limit]) {
		orig := limit
		for step := 0; step < 3 && limit > 0 && !utf8.RuneStart(body[limit]); step++ {
			limit--
		}
		if r, size := utf8.DecodeRune(body[limit:]); r == utf8.RuneError || limit+size <= orig {
			limit = orig
		}
	}
	return body[:limit]
}

func extractHeaders(header http.Header) map[string]string {
	headers := make(map[string]string)
	for k, v := range header {
		if len(v) > 0 {
			headers[k] = v[0]
		}
	}
	return headers
}

func getContentEncoding(header http.Header) string {
	if ce := header.Get("Content-Encoding"); ce != "" {
		return ce
	}
	return header.Get("Connect-Content-Encoding")
}
