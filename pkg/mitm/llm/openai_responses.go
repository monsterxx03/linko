package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// OpenAI Responses API (/v1/responses) request types.
type OpenAIResponsesRequest struct {
	Model              string                `json:"model"`
	Instructions       string                `json:"instructions,omitempty"`
	Input              json.RawMessage       `json:"input,omitempty"`
	Tools              []OpenAIResponsesTool `json:"tools,omitempty"`
	Conversation       json.RawMessage       `json:"conversation,omitempty"`
	PromptCacheKey     string                `json:"prompt_cache_key,omitempty"`
	PreviousResponseID string                `json:"previous_response_id,omitempty"`
	Stream             bool                  `json:"stream,omitempty"`
}

// OpenAIResponsesTool is a flat tool definition: function tools carry
// name/description/parameters at the top level, custom tools (e.g. freeform
// patch tools) carry name/description, and built-in tools (web_search, mcp,
// ...) have no name.
type OpenAIResponsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// OpenAIResponsesInputItem is one entry of the request's "input" array.
type OpenAIResponsesInputItem struct {
	Type      string                       `json:"type,omitempty"`
	ID        string                       `json:"id,omitempty"`
	Role      string                       `json:"role,omitempty"`
	Content   json.RawMessage              `json:"content,omitempty"`
	CallID    string                       `json:"call_id,omitempty"`
	Name      string                       `json:"name,omitempty"`
	Arguments string                       `json:"arguments,omitempty"`
	Input     string                       `json:"input,omitempty"`
	Output    json.RawMessage              `json:"output,omitempty"`
	Summary   []OpenAIResponsesSummaryText `json:"summary,omitempty"`
}

type OpenAIResponsesSummaryText struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text"`
}

// OpenAI Responses API response types.
type OpenAIResponsesResponse struct {
	ID                string                            `json:"id"`
	Object            string                            `json:"object"`
	Status            string                            `json:"status"`
	Model             string                            `json:"model"`
	Output            []OpenAIResponsesOutputItem       `json:"output"`
	Usage             *OpenAIResponsesUsage             `json:"usage,omitempty"`
	Error             *OpenAIResponsesError             `json:"error,omitempty"`
	IncompleteDetails *OpenAIResponsesIncompleteDetails `json:"incomplete_details,omitempty"`
}

type OpenAIResponsesIncompleteDetails struct {
	Reason string `json:"reason,omitempty"`
}

type OpenAIResponsesOutputItem struct {
	Type      string                         `json:"type"`
	ID        string                         `json:"id,omitempty"`
	Role      string                         `json:"role,omitempty"`
	Status    string                         `json:"status,omitempty"`
	Content   []OpenAIResponsesOutputContent `json:"content,omitempty"`
	Summary   []OpenAIResponsesSummaryText   `json:"summary,omitempty"`
	CallID    string                         `json:"call_id,omitempty"`
	Name      string                         `json:"name,omitempty"`
	Arguments string                         `json:"arguments,omitempty"`
	Input     string                         `json:"input,omitempty"`
}

type OpenAIResponsesOutputContent struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Refusal string `json:"refusal,omitempty"`
}

type OpenAIResponsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens,omitempty"`
}

type OpenAIResponsesError struct {
	Code    string `json:"code,omitempty"`
	Type    string `json:"type,omitempty"`
	Message string `json:"message"`
}

// OpenAIResponsesStreamEvent covers every named SSE event of a streaming
// Responses API call; the event name is repeated in the payload's "type".
type OpenAIResponsesStreamEvent struct {
	Type        string                     `json:"type"`
	Delta       string                     `json:"delta,omitempty"`
	ItemID      string                     `json:"item_id,omitempty"`
	OutputIndex int                        `json:"output_index"`
	Item        *OpenAIResponsesOutputItem `json:"item,omitempty"`
	Response    *OpenAIResponsesResponse   `json:"response,omitempty"`
	Code        string                     `json:"code,omitempty"`
	Message     string                     `json:"message,omitempty"`
}

// openaiResponsesProvider implements Provider for the OpenAI Responses API.
type openaiResponsesProvider struct {
	logger *slog.Logger
}

func (o openaiResponsesProvider) Match(hostname, path string, _ []byte) bool {
	p := path
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if !strings.HasSuffix(p, "/responses") {
		return false
	}
	// Self-hosted gateways mirror the official path; OpenAI/Azure/ChatGPT
	// endpoints use other prefixes (/openai/responses, /backend-api/codex/responses).
	if strings.HasSuffix(p, "/v1/responses") || strings.HasSuffix(p, "/openai/responses") {
		return true
	}
	return strings.Contains(hostname, "openai") || strings.Contains(hostname, "chatgpt.com")
}

// findHeaderFold looks up a header by name ignoring case, since the HTTP
// parser stores Go-canonicalized keys ("session_id" -> "Session_id").
func findHeaderFold(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// responsesConversationField reads the "conversation" request field, which is
// either a string ID or an object carrying "id".
func responsesConversationField(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID
	}
	return ""
}

func (o openaiResponsesProvider) extractConversationID(hostname string, headers map[string]string, req *OpenAIResponsesRequest) string {
	if id, ok := extractHeaderConversationID(hostname, headers); ok {
		return id
	}

	// Codex CLI sends the session UUID as the session_id header on every
	// Responses request, which keeps a whole session in one conversation.
	if sessionID := findHeaderFold(headers, "session_id"); sessionID != "" {
		return fmt.Sprintf("openai-%s", sessionID)
	}

	if convID := responsesConversationField(req.Conversation); convID != "" {
		return fmt.Sprintf("openai-%s", convID)
	}

	// prompt_cache_key is often seeded with the caller's session ID.
	if req.PromptCacheKey != "" {
		hash := sha256.Sum256([]byte(req.PromptCacheKey))
		hashStr := hex.EncodeToString(hash[:])
		if len(hashStr) > 6 {
			hashStr = hashStr[:6]
		}
		return fmt.Sprintf("openai-%s", hashStr)
	}

	return "openai-responses-default"
}

func (o openaiResponsesProvider) ParseFullRequest(hostname string, headers map[string]string, body []byte) (*RequestInfo, error) {
	var req OpenAIResponsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("failed to parse OpenAI Responses request: %w", err)
	}

	messages, systemPrompts := convertOpenAIResponsesInput(req.Input)
	if req.Instructions != "" {
		systemPrompts = append([]string{req.Instructions}, systemPrompts...)
	}

	return &RequestInfo{
		ConversationID: o.extractConversationID(hostname, headers, &req),
		Model:          req.Model,
		Messages:       messages,
		SystemPrompts:  systemPrompts,
		Tools:          convertOpenAIResponsesTools(req.Tools),
	}, nil
}

func convertOpenAIResponsesTools(tools []OpenAIResponsesTool) []ToolDef {
	var result []ToolDef
	for _, t := range tools {
		// Built-in tools have no top-level name and carry nothing to display.
		if t.Name == "" {
			continue
		}
		result = append(result, ToolDef{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.Parameters,
		})
	}
	return result
}

// parseResponsesInputContent extracts text from a message "content" field
// that is either a plain string or an array of typed content parts.
func parseResponsesInputContent(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	var result []string
	for _, part := range parts {
		partType, _ := part["type"].(string)
		switch partType {
		case "input_text", "output_text", "text":
			if text, ok := part["text"].(string); ok && text != "" {
				result = append(result, text)
			}
		case "refusal":
			if refusal, ok := part["refusal"].(string); ok && refusal != "" {
				result = append(result, refusal)
			}
		case "input_image", "image_url":
			if url, ok := part["image_url"].(string); ok {
				if url != "" {
					result = append(result, "[Image: "+url+"]")
				}
			} else if imgObj, ok := part["image_url"].(map[string]any); ok {
				if url, ok := imgObj["url"].(string); ok && url != "" {
					result = append(result, "[Image: "+url+"]")
				}
			}
		default:
			if text, ok := part["text"].(string); ok && text != "" {
				result = append(result, text)
			}
		}
	}
	return result
}

// extractResponsesOutputText reads the "output" of a function_call_output
// item, which is a string or an array of content parts.
func extractResponsesOutputText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err == nil {
		var texts []string
		for _, part := range parts {
			if text, ok := part["text"].(string); ok {
				texts = append(texts, text)
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, "\n")
		}
	}
	return string(raw)
}

func convertOpenAIResponsesInput(raw json.RawMessage) ([]LLMMessage, []string) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	// "input" may be a single plain-text user message.
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single == "" {
			return nil, nil
		}
		return []LLMMessage{{Role: "user", Content: []string{single}}}, nil
	}

	var items []OpenAIResponsesInputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil
	}

	var messages []LLMMessage
	var systemPrompts []string
	for _, item := range items {
		itemType := item.Type
		if itemType == "" && item.Role != "" {
			itemType = "message"
		}

		switch itemType {
		case "message":
			role := item.Role
			if role == "" {
				role = "user"
			}
			parts := parseResponsesInputContent(item.Content)
			if role == "developer" {
				// The Responses API uses "developer" where chat uses "system".
				role = "system"
			}
			if role == "system" {
				systemPrompts = append(systemPrompts, parts...)
			}
			if len(parts) == 0 {
				continue
			}
			messages = append(messages, LLMMessage{Role: role, Content: parts})

		case "function_call", "custom_tool_call":
			id := item.CallID
			if id == "" {
				id = item.ID
			}
			args := item.Arguments
			if itemType == "custom_tool_call" {
				args = item.Input
			}
			messages = append(messages, LLMMessage{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       id,
					Type:     "function",
					Function: FunctionCall{Name: item.Name, Arguments: args},
				}},
			})

		case "function_call_output", "custom_tool_call_output":
			// Attached to a user message so the conversation view renders it
			// as a tool result panel, matching the Anthropic parser.
			messages = append(messages, LLMMessage{
				Role: "user",
				ToolResults: []ToolResult{{
					ToolUseID: item.CallID,
					Content:   extractResponsesOutputText(item.Output),
				}},
			})

		case "reasoning":
			var texts []string
			for _, s := range item.Summary {
				if s.Text != "" {
					texts = append(texts, s.Text)
				}
			}
			if len(texts) > 0 {
				messages = append(messages, LLMMessage{
					Role:     "assistant",
					Thinking: strings.Join(texts, "\n"),
				})
			}
		}
	}

	return messages, systemPrompts
}

func (o openaiResponsesProvider) ParseResponse(_ string, body []byte) (*LLMResponse, error) {
	var resp OpenAIResponsesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse OpenAI Responses response: %w", err)
	}

	if resp.Error != nil {
		errType := resp.Error.Code
		if errType == "" {
			errType = resp.Error.Type
		}
		return &LLMResponse{
			Error: &APIError{Type: errType, Message: resp.Error.Message},
		}, nil
	}

	// Reject bodies that are not a Responses response object (e.g. the JSON
	// returned by a listing/get endpoint on the same path), so they do not
	// surface as an empty assistant message.
	if resp.Object != "response" && resp.ID == "" && resp.Status == "" && len(resp.Output) == 0 {
		return nil, fmt.Errorf("body is not an OpenAI Responses response")
	}

	var contentBuilder strings.Builder
	var thinkingParts []string
	var toolCalls []ToolCall

	for _, item := range resp.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				switch part.Type {
				case "output_text", "text", "":
					contentBuilder.WriteString(part.Text)
				case "refusal":
					if part.Refusal != "" {
						contentBuilder.WriteString("[Refusal] " + part.Refusal)
					}
				}
			}
		case "reasoning":
			for _, s := range item.Summary {
				if s.Text != "" {
					thinkingParts = append(thinkingParts, s.Text)
				}
			}
			for _, c := range item.Content {
				if c.Text != "" {
					thinkingParts = append(thinkingParts, c.Text)
				}
			}
		case "function_call", "custom_tool_call":
			id := item.CallID
			if id == "" {
				id = item.ID
			}
			args := item.Arguments
			if item.Type == "custom_tool_call" {
				args = item.Input
			}
			toolCalls = append(toolCalls, ToolCall{
				ID:       id,
				Type:     "function",
				Function: FunctionCall{Name: item.Name, Arguments: args},
			})
		}
	}

	stopReason := resp.Status
	if resp.Status == "incomplete" && resp.IncompleteDetails != nil && resp.IncompleteDetails.Reason != "" {
		stopReason = resp.IncompleteDetails.Reason
	}

	var usage TokenUsage
	if resp.Usage != nil {
		usage.InputTokens = resp.Usage.InputTokens
		usage.OutputTokens = resp.Usage.OutputTokens
	}

	return &LLMResponse{
		Content:    contentBuilder.String(),
		Thinking:   strings.Join(thinkingParts, "\n"),
		StopReason: stopReason,
		Usage:      usage,
		ToolCalls:  toolCalls,
	}, nil
}

func (o openaiResponsesProvider) ParseSSEStreamFrom(body []byte, startPos int) []TokenDelta {
	return o.ParseSSEStreamWithState(body, startPos, nil)
}

// ParseSSEStreamWithState parses Responses API stream events incrementally.
// Usage and tool metadata are kept in state so they survive chunk boundaries.
func (o openaiResponsesProvider) ParseSSEStreamWithState(body []byte, startPos int, state *StreamState) []TokenDelta {
	if startPos >= len(body) {
		return nil
	}
	if state == nil {
		state = &StreamState{}
	}
	toolInfoByIndex := state.ensureToolMap()

	remaining := string(body[startPos:])
	lines := strings.Split(remaining, "\n")

	var deltas []TokenDelta
	tryMergeDelta := func(d TokenDelta) {
		deltas = mergeTokenDelta(deltas, d, state.Usage)
	}
	setUsage := func(r *OpenAIResponsesResponse) {
		if r != nil && r.Usage != nil {
			state.Usage.InputTokens = r.Usage.InputTokens
			state.Usage.OutputTokens = r.Usage.OutputTokens
		}
	}
	emitComplete := func(stopReason string) {
		tryMergeDelta(TokenDelta{
			IsComplete: true,
			StopReason: stopReason,
			Usage:      state.Usage,
		})
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			emitComplete("")
			continue
		}

		var evt OpenAIResponsesStreamEvent
		if err := json.Unmarshal([]byte(data), &evt); err != nil {
			o.logger.Debug("failed to parse OpenAI Responses SSE event", "error", err, "data", data)
			continue
		}

		switch evt.Type {
		case "response.output_text.delta", "response.refusal.delta":
			if evt.Delta != "" {
				tryMergeDelta(TokenDelta{Text: evt.Delta})
			}

		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if evt.Delta != "" {
				tryMergeDelta(TokenDelta{Thinking: evt.Delta})
			}

		case "response.output_item.added":
			if evt.Item == nil {
				continue
			}
			if evt.Item.Type != "function_call" && evt.Item.Type != "custom_tool_call" {
				continue
			}
			id := evt.Item.CallID
			if id == "" {
				id = evt.Item.ID
			}
			toolInfoByIndex[evt.OutputIndex] = StreamToolInfo{ID: id, Name: evt.Item.Name}
			tryMergeDelta(TokenDelta{ToolName: evt.Item.Name, ToolID: id})

		case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			if evt.Delta == "" {
				continue
			}
			toolID := ""
			if info, ok := toolInfoByIndex[evt.OutputIndex]; ok {
				toolID = info.ID
			}
			tryMergeDelta(TokenDelta{ToolData: evt.Delta, ToolID: toolID})

		case "response.completed", "response.incomplete":
			setUsage(evt.Response)
			stopReason := ""
			if evt.Response != nil {
				stopReason = evt.Response.Status
				if evt.Response.Status == "incomplete" && evt.Response.IncompleteDetails != nil {
					if reason := evt.Response.IncompleteDetails.Reason; reason != "" {
						stopReason = reason
					}
				}
			}
			emitComplete(stopReason)

		case "response.failed":
			setUsage(evt.Response)
			code, message := "failed", ""
			if evt.Response != nil && evt.Response.Error != nil {
				code = evt.Response.Error.Code
				if code == "" {
					code = evt.Response.Error.Type
				}
				message = evt.Response.Error.Message
			}
			tryMergeDelta(TokenDelta{Text: responsesStreamErrorText(code, message)})
			emitComplete("failed")

		case "error":
			tryMergeDelta(TokenDelta{Text: responsesStreamErrorText(evt.Code, evt.Message)})
			emitComplete("error")
		}
	}

	return deltas
}

func responsesStreamErrorText(code, message string) string {
	if code == "" {
		code = "error"
	}
	return fmt.Sprintf("[Error: %s] %s", code, message)
}
