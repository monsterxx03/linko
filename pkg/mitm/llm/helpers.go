package llm

import (
	"encoding/json"
	"fmt"
	"strings"
)

// extractHeaderConversationID extracts a conversation ID from known session
// headers if present.
func extractHeaderConversationID(hostname string, headers map[string]string) (string, bool) {
	if sessionID, ok := headers["X-Tachi-Session-Id"]; ok && sessionID != "" {
		return fmt.Sprintf("tachi-%s", sessionID), true
	}
	if hostname == "opencode.ai" {
		if sessionID, ok := headers["X-Opencode-Session"]; ok && sessionID != "" {
			return fmt.Sprintf("opencode-%s", sessionID), true
		}
	}
	return "", false
}

// mergeTokenDelta folds newDelta into deltas by merging adjacent deltas of the
// same kind (text, thinking, completion metadata, or tool arguments).
func mergeTokenDelta(deltas []TokenDelta, newDelta TokenDelta, cumulativeUsage TokenUsage) []TokenDelta {
	if newDelta.Usage == (TokenUsage{}) {
		newDelta.Usage = cumulativeUsage
	}

	if len(deltas) == 0 {
		return append(deltas, newDelta)
	}

	last := &deltas[len(deltas)-1]

	if newDelta.Text != "" {
		last.Text += newDelta.Text
		return deltas
	}

	if newDelta.Thinking != "" {
		last.Thinking += newDelta.Thinking
		return deltas
	}

	if newDelta.IsComplete || newDelta.StopReason != "" {
		last.IsComplete = newDelta.IsComplete
		if newDelta.StopReason != "" {
			last.StopReason = newDelta.StopReason
		}
		if newDelta.Usage != (TokenUsage{}) {
			last.Usage = newDelta.Usage
		}
		return deltas
	}

	if newDelta.ToolData != "" && !last.IsComplete {
		sameTool := (newDelta.ToolID == "" || newDelta.ToolID == last.ToolID) &&
			(newDelta.ToolName == "" || newDelta.ToolName == last.ToolName)
		if sameTool && !strings.HasSuffix(last.ToolData, newDelta.ToolData) {
			last.ToolData += newDelta.ToolData
			return deltas
		}
	}

	return append(deltas, newDelta)
}

func extractToolResultContent(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if itemMap, ok := item.(map[string]any); ok {
				if text, ok := itemMap["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		if len(parts) > 0 {
			return parts[0]
		}
		// Fallback: marshal as JSON
		if jsonBytes, err := json.Marshal(c); err == nil {
			return string(jsonBytes)
		}
		return ""
	default:
		if jsonBytes, err := json.Marshal(c); err == nil {
			return string(jsonBytes)
		}
		return ""
	}
}

func convertAnthropicMessages(messages []AnthropicMessage) []LLMMessage {
	var result []LLMMessage
	for _, m := range messages {
		var contentParts []string
		var toolCalls []ToolCall
		var toolResults []ToolResult

		switch c := m.Content.(type) {
		case string:
			contentParts = []string{c}
		case []any:
			for _, item := range c {
				if itemMap, ok := item.(map[string]any); ok {
					itemType, _ := itemMap["type"].(string)
					switch itemType {
					case "text":
						if text, ok := itemMap["text"].(string); ok {
							contentParts = append(contentParts, text)
						}
					case "thinking":
						if thinking, ok := itemMap["thinking"].(string); ok {
							contentParts = append(contentParts, "[Thinking]\n"+thinking+"[/Thinking]")
						}
					case "redacted_thinking":
						if thinking, ok := itemMap["thinking"].(string); ok {
							contentParts = append(contentParts, "[Redacted Thinking]\n"+thinking+"[/Redacted Thinking]")
						}
					case "tool_use":
						id, _ := itemMap["id"].(string)
						name, _ := itemMap["name"].(string)
						input, _ := itemMap["input"].(map[string]any)
						inputJSON, _ := json.Marshal(input)
						toolCalls = append(toolCalls, ToolCall{
							ID:   id,
							Type: "function",
							Function: FunctionCall{
								Name:      name,
								Arguments: string(inputJSON),
							},
						})
					case "tool_result":
						toolUseID, _ := itemMap["tool_use_id"].(string)
						content := extractToolResultContent(itemMap["content"])
						// Extract to ToolResults field instead of contentParts
						toolResults = append(toolResults, ToolResult{
							ToolUseID: toolUseID,
							Content:   content,
						})
					}
				}
			}
		}

		result = append(result, LLMMessage{
			Role:        m.Role,
			Content:     contentParts,
			ToolCalls:   toolCalls,
			ToolResults: toolResults,
		})
	}
	return result
}

func convertGeminiMessages(contents []GeminiContent) []LLMMessage {
	var result []LLMMessage
	for _, c := range contents {
		var contentParts []string
		var thinkingParts []string
		var toolCalls []ToolCall
		var toolResults []ToolResult

		for _, part := range c.Parts {
			if part.Text != "" {
				if part.Thought {
					thinkingParts = append(thinkingParts, part.Text)
				} else {
					contentParts = append(contentParts, part.Text)
				}
			}

			// Handle function call (model calling a tool)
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

			// Handle function response (tool result from user)
			if part.FunctionResponse != nil {
				toolUseID := part.FunctionResponse.ID
				if toolUseID == "" {
					toolUseID = part.FunctionResponse.Name
				}
				toolResults = append(toolResults, ToolResult{
					ToolUseID: toolUseID,
					Content:   geminiFunctionResponseContent(part.FunctionResponse.Response),
				})
			}
		}

		// Determine role: Gemini uses "model" for assistant, "user" for user
		// If role is empty, default to "user"
		role := c.Role
		if role == "" {
			role = "user"
		}
		// Convert "model" to "assistant" for consistency
		if role == "model" {
			role = "assistant"
		}
		// Antigravity's CloudCode requests label functionResponse turns as
		// "model" too. A turn that only carries tool results is a tool/user
		// message; treating it as assistant makes it a blank bubble in the UI
		// (tool_results are only rendered for the user role).
		if role == "assistant" && len(toolResults) > 0 && len(toolCalls) == 0 &&
			len(contentParts) == 0 && len(thinkingParts) == 0 {
			role = "user"
		}

		result = append(result, LLMMessage{
			Role:        role,
			Content:     contentParts,
			Thinking:    strings.Join(thinkingParts, "\n"),
			ToolCalls:   toolCalls,
			ToolResults: toolResults,
		})
	}
	return result
}

// geminiFunctionResponseContent reads a tool result payload. Antigravity
// wraps it as {"output": "..."}; unwrap that single field for readability and
// fall back to JSON for any other shape.
func geminiFunctionResponseContent(response any) string {
	if response == nil {
		return ""
	}
	if m, ok := response.(map[string]any); ok && len(m) == 1 {
		if text, ok := m["output"].(string); ok {
			return text
		}
	}
	responseJSON, err := json.Marshal(response)
	if err != nil {
		return ""
	}
	return string(responseJSON)
}

func convertOpenAIMessages(messages []OpenAIMessage) []LLMMessage {
	var result []LLMMessage
	for _, m := range messages {
		var contentParts []string
		var toolCalls []ToolCall
		var toolResults []ToolResult

		switch c := m.Content.(type) {
		case string:
			contentParts = []string{c}
		case []any:
			for _, part := range c {
				if partMap, ok := part.(map[string]any); ok {
					partType, _ := partMap["type"].(string)
					switch partType {
					case "text":
						if text, ok := partMap["text"].(string); ok {
							contentParts = append(contentParts, text)
						}
					case "image_url":
						// Handle image content: extract URL or base64 data
						if imageURL, ok := partMap["image_url"].(map[string]any); ok {
							if url, ok := imageURL["url"].(string); ok {
								contentParts = append(contentParts, "[Image: "+url+"]")
							}
						}
					case "tool_use":
						// This is typically in assistant messages with tool_calls
						id, _ := partMap["id"].(string)
						name, _ := partMap["name"].(string)
						input, _ := partMap["input"].(map[string]any)
						inputJSON, _ := json.Marshal(input)
						toolCalls = append(toolCalls, ToolCall{
							ID:   id,
							Type: "function",
							Function: FunctionCall{
								Name:      name,
								Arguments: string(inputJSON),
							},
						})
					case "tool_result":
						toolUseID, _ := partMap["tool_use_id"].(string)
						content := extractToolResultContent(partMap["content"])
						toolResults = append(toolResults, ToolResult{
							ToolUseID: toolUseID,
							Content:   content,
						})
					}
				}
			}
		}

		// Handle ToolCalls at message level (from assistant messages)
		for _, tc := range m.ToolCalls {
			toolCalls = append(toolCalls, ToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}

		result = append(result, LLMMessage{
			Role:        m.Role,
			Content:     contentParts,
			Name:        m.Name,
			ToolCalls:   toolCalls,
			ToolResults: toolResults,
		})
	}
	return result
}
