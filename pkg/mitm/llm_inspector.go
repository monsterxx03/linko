package mitm

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/monsterxx03/linko/pkg/mitm/llm"
)

// LLMInspector parses LLM API traffic and publishes structured events
type LLMInspector struct {
	*BaseInspector
	logger              *slog.Logger
	eventBus            *EventBus
	httpProc            HTTPProcessorInterface
	requestPaths        sync.Map // requestID -> string (path)
	conversationIDs     sync.Map // requestID -> string (conversationID)
	processedBytes      sync.Map // requestID -> int (last processed byte position)
	accumulatedContent  sync.Map // requestID -> string (accumulated content for streaming)
	accumulatedThinking sync.Map // requestID -> string (accumulated thinking for streaming)
	toolCalls           sync.Map // requestID -> *streamToolCalls (accumulated tool calls)
	streamStates        sync.Map // requestID -> *llm.StreamState (per-stream parser state)
	ignoredRequests     sync.Map // requestID -> bool (requests skipped from the conversation view)
}

// streamToolCalls accumulates tool calls of one streaming response across
// reads. The provider parsers only see the bytes of a single read, so a call
// whose name/ID was announced in an earlier chunk (and whose argument deltas
// therefore arrive without an ID) must be carried forward here — otherwise
// every tool call spanning more than one read loses its arguments.
type streamToolCalls struct {
	mu      sync.Mutex
	order   []string                 // IDs in first-seen order
	calls   map[string]*llm.ToolCall // ID -> call
	pending string                   // ID of the most recently started call
}

func newStreamToolCalls() *streamToolCalls {
	return &streamToolCalls{calls: make(map[string]*llm.ToolCall)}
}

// record folds one delta into the accumulated calls and returns the ID of the
// call the delta belongs to ("" if it is not a tool delta).
func (s *streamToolCalls) record(delta llm.TokenDelta) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if delta.ToolName != "" && delta.ToolID != "" {
		call, exists := s.calls[delta.ToolID]
		if !exists {
			call = &llm.ToolCall{
				ID:   delta.ToolID,
				Type: "function",
				Function: llm.FunctionCall{
					Name: delta.ToolName,
				},
			}
			s.calls[delta.ToolID] = call
			s.order = append(s.order, delta.ToolID)
		} else if call.Function.Name == "" {
			call.Function.Name = delta.ToolName
		}
		s.pending = delta.ToolID
		if delta.ToolData == "" {
			return delta.ToolID
		}
	}

	if delta.ToolData == "" {
		// Not a tool delta (plain text/thinking): no tool to attribute.
		return ""
	}

	id := delta.ToolID
	if id == "" {
		// Argument delta without an ID: it belongs to the call started most
		// recently, whose ID was seen in an earlier read.
		id = s.pending
	}
	if id == "" {
		return ""
	}
	call, exists := s.calls[id]
	if !exists {
		// Arguments arrived before the call was announced: start an entry so
		// the data is not dropped; the name/ID can still be filled in later.
		call = &llm.ToolCall{ID: id, Type: "function"}
		s.calls[id] = call
		s.order = append(s.order, id)
	}
	call.Function.Arguments += delta.ToolData
	return id
}

// snapshot returns a copy of the accumulated calls in first-seen order.
func (s *streamToolCalls) snapshot() []llm.ToolCall {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.order) == 0 {
		return nil
	}
	calls := make([]llm.ToolCall, 0, len(s.order))
	for _, id := range s.order {
		calls = append(calls, *s.calls[id])
	}
	return calls
}

// NewLLMInspector creates a new LLMInspector
func NewLLMInspector(logger *slog.Logger, eventBus *EventBus, hostname string) *LLMInspector {
	return &LLMInspector{
		BaseInspector: NewBaseInspector("llm_inspector", hostname),
		logger:        logger,
		eventBus:      eventBus,
		httpProc:      NewHTTPProcessor(logger, 0),
	}
}

// Name returns the inspector name
func (l *LLMInspector) Name() string {
	return "llm_inspector"
}

// Inspect processes LLM API traffic
func (l *LLMInspector) Inspect(direction Direction, data []byte, hostname string, connectionID, requestID string) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}

	if direction == DirectionClientToServer {
		return l.inspectRequest(data, requestID)
	}
	return l.inspectResponse(data, hostname, requestID)
}

// InspectHTTP processes a pre-parsed HTTP message shared by InspectorChain.
func (l *LLMInspector) InspectHTTP(direction Direction, _ []byte, httpMsg *HTTPMessage, complete bool, hostname, _, requestID string) (bool, error) {
	if httpMsg == nil {
		return false, nil
	}
	if direction == DirectionClientToServer {
		if complete {
			l.processCompleteRequest(httpMsg, requestID)
		}
		return false, nil
	}
	if httpMsg.IsSSE {
		_, streamDone, err := l.processSSEStream(httpMsg, hostname, requestID, false)
		return streamDone, err
	}
	if complete {
		l.processCompleteResponse(httpMsg, hostname, requestID)
	}
	return false, nil
}

// inspectRequest processes client-to-server (request) traffic
func (l *LLMInspector) inspectRequest(inputData []byte, requestID string) ([]byte, error) {
	_, httpMsg, complete, err := l.httpProc.ProcessRequest(inputData, requestID)
	if err != nil || httpMsg == nil {
		return inputData, nil
	}

	if complete {
		l.processCompleteRequest(httpMsg, requestID)
		l.httpProc.ClearPending(requestID)
	}

	return inputData, nil
}

func (l *LLMInspector) processCompleteRequest(httpMsg *HTTPMessage, requestID string) {
	// 保存路径信息到缓存
	l.requestPaths.Store(requestID, httpMsg.Path)

	bodyBytes := httpMsg.Body
	if len(bodyBytes) == 0 {
		return
	}

	// Try to find a provider for this request
	provider := llm.FindProvider(httpMsg.Hostname, httpMsg.Path, bodyBytes, l.logger)
	if provider == nil {
		return
	}

	// 一次解析获取所有信息
	reqInfo, err := provider.ParseFullRequest(httpMsg.Hostname, httpMsg.Headers, bodyBytes)
	if err != nil {
		l.logger.Debug("failed to parse LLM request", "error", err)
		return
	}

	// Requests marked as noise (e.g. Antigravity title / tab completions)
	// are remembered so their responses are dropped as well.
	if reqInfo.Skip {
		l.ignoredRequests.Store(requestID, true)
		return
	}

	// 缓存 conversationID，用于响应处理时匹配
	l.conversationIDs.Store(requestID, reqInfo.ConversationID)

	if len(reqInfo.Messages) == 0 {
		return
	}

	// 只发布最后一条消息（当前用户消息），包含 system 和 tools
	lastMsg := reqInfo.Messages[len(reqInfo.Messages)-1]
	lastMsg.System = reqInfo.SystemPrompts
	lastMsg.Tools = reqInfo.Tools

	event := &llm.LLMMessageEvent{
		ID:             generateEventID(),
		Timestamp:      time.Now(),
		ConversationID: reqInfo.ConversationID,
		RequestID:      requestID,
		Message:        lastMsg,
	}

	l.publishEvent("llm_message", event)

	// Publish conversation update (1 = only the new message)
	l.publishConversationUpdate(reqInfo.ConversationID, "streaming", 1, 0, reqInfo.Model)

	l.logger.Debug("LLM request inspected",
		"conversation_id", reqInfo.ConversationID,
		"message_count", len(reqInfo.Messages),
		"request_id", requestID,
	)
}

// inspectResponse processes server-to-client (response) traffic
func (l *LLMInspector) inspectResponse(inputData []byte, hostname string, requestID string) ([]byte, error) {
	_, httpMsg, complete, err := l.httpProc.ProcessResponse(inputData, requestID)
	if err != nil || httpMsg == nil {
		return inputData, nil
	}

	if httpMsg.IsSSE {
		out, _, err := l.processSSEStream(httpMsg, hostname, requestID, true)
		return out, err
	}

	if complete {
		l.processCompleteResponse(httpMsg, hostname, requestID)
		l.httpProc.ClearPending(requestID)
	}

	return inputData, nil
}

// processSSEStream processes streaming responses
func (l *LLMInspector) processSSEStream(httpMsg *HTTPMessage, hostname string, requestID string, clearHTTPProc bool) ([]byte, bool, error) {
	bodyBytes := httpMsg.DecodedBody()
	if len(bodyBytes) == 0 || !httpMsg.HasDecodedBody() {
		return bodyBytes, false, nil
	}

	if _, ignored := l.ignoredRequests.Load(requestID); ignored {
		return bodyBytes, false, nil
	}

	// Get the starting position for incremental parsing
	startPos := 0
	if val, exists := l.processedBytes.Load(requestID); exists {
		startPos = val.(int)
	}

	// Skip if no new data
	if startPos >= len(bodyBytes) {
		return bodyBytes, false, nil
	}

	// Only parse up to the last newline so an SSE line split across chunks is
	// held back until its trailing newline arrives rather than skipped and lost.
	lastNL := bytes.LastIndexByte(bodyBytes[startPos:], '\n')
	if lastNL < 0 {
		return bodyBytes, false, nil
	}
	endPos := startPos + lastNL + 1

	// 从缓存中获取路径信息
	path := ""
	if val, exists := l.requestPaths.Load(requestID); exists {
		path = val.(string)
	}

	// Try to find a provider using the hostname from the connection and cached path
	provider := llm.FindProvider(hostname, path, bodyBytes[:endPos], l.logger)
	if provider == nil {
		return bodyBytes, false, nil
	}

	// Parse SSE stream tokens incrementally (preserving cross-chunk parser state when supported)
	var deltas []llm.TokenDelta
	if stateful, ok := provider.(llm.StatefulStreamProvider); ok {
		deltas = stateful.ParseSSEStreamWithState(bodyBytes[:endPos], startPos, l.loadStreamState(requestID))
	} else {
		deltas = provider.ParseSSEStreamFrom(bodyBytes[:endPos], startPos)
	}
	l.processedBytes.Store(requestID, endPos)

	// 从缓存中获取 conversationID（与请求时一致）
	conversationID := ""
	if val, exists := l.conversationIDs.Load(requestID); exists {
		conversationID = val.(string)
	}

	// 获取或初始化累积内容（支持多 chunk 响应）
	var contentBuf strings.Builder
	if val, exists := l.accumulatedContent.Load(requestID); exists {
		contentBuf.WriteString(val.(string))
	}
	var thinkingBuf strings.Builder
	if val, exists := l.accumulatedThinking.Load(requestID); exists {
		thinkingBuf.WriteString(val.(string))
	}

	// Accumulate tool calls for streaming completion. State lives in the
	// inspector (not locally) because a tool call is usually announced in one
	// read and its arguments stream in later reads.
	toolState := l.loadToolCalls(requestID)

	streamDone := false
	for _, delta := range deltas {
		// Accumulate content and thinking
		contentBuf.WriteString(delta.Text)
		thinkingBuf.WriteString(delta.Thinking)

		// Accumulate tool calls across reads
		toolID := toolState.record(delta)

		event := &llm.LLMTokenEvent{
			ID:             requestID, // 复用同一个 ID
			ConversationID: conversationID,
			Delta:          delta.Text,
			Thinking:       delta.Thinking,
			ToolName:       delta.ToolName,
			ToolID:         toolID,
			ToolData:       delta.ToolData,
			IsComplete:     delta.IsComplete,
			StopReason:     delta.StopReason,
			TokenCount:     delta.Usage.OutputTokens,
			TotalTokens:    delta.Usage.TotalTokens(),
		}

		l.publishEvent("llm_token", event)

		if delta.IsComplete {
			streamDone = true
			toolCallsSlice := toolState.snapshot()

			// Publish message event for streaming completion (使用相同 ID，前端会更新)
			msgEvent := &llm.LLMMessageEvent{
				ID:             requestID,
				Timestamp:      time.Now(),
				ConversationID: conversationID,
				RequestID:      requestID,
				Message: llm.LLMMessage{
					Role:      "assistant",
					Content:   []string{contentBuf.String()},
					Thinking:  thinkingBuf.String(),
					ToolCalls: toolCallsSlice,
				},
				TokenCount:  event.TokenCount,
				TotalTokens: event.TotalTokens,
			}
			l.publishEvent("llm_message", msgEvent)

			l.publishConversationUpdate(conversationID, "complete", 1, event.TotalTokens, "")

			// Stream terminated cleanly: purge all per-request state
			// immediately instead of waiting for the connection to close
			// (keep-alive connections may serve many more requests).
			l.clearRequestState(requestID)
			if clearHTTPProc {
				l.httpProc.ClearPending(requestID)
			}
		} else {
			// 保存累积内容以便后续 chunk 使用
			l.accumulatedContent.Store(requestID, contentBuf.String())
			if thinkingBuf.Len() > 0 {
				l.accumulatedThinking.Store(requestID, thinkingBuf.String())
			}
		}
	}

	return bodyBytes, streamDone, nil
}

func (l *LLMInspector) clearRequestState(requestID string) {
	l.accumulatedContent.Delete(requestID)
	l.accumulatedThinking.Delete(requestID)
	l.requestPaths.Delete(requestID)
	l.conversationIDs.Delete(requestID)
	l.processedBytes.Delete(requestID)
	l.toolCalls.Delete(requestID)
	l.streamStates.Delete(requestID)
	l.ignoredRequests.Delete(requestID)
}

// OnConnectionClosed purges all per-connection state when a connection
// closes. This is the backstop for streams that never terminated cleanly
// (client abort, network drop) and therefore never saw an IsComplete delta.
func (l *LLMInspector) OnConnectionClosed(connectionID string) {
	prefix := connectionID + "-"
	deleteKeysByPrefix(&l.requestPaths, prefix)
	deleteKeysByPrefix(&l.conversationIDs, prefix)
	deleteKeysByPrefix(&l.processedBytes, prefix)
	deleteKeysByPrefix(&l.accumulatedContent, prefix)
	deleteKeysByPrefix(&l.accumulatedThinking, prefix)
	deleteKeysByPrefix(&l.toolCalls, prefix)
	deleteKeysByPrefix(&l.streamStates, prefix)
	deleteKeysByPrefix(&l.ignoredRequests, prefix)
	l.httpProc.ClearPendingByPrefix(prefix)
}

func (l *LLMInspector) loadStreamState(requestID string) *llm.StreamState {
	if val, exists := l.streamStates.Load(requestID); exists {
		return val.(*llm.StreamState)
	}
	state := &llm.StreamState{}
	actual, _ := l.streamStates.LoadOrStore(requestID, state)
	return actual.(*llm.StreamState)
}

// loadToolCalls returns the tool-call accumulator for requestID, creating it
// if needed.
func (l *LLMInspector) loadToolCalls(requestID string) *streamToolCalls {
	if val, exists := l.toolCalls.Load(requestID); exists {
		return val.(*streamToolCalls)
	}
	state := newStreamToolCalls()
	actual, _ := l.toolCalls.LoadOrStore(requestID, state)
	return actual.(*streamToolCalls)
}

// processCompleteResponse processes regular JSON responses
func (l *LLMInspector) processCompleteResponse(httpMsg *HTTPMessage, hostname string, requestID string) {
	defer l.clearRequestState(requestID)

	if _, ignored := l.ignoredRequests.Load(requestID); ignored {
		l.httpProc.ClearPending(requestID)
		return
	}

	bodyBytes := httpMsg.DecodedBody()
	if len(bodyBytes) == 0 {
		return
	}

	// 从缓存中获取路径信息
	path := ""
	if val, exists := l.requestPaths.Load(requestID); exists {
		path = val.(string)
	}

	// Try to find a provider using the hostname from the connection and cached path
	provider := llm.FindProvider(hostname, path, bodyBytes, l.logger)
	if provider == nil {
		return
	}

	// 从缓存中获取 conversationID
	var conversationID string
	if val, exists := l.conversationIDs.Load(requestID); exists {
		conversationID = val.(string)
	}

	resp, err := provider.ParseResponse(path, bodyBytes)
	if err != nil {
		l.logger.Debug("failed to parse LLM response", "error", err)
		return
	}

	// Handle API error
	if resp.Error != nil {
		l.logger.Warn("LLM API error",
			"conversation_id", conversationID,
			"error_type", resp.Error.Type,
			"error_message", resp.Error.Message,
		)
		l.publishLLMError(conversationID, requestID, resp.Error)
		l.publishConversationUpdate(conversationID, "error", 0, 0, "")
		return
	}

	// Create assistant message from response
	msg := llm.LLMMessage{
		Role:      "assistant",
		Content:   []string{resp.Content},
		Thinking:  resp.Thinking,
		ToolCalls: resp.ToolCalls,
	}

	event := &llm.LLMMessageEvent{
		ID:             generateEventID(),
		Timestamp:      time.Now(),
		ConversationID: conversationID,
		RequestID:      requestID,
		Message:        msg,
		TokenCount:     resp.Usage.OutputTokens,
		TotalTokens:    resp.Usage.TotalTokens(),
	}

	l.publishEvent("llm_message", event)

	// Publish completion update
	l.publishConversationUpdate(conversationID, "complete", 1, event.TotalTokens, "")

	l.logger.Debug("LLM response inspected",
		"conversation_id", conversationID,
		"content_length", len(resp.Content),
		"stop_reason", resp.StopReason,
	)
}

// publishLLMError publishes an LLM API error event and a message with error content
func (l *LLMInspector) publishLLMError(conversationID, requestID string, apiError *llm.APIError) {
	defer l.clearRequestState(requestID)

	if l.eventBus == nil {
		return
	}

	// Publish llm_error event
	event := &TrafficEvent{
		ID:        generateEventID(),
		Timestamp: time.Now(),
		Direction: "llm_error",
		Extra: map[string]any{
			"conversation_id": conversationID,
			"request_id":      requestID,
			"error_type":      apiError.Type,
			"error_message":   apiError.Message,
		},
	}
	l.eventBus.Publish(event)

	// Also publish an error message so it shows in the conversation
	errorMsgEvent := &llm.LLMMessageEvent{
		ID:             generateEventID(),
		Timestamp:      time.Now(),
		ConversationID: conversationID,
		RequestID:      requestID,
		Message: llm.LLMMessage{
			Role:    "assistant",
			Content: []string{fmt.Sprintf("[Error: %s] %s", apiError.Type, apiError.Message)},
		},
	}
	l.publishEvent("llm_message", errorMsgEvent)
}

// publishEvent publishes an event to the event bus
func (l *LLMInspector) publishEvent(direction string, extra any) {
	if l.eventBus == nil {
		return
	}

	event := &TrafficEvent{
		ID:        generateEventID(),
		Timestamp: time.Now(),
		Direction: direction,
		Extra:     extra,
	}
	l.eventBus.Publish(event)
}

// publishConversationUpdate publishes a conversation status update
func (l *LLMInspector) publishConversationUpdate(conversationID, status string, messageCount, totalTokens int, model string) {
	if l.eventBus == nil {
		return
	}

	event := &llm.ConversationUpdateEvent{
		ID:             generateEventID(),
		Timestamp:      time.Now(),
		ConversationID: conversationID,
		Status:         status,
		MessageCount:   messageCount,
		TotalTokens:    totalTokens,
		Duration:       0,
		Model:          model,
	}

	l.publishEvent("conversation", event)
}

// Helper function to generate unique event IDs
func generateEventID() string {
	hash := sha256.Sum256([]byte(time.Now().Format(time.RFC3339Nano) + "-" + randomString(8)))
	return hex.EncodeToString(hash[:8])
}

// randomString generates a cryptographically random alphanumeric string of length n.
func randomString(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		for i := range raw {
			raw[i] = letters[int(time.Now().UnixNano()+int64(i))%len(letters)]
		}
		return string(raw)
	}
	for i := range raw {
		raw[i] = letters[int(raw[i])%len(letters)]
	}
	return string(raw)
}
