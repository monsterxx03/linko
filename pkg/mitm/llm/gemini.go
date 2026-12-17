package llm

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// geminiProvider implements Provider for Google Gemini API, including the
// Google Cloud Code format used by Gemini CLI and Antigravity.
type geminiProvider struct {
	logger *slog.Logger
}

func (g geminiProvider) Match(hostname, path string, body []byte) bool {
	// Match Google Generative Language API
	if strings.Contains(hostname, "generativelanguage.googleapis.com") {
		return true
	}

	// Match Google Cloud Code Prediction API (Gemini CLI, Antigravity):
	// cloudcode-pa.googleapis.com, daily-cloudcode-pa.googleapis.com, the
	// *.sandbox.googleapis.com variants, and businessaicode.googleapis.com.
	if isCloudCodeHost(hostname) {
		return strings.Contains(path, "generateContent") || strings.Contains(path, "streamGenerateContent")
	}

	return false
}

func isCloudCodeHost(hostname string) bool {
	return strings.Contains(hostname, "cloudcode-pa") ||
		strings.Contains(hostname, "businessaicode.googleapis.com")
}

type geminiErrorBody struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Type    string `json:"type"`
	} `json:"error"`
}

// parseGeminiError extracts an API error from a Gemini / Cloud Code error
// body, which is either a non-2xx REST response or an SSE error frame.
func parseGeminiError(body []byte) *APIError {
	var errBody geminiErrorBody
	if err := json.Unmarshal(body, &errBody); err != nil || errBody.Error == nil {
		return nil
	}
	e := errBody.Error
	if e.Message == "" && e.Status == "" && e.Type == "" && e.Code == 0 {
		return nil
	}
	errType := e.Status
	if errType == "" {
		errType = e.Type
	}
	if errType == "" && e.Code != 0 {
		errType = fmt.Sprintf("code %d", e.Code)
	}
	return &APIError{Type: errType, Message: e.Message}
}

func (g geminiProvider) ParseResponse(path string, body []byte) (*LLMResponse, error) {
	if apiErr := parseGeminiError(body); apiErr != nil {
		return &LLMResponse{Error: apiErr}, nil
	}

	// First try standard Gemini format
	var resp GeminiResponse
	if err := json.Unmarshal(body, &resp); err == nil && (len(resp.Candidates) > 0 || resp.PromptFeedback != nil) {
		if len(resp.Candidates) == 0 {
			return blockedGeminiResponse(resp.PromptFeedback, resp.UsageMetadata), nil
		}
		return g.parseGeminiResponse(&resp)
	}

	// Try CloudCode format (candidates nested under "response")
	var cloudResp CloudCodeResponse
	if err := json.Unmarshal(body, &cloudResp); err == nil {
		if len(cloudResp.Response.Candidates) > 0 {
			return g.parseGeminiCandidates(cloudResp.Response.Candidates, cloudResp.Response.UsageMetadata)
		}
		if pf := cloudResp.Response.PromptFeedback; pf != nil && pf.BlockReason != "" {
			return blockedGeminiResponse(pf, cloudResp.Response.UsageMetadata), nil
		}
	}

	// Antigravity rejects outdated clients with an HTTP 200 plain-text body.
	if !json.Valid(body) {
		if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
			if len(trimmed) > 500 {
				trimmed = trimmed[:500] + "..."
			}
			return &LLMResponse{Error: &APIError{Type: "error", Message: trimmed}}, nil
		}
	}

	return nil, fmt.Errorf("no candidates in response")
}

func blockedGeminiResponse(pf *GeminiPromptFeedback, usageMeta *GeminiUsageMetadata) *LLMResponse {
	reason := ""
	if pf != nil {
		reason = pf.BlockReason
	}
	return &LLMResponse{
		Content:    fmt.Sprintf("[Blocked: %s]", reason),
		StopReason: "blocked",
		Usage:      geminiUsage(usageMeta),
	}
}

func (g geminiProvider) parseGeminiResponse(resp *GeminiResponse) (*LLMResponse, error) {
	if len(resp.Candidates) == 0 {
		return nil, fmt.Errorf("no candidates in response")
	}
	return g.parseGeminiCandidates(resp.Candidates, resp.UsageMetadata)
}

func (g geminiProvider) parseGeminiCandidates(candidates []GeminiCandidate, usageMeta *GeminiUsageMetadata) (*LLMResponse, error) {
	var content strings.Builder
	var thinking strings.Builder
	var toolCalls []ToolCall

	for _, part := range candidates[0].Content.Parts {
		if part.Text != "" {
			if part.Thought {
				thinking.WriteString(part.Text)
			} else {
				content.WriteString(part.Text)
			}
		}
		if part.FunctionCall != nil {
			callID := part.FunctionCall.ID
			if callID == "" {
				callID = part.FunctionCall.Name
			}
			toolCalls = append(toolCalls, ToolCall{
				ID:   callID,
				Type: "function",
				Function: FunctionCall{
					Name:      part.FunctionCall.Name,
					Arguments: geminiFunctionArgs(part.FunctionCall.Args),
				},
			})
		}
	}

	stopReason := candidates[0].FinishReason
	if stopReason == "STOP" {
		stopReason = "stop"
	}

	return &LLMResponse{
		Content:    content.String(),
		Thinking:   thinking.String(),
		StopReason: stopReason,
		Usage:      geminiUsage(usageMeta),
		ToolCalls:  toolCalls,
	}, nil
}

func geminiUsage(meta *GeminiUsageMetadata) TokenUsage {
	if meta == nil {
		return TokenUsage{}
	}
	input := meta.PromptTokenCount
	// Antigravity omits promptTokenCount on some frames; derive it from total.
	if input == 0 && meta.TotalTokenCount > 0 {
		input = meta.TotalTokenCount - meta.CandidatesTokenCount - meta.ThoughtsTokenCount
		if input < 0 {
			input = 0
		}
	}
	return TokenUsage{
		InputTokens:  input,
		OutputTokens: meta.CandidatesTokenCount,
	}
}

func geminiFunctionArgs(args any) string {
	switch a := args.(type) {
	case nil:
		return ""
	case string:
		return a
	default:
		argsJSON, _ := json.Marshal(a)
		return string(argsJSON)
	}
}

func (g geminiProvider) ParseFullRequest(hostname string, headers map[string]string, body []byte) (*RequestInfo, error) {
	// First try standard Gemini format
	var req GeminiRequest
	if err := json.Unmarshal(body, &req); err == nil && len(req.Contents) > 0 {
		conversationID := "gemini-default"
		if id, ok := extractHeaderConversationID(hostname, headers); ok {
			conversationID = id
		}
		return &RequestInfo{
			ConversationID: conversationID,
			Model:          req.Model,
			Messages:       convertGeminiMessages(req.Contents),
			SystemPrompts:  g.extractSystemPromptsFromReq(&req),
			Tools:          g.extractToolsFromReq(&req),
		}, nil
	}

	// Try CloudCode format (nested under "request")
	var cloudReq CloudCodeRequest
	if err := json.Unmarshal(body, &cloudReq); err != nil {
		return nil, fmt.Errorf("failed to parse Gemini request: %w", err)
	}

	// Antigravity sends title generation and editor tab completions to the
	// same endpoint; keep them out of the conversation view.
	if isIgnoredCloudCodeRequestType(cloudReq.RequestType) {
		return &RequestInfo{Skip: true}, nil
	}

	// Extract tools from CloudCode format
	extractCloudCodeTools := func(cloudReq *CloudCodeRequest) []ToolDef {
		if cloudReq.Request.Tools == nil {
			return nil
		}
		var tools []ToolDef
		for _, tool := range cloudReq.Request.Tools {
			for _, t := range tool.FunctionDeclarations {
				schema := t.ParametersJsonSchema
				if schema == nil {
					schema = t.Parameters
				}
				tools = append(tools, ToolDef{
					Name:        t.Name,
					Description: t.Description,
					InputSchema: schema,
				})
			}
		}
		return tools
	}

	// Extract system prompts from CloudCode format
	extractCloudCodeSystemPrompts := func(cloudReq *CloudCodeRequest) []string {
		if cloudReq.Request.SystemInstruction == nil {
			return nil
		}
		var prompts []string
		for _, part := range cloudReq.Request.SystemInstruction.Parts {
			if part.Text != "" {
				prompts = append(prompts, part.Text)
			}
		}
		if len(prompts) == 0 {
			return nil
		}
		return prompts
	}

	return &RequestInfo{
		ConversationID: cloudCodeConversationID(hostname, headers, &cloudReq),
		Model:          cloudReq.Model,
		Messages:       convertGeminiMessages(cloudReq.Request.Contents),
		SystemPrompts:  extractCloudCodeSystemPrompts(&cloudReq),
		Tools:          extractCloudCodeTools(&cloudReq),
	}, nil
}

func isIgnoredCloudCodeRequestType(requestType string) bool {
	switch strings.ToLower(requestType) {
	case "checkpoint", "tab", "image_gen":
		return true
	default:
		return false
	}
}

// cloudCodeConversationID resolves the per-conversation ID for Cloud Code
// requests. Antigravity puts the conversation UUID in request.labels.cascade_id
// (and in the "agent/<cascade_id>/..." requestId prefix); the old Gemini CLI
// format only had project, which is shared across all of an account's chats.
func cloudCodeConversationID(hostname string, headers map[string]string, req *CloudCodeRequest) string {
	if id, ok := extractHeaderConversationID(hostname, headers); ok {
		return id
	}
	if id := req.Labels["cascade_id"]; id != "" {
		return fmt.Sprintf("cloudcode-%s", id)
	}
	if id := req.Labels["root_cascade_id"]; id != "" {
		return fmt.Sprintf("cloudcode-%s", id)
	}
	if parts := strings.Split(req.RequestID, "/"); len(parts) >= 2 && parts[0] == "agent" && parts[1] != "" {
		return fmt.Sprintf("cloudcode-%s", parts[1])
	}
	if req.Project != "" {
		return fmt.Sprintf("cloudcode-%s", req.Project)
	}
	return "gemini-default"
}

func (g geminiProvider) extractSystemPromptsFromReq(req *GeminiRequest) []string {
	if req.SystemInstruction == nil {
		return nil
	}

	var prompts []string
	for _, part := range req.SystemInstruction.Parts {
		if part.Text != "" {
			prompts = append(prompts, part.Text)
		}
	}

	if len(prompts) == 0 {
		return nil
	}
	return prompts
}

func (g geminiProvider) extractToolsFromReq(req *GeminiRequest) []ToolDef {
	if len(req.Tools) == 0 {
		return nil
	}

	var tools []ToolDef
	for _, t := range req.Tools {
		tools = append(tools, ToolDef{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.Parameters,
		})
	}
	return tools
}

func (g geminiProvider) ParseSSEStreamFrom(body []byte, startPos int) []TokenDelta {
	return g.ParseSSEStreamWithState(body, startPos, nil)
}

// ParseSSEStreamWithState parses Gemini SSE events incrementally while keeping
// cumulative token usage across chunk boundaries in state.
func (g geminiProvider) ParseSSEStreamWithState(body []byte, startPos int, state *StreamState) []TokenDelta {
	if startPos >= len(body) {
		return nil
	}

	if state == nil {
		state = &StreamState{}
	}

	remaining := string(body[startPos:])
	lines := strings.Split(remaining, "\n")

	var deltas []TokenDelta

	tryMergeDelta := func(newDelta TokenDelta) {
		deltas = mergeTokenDelta(deltas, newDelta, state.Usage)
	}

	// Some models (e.g. gpt-oss on Antigravity) send the final usage in a
	// separate frame after finishReason; fold it into the completion delta
	// emitted earlier in the same read when possible.
	updateCompletionUsage := func() {
		for i := len(deltas) - 1; i >= 0; i-- {
			if deltas[i].IsComplete {
				deltas[i].Usage = state.Usage
				return
			}
		}
	}

	// handleChunk processes one parsed response chunk (standard Gemini or
	// CloudCode). It reports whether the chunk was recognized (had any of the
	// response fields we care about).
	handleChunk := func(candidates []GeminiCandidate, promptFeedback *GeminiPromptFeedback, usageMeta *GeminiUsageMetadata) bool {
		if len(candidates) == 0 && promptFeedback == nil && usageMeta == nil {
			return false
		}
		if usageMeta != nil {
			state.Usage = geminiUsage(usageMeta)
			updateCompletionUsage()
		}

		for _, candidate := range candidates {
			for _, part := range candidate.Content.Parts {
				// Handle thinking content (thought: true from CloudCode)
				if part.Thought && part.Text != "" {
					tryMergeDelta(TokenDelta{
						Thinking: part.Text,
					})
				}

				// Handle text content (skip if thought: true was handled above)
				if !part.Thought && part.Text != "" {
					tryMergeDelta(TokenDelta{
						Text: part.Text,
					})
				}

				if part.FunctionCall != nil {
					tryMergeDelta(TokenDelta{
						ToolName: part.FunctionCall.Name,
						ToolID:   part.FunctionCall.ID,
						ToolData: geminiFunctionArgs(part.FunctionCall.Args),
					})
				}
			}

			// Handle completion
			if candidate.FinishReason != "" && candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
				stopReason := candidate.FinishReason
				if stopReason == "STOP" {
					stopReason = "stop"
				}
				tryMergeDelta(TokenDelta{
					Text:       "",
					IsComplete: true,
					StopReason: stopReason,
					Usage:      state.Usage,
				})
			}
		}

		if promptFeedback != nil && promptFeedback.BlockReason != "" {
			tryMergeDelta(TokenDelta{
				Text: fmt.Sprintf("[Blocked: %s]", promptFeedback.BlockReason),
			})
			tryMergeDelta(TokenDelta{
				IsComplete: true,
				StopReason: "blocked",
				Usage:      state.Usage,
			})
		}
		return true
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

		// First try standard Gemini format
		var chunk GeminiStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err == nil &&
			handleChunk(chunk.Candidates, chunk.PromptFeedback, chunk.UsageMetadata) {
			continue
		}

		// Try CloudCode format
		var cloudChunk CloudCodeStreamChunk
		if err := json.Unmarshal([]byte(data), &cloudChunk); err == nil &&
			handleChunk(cloudChunk.Response.Candidates, cloudChunk.Response.PromptFeedback, cloudChunk.Response.UsageMetadata) {
			continue
		}

		// Error frames arrive as data: {"error":{...}} with HTTP 200.
		if apiErr := parseGeminiError([]byte(data)); apiErr != nil {
			tryMergeDelta(TokenDelta{
				Text: fmt.Sprintf("[Error: %s] %s", apiErr.Type, apiErr.Message),
			})
			tryMergeDelta(TokenDelta{
				IsComplete: true,
				StopReason: "error",
				Usage:      state.Usage,
			})
		}
	}

	return deltas
}
