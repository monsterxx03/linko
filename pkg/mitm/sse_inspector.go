package mitm

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

type SSEInspector struct {
	*BaseInspector
	eventBus      *EventBus
	logger        *slog.Logger
	httpProc      HTTPProcessorInterface
	requestCache  sync.Map
	publishStates sync.Map // requestID -> *ssePublishState (throttled snapshot publishing)
}

// Throttle settings for SSE snapshot publishing. Every published event is
// still a full snapshot (frontend merge semantics unchanged), just emitted
// less often: at most once per ssePublishMinBytes new bytes, or once per
// ssePublishInterval, whichever comes first. Vars (not consts) so tests can
// override them.
var (
	ssePublishMinBytes = 64 * 1024
	ssePublishInterval = 100 * time.Millisecond
)

// ssePublishState tracks throttled snapshot publishing for one SSE stream.
type ssePublishState struct {
	mu         sync.Mutex
	hostname   string
	lastRawLen int          // received (still encoded) body length at last publish
	lastAt     time.Time    // last publish time (zero = never published)
	pendingMsg *HTTPMessage // latest snapshot; decoded only when published
	pendingLen int          // received body length of pendingMsg
	timer      *time.Timer  // trailing debounce timer, if any
}

func NewSSEInspector(logger *slog.Logger, eventBus *EventBus, hostname string, maxBodySize int64) *SSEInspector {
	if maxBodySize == 0 {
		maxBodySize = DefaultMaxBodySize
	}
	return &SSEInspector{
		BaseInspector: NewBaseInspector("sse_inspector", hostname),
		eventBus:      eventBus,
		logger:        logger,
		httpProc:      NewHTTPProcessor(logger, maxBodySize),
	}
}

func (s *SSEInspector) Inspect(direction Direction, data []byte, hostname string, connectionID, requestID string) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}

	if direction == DirectionClientToServer {
		return s.inspectRequest(data, requestID)
	}
	return s.inspectResponse(data, hostname, requestID)
}

// InspectHTTP processes a pre-parsed HTTP message shared by InspectorChain.
func (s *SSEInspector) InspectHTTP(direction Direction, _ []byte, httpMsg *HTTPMessage, complete bool, hostname, _, requestID string) (bool, error) {
	if httpMsg == nil {
		return false, nil
	}
	if direction == DirectionClientToServer {
		if complete {
			s.cacheChunkedRequest(httpMsg, requestID)
		}
		return false, nil
	}
	if httpMsg.IsSSE {
		_, err := s.processSSEStream(httpMsg, hostname, requestID, nil)
		return false, err
	}
	if complete {
		s.processCompleteResponse(httpMsg, hostname, requestID)
	}
	return false, nil
}

func (s *SSEInspector) inspectRequest(inputData []byte, requestID string) ([]byte, error) {
	// Detect HTTP/2 requests (they use binary framing, not text-based method names)
	if isHTTP2(inputData) {
		// ALPN is restricted to HTTP/1.1 on both sides of the MITM connection,
		// so seeing h2 framing here means something leaked through (e.g. h2
		// with prior knowledge). Inspection is skipped for this stream.
		s.logger.Warn("detected HTTP/2 request despite ALPN restriction, skipping inspection",
			"request_id", requestID)
		return inputData, nil
	}

	resultData, httpMsg, complete, err := s.httpProc.ProcessRequest(inputData, requestID)
	if err != nil || httpMsg == nil {
		if err != nil {
			s.logger.Warn("invalid http msg", "err", err)
		}
		return inputData, nil
	}

	if complete {
		s.cacheChunkedRequest(httpMsg, requestID)
		s.httpProc.ClearPending(requestID)
	}

	return resultData, nil
}

func (s *SSEInspector) inspectResponse(inputData []byte, hostname string, requestID string) ([]byte, error) {
	resultData, httpMsg, complete, err := s.httpProc.ProcessResponse(inputData, requestID)
	if err != nil || httpMsg == nil {
		return inputData, nil
	}

	if httpMsg.IsSSE {
		return s.processSSEStream(httpMsg, hostname, requestID, resultData)
	}

	if complete {
		s.processCompleteResponse(httpMsg, hostname, requestID)
		s.httpProc.ClearPending(requestID)
	}

	return resultData, nil
}

func (s *SSEInspector) cacheChunkedRequest(httpMsg *HTTPMessage, requestID string) {
	s.requestCache.Store(requestID, &HTTPRequest{
		Method:        httpMsg.Method,
		URL:           httpMsg.Path,
		Host:          httpMsg.Hostname,
		Headers:       httpMsg.Headers,
		Body:          string(httpMsg.Body),
		ContentType:   httpMsg.ContentType,
		ContentLength: int64(len(httpMsg.Body)),
	})
}

func (s *SSEInspector) processCompleteResponse(httpMsg *HTTPMessage, hostname string, requestID string) {
	var httpReq *HTTPRequest
	if val, exists := s.requestCache.LoadAndDelete(requestID); exists {
		httpReq = val.(*HTTPRequest)
	}

	// Body may still be encoded if decompression was deferred; decode it here.
	httpResp := sseResponseFrom(httpMsg)
	httpResp.Latency = 0

	s.publishTrafficEvent(hostname, requestID, "", httpReq, httpResp)
}

func (s *SSEInspector) processSSEStream(httpMsg *HTTPMessage, hostname string, requestID string, resultData []byte) ([]byte, error) {
	var httpReq *HTTPRequest
	if val, exists := s.requestCache.LoadAndDelete(requestID); exists {
		httpReq = val.(*HTTPRequest)
	}

	st := s.loadPublishState(requestID, hostname)
	rawLen := len(httpMsg.RawBody)

	st.mu.Lock()
	st.pendingMsg = httpMsg
	st.pendingLen = rawLen

	now := time.Now()
	due := st.lastAt.IsZero() || // first chunk always publishes (carries the request)
		rawLen-st.lastRawLen >= s.publishMinRawBytes(httpMsg) ||
		now.Sub(st.lastAt) >= ssePublishInterval
	if due {
		st.lastRawLen = rawLen
		st.lastAt = now
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.mu.Unlock()
		s.publishTrafficEvent(hostname, requestID, DirectionServerToClient.String(), httpReq, sseResponseFrom(httpMsg))
		return resultData, nil
	}

	// Not due: the snapshot stays stashed; schedule a trailing flush so the
	// stream's tail is published even if no more chunks arrive (e.g. on
	// keep-alive connections that stay open after the stream ends).
	if st.timer == nil {
		st.timer = time.AfterFunc(ssePublishInterval, func() {
			s.trailingPublish(requestID)
		})
	}
	st.mu.Unlock()
	return resultData, nil
}

// publishMinRawBytes is how much the *received* body must grow to trigger a
// snapshot. The body is measured before decoding, so for compressed streams
// the count is of compressed bytes; an assumed 4:1 ratio keeps snapshots
// about as frequent as a threshold on decoded size would.
func (s *SSEInspector) publishMinRawBytes(httpMsg *HTTPMessage) int {
	if httpMsg.ContentEncoding != "" {
		return ssePublishMinBytes / 4
	}
	return ssePublishMinBytes
}

// sseResponseFrom builds the published snapshot of a streamed response,
// decoding the deferred body at this point only.
func sseResponseFrom(httpMsg *HTTPMessage) *HTTPResponse {
	body := httpMsg.DecodedBody()
	return &HTTPResponse{
		Status:        http.StatusText(httpMsg.StatusCode),
		StatusCode:    httpMsg.StatusCode,
		Headers:       httpMsg.Headers,
		Body:          string(body),
		ContentType:   httpMsg.ContentType,
		ContentLength: int64(len(body)),
	}
}

// loadPublishState returns the publish state for requestID, creating it if
// needed, and refreshes the hostname.
func (s *SSEInspector) loadPublishState(requestID, hostname string) *ssePublishState {
	if val, exists := s.publishStates.Load(requestID); exists {
		st := val.(*ssePublishState)
		st.mu.Lock()
		st.hostname = hostname
		st.mu.Unlock()
		return st
	}
	st := &ssePublishState{hostname: hostname}
	s.publishStates.Store(requestID, st)
	return st
}

// trailingPublish publishes the latest stashed snapshot of a stream whose
// updates fell below the throttle thresholds (debounced tail flush).
func (s *SSEInspector) trailingPublish(requestID string) {
	val, exists := s.publishStates.Load(requestID)
	if !exists {
		return
	}
	st := val.(*ssePublishState)

	st.mu.Lock()
	msg := st.pendingMsg
	if msg == nil || st.pendingLen <= st.lastRawLen {
		// Nothing new to publish.
		st.timer = nil
		st.mu.Unlock()
		return
	}
	st.lastRawLen = st.pendingLen
	st.lastAt = time.Now()
	st.timer = nil
	hostname := st.hostname
	st.mu.Unlock()

	s.publishTrafficEvent(hostname, requestID, DirectionServerToClient.String(), nil, sseResponseFrom(msg))
}

func (s *SSEInspector) publishTrafficEvent(hostname, requestID, direction string, httpReq *HTTPRequest, httpResp *HTTPResponse) {
	event := &TrafficEvent{
		ID:           requestID,
		Timestamp:    time.Now(),
		Direction:    direction,
		ConnectionID: s.extractConnectionID(requestID),
		RequestID:    requestID,
		Request:      httpReq,
		Response:     httpResp,
		Hostname:     hostname,
	}
	s.eventBus.Publish(event)
}

func (s *SSEInspector) extractConnectionID(requestID string) string {
	if idx := strings.LastIndex(requestID, "-"); idx > 0 {
		return requestID[:idx]
	}
	return requestID
}

func (s *SSEInspector) ClearPending(requestID string) {
	s.httpProc.ClearPending(requestID)
	s.requestCache.Delete(requestID)
}

// OnConnectionClosed purges all per-connection state when a connection
// closes. This is the backstop for SSE streams that never terminated
// cleanly (their pending response buffers accumulate the whole stream).
// Unpublished tail snapshots are flushed first: a server may close the
// connection right after the final chunk, before the debounce timer fires.
func (s *SSEInspector) OnConnectionClosed(connectionID string) {
	prefix := connectionID + "-"

	// Flush unpublished tail snapshots, stop timers, and purge publish states.
	s.publishStates.Range(func(key, val any) bool {
		id, ok := key.(string)
		if !ok || !strings.HasPrefix(id, prefix) {
			return true
		}
		st := val.(*ssePublishState)
		st.mu.Lock()
		msg := st.pendingMsg
		hasUnpublished := msg != nil && st.pendingLen > st.lastRawLen
		hostname := st.hostname
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.mu.Unlock()

		if hasUnpublished {
			s.publishTrafficEvent(hostname, id, DirectionServerToClient.String(), nil, sseResponseFrom(msg))
		}
		s.publishStates.Delete(key)
		return true
	})

	deleteKeysByPrefix(&s.requestCache, prefix)
	s.httpProc.ClearPendingByPrefix(prefix)
}

// GetRequestCache returns the request cache for other inspectors to access
func (s *SSEInspector) GetRequestCache() *sync.Map {
	return &s.requestCache
}
