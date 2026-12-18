package llm

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestGeminiMatch(t *testing.T) {
	provider := geminiProvider{}

	tests := []struct {
		name     string
		hostname string
		path     string
		body     []byte
		want     bool
	}{
		{
			name:     "Google Generative Language API",
			hostname: "generativelanguage.googleapis.com",
			path:     "/v1beta/models/gemini-1.5-flash:generateContent",
			body:     nil,
			want:     true,
		},
		{
			name:     "Non-matching hostname",
			hostname: "api.openai.com",
			path:     "/v1/chat/completions",
			body:     nil,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := provider.Match(tt.hostname, tt.path, tt.body)
			if got != tt.want {
				t.Errorf("Match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGeminiParseResponse(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	response := GeminiResponse{
		Candidates: []GeminiCandidate{
			{
				Content: GeminiContent{
					Parts: []GeminiPart{
						{Text: "Hello, world!"},
					},
				},
				FinishReason: "STOP",
				Index:        0,
			},
		},
		UsageMetadata: &GeminiUsageMetadata{
			PromptTokenCount:     10,
			CandidatesTokenCount: 5,
			TotalTokenCount:      15,
		},
	}

	body, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("failed to marshal response: %v", err)
	}

	result, err := provider.ParseResponse("/v1/models/gemini-1.5-flash:generateContent", body)
	if err != nil {
		t.Fatalf("ParseResponse() error = %v", err)
	}

	if result.Content != "Hello, world!" {
		t.Errorf("Content = %v, want 'Hello, world!'", result.Content)
	}

	if result.StopReason != "stop" {
		t.Errorf("StopReason = %v, want 'stop'", result.StopReason)
	}

	if result.Usage.InputTokens != 10 {
		t.Errorf("InputTokens = %v, want 10", result.Usage.InputTokens)
	}

	if result.Usage.OutputTokens != 5 {
		t.Errorf("OutputTokens = %v, want 5", result.Usage.OutputTokens)
	}
}

func TestGeminiParseFullRequest(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	request := GeminiRequest{
		Model: "gemini-1.5-flash",
		Contents: []GeminiContent{
			{
				Role: "user",
				Parts: []GeminiPart{
					{Text: "Hello"},
				},
			},
		},
		SystemInstruction: &GeminiContent{
			Parts: []GeminiPart{
				{Text: "You are a helpful assistant."},
			},
		},
	}

	body, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("failed to marshal request: %v", err)
	}

	info, err := provider.ParseFullRequest("", nil, body)
	if err != nil {
		t.Fatalf("ParseFullRequest() error = %v", err)
	}

	if info.Model != "gemini-1.5-flash" {
		t.Errorf("Model = %v, want 'gemini-1.5-flash'", info.Model)
	}

	if len(info.Messages) != 1 {
		t.Errorf("Messages length = %v, want 1", len(info.Messages))
	}

	if info.Messages[0].Role != "user" {
		t.Errorf("Message role = %v, want 'user'", info.Messages[0].Role)
	}

	if len(info.SystemPrompts) != 1 {
		t.Errorf("SystemPrompts length = %v, want 1", len(info.SystemPrompts))
	}

	if info.SystemPrompts[0] != "You are a helpful assistant." {
		t.Errorf("SystemPrompt = %v, want 'You are a helpful assistant.'", info.SystemPrompts[0])
	}
}

func TestGeminiParseSSEStream(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	// Simulate SSE stream data
	sseData := `data: {"candidates": [{"content": {"parts": [{"text": "Hello"}],"role": "model"},"finishReason": "STOP","index": 0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}
`

	deltas := provider.ParseSSEStreamFrom([]byte(sseData), 0)
	if len(deltas) == 0 {
		t.Fatal("expected deltas, got none")
	}

	// First delta should be text
	if deltas[0].Text != "Hello" {
		t.Errorf("First delta text = %v, want 'Hello'", deltas[0].Text)
	}

	// Last delta should be complete
	lastDelta := deltas[len(deltas)-1]
	if !lastDelta.IsComplete {
		t.Error("Expected last delta to be complete")
	}

	if lastDelta.StopReason != "stop" {
		t.Errorf("StopReason = %v, want 'stop'", lastDelta.StopReason)
	}
}

func testLogger() *slog.Logger {
	return slog.Default()
}

func TestGeminiMatchAntigravityHosts(t *testing.T) {
	provider := geminiProvider{}

	tests := []struct {
		name     string
		hostname string
		path     string
		want     bool
	}{
		{"daily cloudcode", "daily-cloudcode-pa.googleapis.com", "/v1internal:streamGenerateContent?alt=sse", true},
		{"cloudcode", "cloudcode-pa.googleapis.com", "/v1internal:streamGenerateContent", true},
		{"sandbox", "daily-cloudcode-pa.sandbox.googleapis.com", "/v1internal:streamGenerateContent?alt=sse", true},
		{"enterprise", "businessaicode.googleapis.com", "/v1internal:streamGenerateContent?alt=sse", true},
		{"cloudcode non-generation path", "daily-cloudcode-pa.googleapis.com", "/v1internal:loadCodeAssist", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := provider.Match(tt.hostname, tt.path, nil); got != tt.want {
				t.Errorf("Match() = %v, want %v", got, tt.want)
			}
		})
	}
}

const antigravityAgentRequestBody = `{
	"project": "aicode-consumers",
	"requestId": "agent/53efa26d-e7bf-4580-afed-bc45783b5f3f/1791960442660/663640d0-171d-487e-aec5-59495bcd5264/1",
	"request": {
		"contents": [
			{"role": "user", "parts": [{"text": "Fix the bug"}]},
			{"role": "model", "parts": [
				{"thought": true, "text": "Let me look around."},
				{"functionCall": {"name": "run_command", "args": {"CommandLine": "ls"}, "id": "call_1"}}
			]},
			{"role": "model", "parts": [
				{"functionResponse": {"id": "call_1", "name": "run_command", "response": {"output": "main.go\n"}}}
			]}
		],
		"systemInstruction": {"role": "user", "parts": [{"text": "<identity>agent</identity>"}]},
		"tools": [
			{"functionDeclarations": [{"name": "run_command", "description": "Run a command", "parameters": {"type": "OBJECT", "properties": {"CommandLine": {"type": "STRING"}}}}]},
			{"googleSearch": {}}
		],
		"labels": {
			"cascade_id": "53efa26d-e7bf-4580-afed-bc45783b5f3f",
			"root_cascade_id": "53efa26d-e7bf-4580-afed-bc45783b5f3f",
			"trajectory_id": "663640d0-171d-487e-aec5-59495bcd5264"
		}
	},
	"model": "gemini-4-argon-medium",
	"userAgent": "antigravity",
	"requestType": "agent"
}`

func TestGeminiAntigravityParseFullRequest(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	info, err := provider.ParseFullRequest("daily-cloudcode-pa.googleapis.com", nil, []byte(antigravityAgentRequestBody))
	if err != nil {
		t.Fatalf("ParseFullRequest() error = %v", err)
	}
	if info.Skip {
		t.Fatal("Skip = true, want false for requestType agent")
	}
	if info.ConversationID != "cloudcode-53efa26d-e7bf-4580-afed-bc45783b5f3f" {
		t.Errorf("ConversationID = %q, want labels.cascade_id", info.ConversationID)
	}
	if info.Model != "gemini-4-argon-medium" {
		t.Errorf("Model = %q, want gemini-4-argon-medium", info.Model)
	}
	if len(info.SystemPrompts) != 1 || info.SystemPrompts[0] != "<identity>agent</identity>" {
		t.Errorf("SystemPrompts = %#v", info.SystemPrompts)
	}
	if len(info.Tools) != 1 || info.Tools[0].Name != "run_command" || info.Tools[0].InputSchema["type"] != "OBJECT" {
		t.Fatalf("Tools = %#v, want run_command with parameters schema", info.Tools)
	}
	if len(info.Messages) != 3 {
		t.Fatalf("Messages len = %d, want 3: %#v", len(info.Messages), info.Messages)
	}
	if info.Messages[0].Role != "user" || info.Messages[0].Content[0] != "Fix the bug" {
		t.Errorf("Messages[0] = %#v", info.Messages[0])
	}
	assistant := info.Messages[1]
	if assistant.Role != "assistant" || assistant.Thinking != "Let me look around." {
		t.Errorf("Messages[1] = %#v, want assistant thinking", assistant)
	}
	if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call_1" ||
		assistant.ToolCalls[0].Function.Name != "run_command" || assistant.ToolCalls[0].Function.Arguments != `{"CommandLine":"ls"}` {
		t.Errorf("Messages[1].ToolCalls = %#v", assistant.ToolCalls)
	}
	toolMsg := info.Messages[2]
	if toolMsg.Role != "user" {
		t.Errorf("Messages[2].Role = %q, want user for functionResponse-only turn", toolMsg.Role)
	}
	if len(toolMsg.ToolResults) != 1 || toolMsg.ToolResults[0].ToolUseID != "call_1" || toolMsg.ToolResults[0].Content != "main.go\n" {
		t.Errorf("Messages[2].ToolResults = %#v, want call_1 with unwrapped output", toolMsg.ToolResults)
	}
}

func TestGeminiCloudCodeConversationIDFallbacks(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "requestId agent prefix",
			body: `{"model":"gemini-4-argon","requestId":"agent/abc-123/1791960442660/traj/1","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			want: "cloudcode-abc-123",
		},
		{
			name: "project only (older Gemini CLI)",
			body: `{"model":"gemini-2.5-pro","project":"my-proj","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			want: "cloudcode-my-proj",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := provider.ParseFullRequest("daily-cloudcode-pa.googleapis.com", nil, []byte(tt.body))
			if err != nil {
				t.Fatalf("ParseFullRequest() error = %v", err)
			}
			if info.ConversationID != tt.want {
				t.Errorf("ConversationID = %q, want %q", info.ConversationID, tt.want)
			}
		})
	}
}

func TestGeminiAntigravityIgnoredRequestTypes(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	for _, requestType := range []string{"checkpoint", "tab", "image_gen"} {
		t.Run(requestType, func(t *testing.T) {
			body := `{"model":"gemini-4-argon","requestType":"` + requestType + `","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
			info, err := provider.ParseFullRequest("daily-cloudcode-pa.googleapis.com", nil, []byte(body))
			if err != nil {
				t.Fatalf("ParseFullRequest() error = %v", err)
			}
			if !info.Skip {
				t.Errorf("Skip = false for requestType %s, want true", requestType)
			}
		})
	}
}

func TestGeminiAntigravityParseResponse(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	t.Run("nested response with thinking and tool call", func(t *testing.T) {
		body := `{"response":{
			"candidates":[{
				"content":{"role":"model","parts":[
					{"thought":true,"text":"Need to check."},
					{"text":"Hello"},
					{"functionCall":{"name":"run_command","args":{"CommandLine":"ls"},"id":"call_515971"}}
				]},
				"finishReason":"STOP"
			}],
			"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120},
			"modelVersion":"gemini-4-argon"
		},"traceId":"0123456789abcdef","metadata":{}}`
		resp, err := provider.ParseResponse("/v1internal:streamGenerateContent", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Content != "Hello" {
			t.Errorf("Content = %q, want Hello", resp.Content)
		}
		if resp.Thinking != "Need to check." {
			t.Errorf("Thinking = %q", resp.Thinking)
		}
		if resp.StopReason != "stop" || resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 20 {
			t.Errorf("stop/usage = %q %+v", resp.StopReason, resp.Usage)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_515971" || resp.ToolCalls[0].Function.Arguments != `{"CommandLine":"ls"}` {
			t.Errorf("ToolCalls = %#v", resp.ToolCalls)
		}
	})

	t.Run("api error body", func(t *testing.T) {
		body := `{"error":{"code":403,"message":"User location is not supported","status":"PERMISSION_DENIED"}}`
		resp, err := provider.ParseResponse("/v1internal:streamGenerateContent", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Error == nil || resp.Error.Type != "PERMISSION_DENIED" || resp.Error.Message != "User location is not supported" {
			t.Errorf("Error = %#v", resp.Error)
		}
	})

	t.Run("plain text block", func(t *testing.T) {
		body := `This version of Antigravity is no longer supported. Please download and install the latest version.`
		resp, err := provider.ParseResponse("/v1internal:streamGenerateContent", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Error == nil || resp.Error.Message != body {
			t.Errorf("Error = %#v, want plain text message", resp.Error)
		}
	})

	t.Run("prompt feedback block", func(t *testing.T) {
		body := `{"response":{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":16,"totalTokenCount":16}}}`
		resp, err := provider.ParseResponse("/v1internal:streamGenerateContent", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Content != "[Blocked: PROHIBITED_CONTENT]" {
			t.Errorf("Content = %q", resp.Content)
		}
		if resp.Usage.InputTokens != 16 {
			t.Errorf("InputTokens = %d, want 16", resp.Usage.InputTokens)
		}
	})
}

func TestGeminiAntigravityParseSSEStream(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	stream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Checking "}]}}],"usageMetadata":{"promptTokenCount":12367,"candidatesTokenCount":1,"totalTokenCount":12368}},"traceId":"abc","metadata":{}}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"the command."},{"text":"OK"}]}}],"usageMetadata":{"promptTokenCount":12367,"candidatesTokenCount":2,"totalTokenCount":12369}},"traceId":"abc","metadata":{}}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_command","args":{"CommandLine":"echo hello"},"id":"call_515971"}}]}}],"usageMetadata":{"promptTokenCount":12367,"candidatesTokenCount":70,"totalTokenCount":12437}},"traceId":"abc","metadata":{}}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":70,"totalTokenCount":12437,"thoughtsTokenCount":100}},"traceId":"abc","metadata":{}}
`

	deltas := provider.ParseSSEStreamFrom([]byte(stream), 0)

	var text, thinking strings.Builder
	var toolNames, toolIDs, toolData []string
	var completed bool
	var stopReason string
	var usage TokenUsage
	for _, d := range deltas {
		text.WriteString(d.Text)
		thinking.WriteString(d.Thinking)
		if d.ToolName != "" {
			toolNames = append(toolNames, d.ToolName)
		}
		if d.ToolID != "" {
			toolIDs = append(toolIDs, d.ToolID)
		}
		if d.ToolData != "" {
			toolData = append(toolData, d.ToolData)
		}
		if d.IsComplete {
			completed = true
			stopReason = d.StopReason
			usage = d.Usage
		}
	}

	if thinking.String() != "Checking the command." {
		t.Errorf("thinking = %q", thinking.String())
	}
	if text.String() != "OK" {
		t.Errorf("text = %q, want OK", text.String())
	}
	if len(toolNames) != 1 || toolNames[0] != "run_command" ||
		len(toolIDs) != 1 || toolIDs[0] != "call_515971" ||
		len(toolData) != 1 || toolData[0] != `{"CommandLine":"echo hello"}` {
		t.Errorf("tool deltas = names %v ids %v data %v", toolNames, toolIDs, toolData)
	}
	if !completed || stopReason != "stop" {
		t.Errorf("completed = %v, stopReason = %q", completed, stopReason)
	}
	// promptTokenCount omitted on the final frame -> total(12437) - candidates(70) - thoughts(100)
	if usage.InputTokens != 12267 || usage.OutputTokens != 70 {
		t.Errorf("usage = %+v, want 12267/70", usage)
	}
}

func TestGeminiAntigravityParseSSEStreamError(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	stream := `data: {"error":{"code":403,"message":"User location is not supported","status":"PERMISSION_DENIED"}}
`
	deltas := provider.ParseSSEStreamFrom([]byte(stream), 0)
	var text strings.Builder
	var completed bool
	var stopReason string
	for _, d := range deltas {
		text.WriteString(d.Text)
		if d.IsComplete {
			completed = true
			stopReason = d.StopReason
		}
	}
	if text.String() != "[Error: PERMISSION_DENIED] User location is not supported" {
		t.Errorf("text = %q", text.String())
	}
	if !completed || stopReason != "error" {
		t.Errorf("completed = %v stopReason = %q, want error", completed, stopReason)
	}
}

func TestGeminiAntigravityUsageFrameAfterFinish(t *testing.T) {
	provider := geminiProvider{logger: testLogger()}

	stream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}]}}

data: {"response":{"usageMetadata":{"promptTokenCount":10177,"candidatesTokenCount":30,"totalTokenCount":10207}}}
`
	deltas := provider.ParseSSEStreamFrom([]byte(stream), 0)
	if len(deltas) == 0 {
		t.Fatal("no deltas")
	}
	last := deltas[len(deltas)-1]
	if !last.IsComplete || last.StopReason != "stop" {
		t.Fatalf("last delta = %+v, want completion", last)
	}
	if last.Usage.InputTokens != 10177 || last.Usage.OutputTokens != 30 {
		t.Errorf("completion usage = %+v, want 10177/30", last.Usage)
	}
}
