package llm

import (
	"log/slog"
	"strings"
	"testing"
)

func TestOpenAIResponsesMatch(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	tests := []struct {
		name     string
		hostname string
		path     string
		want     bool
	}{
		{"official API", "api.openai.com", "/v1/responses", true},
		{"chatgpt codex", "chatgpt.com", "/backend-api/codex/responses", true},
		{"azure", "myres.openai.azure.com", "/openai/responses?api-version=2025-04-01-preview", true},
		{"self-hosted gateway", "llm.internal", "/v1/responses", true},
		{"response lookup path", "api.openai.com", "/v1/responses/resp_123", false},
		{"chat completions", "api.openai.com", "/v1/chat/completions", false},
		{"unrelated responses path on unknown host", "survey.example.com", "/api/responses", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := provider.Match(tt.hostname, tt.path, nil); got != tt.want {
				t.Errorf("Match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFindProviderResponses(t *testing.T) {
	provider := FindProvider("api.openai.com", "/v1/responses", []byte(`{"model":"gpt-4.1","input":"hi"}`), slog.Default())
	if _, ok := provider.(openaiResponsesProvider); !ok {
		t.Fatalf("FindProvider() = %T, want openaiResponsesProvider", provider)
	}

	chat := FindProvider("api.openai.com", "/v1/chat/completions", []byte(`{"model":"gpt-4"}`), slog.Default())
	if _, ok := chat.(openaiProvider); !ok {
		t.Fatalf("FindProvider(chat) = %T, want openaiProvider", chat)
	}
}

func TestOpenAIResponsesParseFullRequest(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	body := `{
		"model": "gpt-5-codex",
		"instructions": "You are Codex.",
		"input": [
			{"type": "message", "role": "developer", "content": [{"type": "input_text", "text": "Follow the repo rules."}]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Fix the bug"}, {"type": "input_image", "image_url": "https://example.com/a.png"}]},
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "thinking about the fix"}]},
			{"type": "function_call", "id": "fc_1", "call_id": "call_abc", "name": "shell", "arguments": "{\"cmd\":\"ls\"}"},
			{"type": "function_call_output", "call_id": "call_abc", "output": "main.go"},
			{"type": "message", "role": "user", "content": "thanks"}
		],
		"tools": [
			{"type": "function", "name": "shell", "description": "Run a command", "parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}}},
			{"type": "web_search"}
		]
	}`

	headers := map[string]string{"Session_id": "019be154-1c16-71c2-8759-c3314ed74fa9"}
	info, err := provider.ParseFullRequest("chatgpt.com", headers, []byte(body))
	if err != nil {
		t.Fatalf("ParseFullRequest() error = %v", err)
	}

	if info.Model != "gpt-5-codex" {
		t.Errorf("Model = %q, want gpt-5-codex", info.Model)
	}
	if info.ConversationID != "openai-019be154-1c16-71c2-8759-c3314ed74fa9" {
		t.Errorf("ConversationID = %q, want session header value", info.ConversationID)
	}
	if len(info.SystemPrompts) != 2 || info.SystemPrompts[0] != "You are Codex." || info.SystemPrompts[1] != "Follow the repo rules." {
		t.Errorf("SystemPrompts = %#v, want instructions + developer message", info.SystemPrompts)
	}
	if len(info.Tools) != 1 || info.Tools[0].Name != "shell" || info.Tools[0].Description != "Run a command" {
		t.Fatalf("Tools = %#v, want only named function tool", info.Tools)
	}
	if info.Tools[0].InputSchema["type"] != "object" {
		t.Errorf("Tool schema = %#v, want parameters passed through", info.Tools[0].InputSchema)
	}

	// developer, user, reasoning, function_call, function_call_output, user
	if len(info.Messages) != 6 {
		t.Fatalf("Messages len = %d, want 6: %#v", len(info.Messages), info.Messages)
	}
	if info.Messages[0].Role != "system" || info.Messages[0].Content[0] != "Follow the repo rules." {
		t.Errorf("Messages[0] = %#v, want system message", info.Messages[0])
	}
	if info.Messages[1].Role != "user" || len(info.Messages[1].Content) != 2 || info.Messages[1].Content[1] != "[Image: https://example.com/a.png]" {
		t.Errorf("Messages[1] = %#v, want user text + image", info.Messages[1])
	}
	if info.Messages[2].Thinking != "thinking about the fix" {
		t.Errorf("Messages[2] = %#v, want reasoning summary as thinking", info.Messages[2])
	}
	tc := info.Messages[3].ToolCalls
	if len(tc) != 1 || tc[0].ID != "call_abc" || tc[0].Function.Name != "shell" || tc[0].Function.Arguments != `{"cmd":"ls"}` {
		t.Errorf("Messages[3].ToolCalls = %#v, want call_abc shell", tc)
	}
	tr := info.Messages[4].ToolResults
	if len(tr) != 1 || tr[0].ToolUseID != "call_abc" || tr[0].Content != "main.go" {
		t.Errorf("Messages[4].ToolResults = %#v, want call_abc output", tr)
	}
	if info.Messages[5].Role != "user" || info.Messages[5].Content[0] != "thanks" {
		t.Errorf("Messages[5] = %#v, want last user message", info.Messages[5])
	}
}

func TestOpenAIResponsesParseFullRequestStringInput(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	info, err := provider.ParseFullRequest("api.openai.com", nil, []byte(`{"model":"gpt-4.1","input":"Hello"}`))
	if err != nil {
		t.Fatalf("ParseFullRequest() error = %v", err)
	}
	if len(info.Messages) != 1 || info.Messages[0].Role != "user" || info.Messages[0].Content[0] != "Hello" {
		t.Errorf("Messages = %#v, want single user message", info.Messages)
	}
	if info.ConversationID != "openai-responses-default" {
		t.Errorf("ConversationID = %q, want openai-responses-default", info.ConversationID)
	}
}

func TestOpenAIResponsesConversationID(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	tests := []struct {
		name    string
		headers map[string]string
		body    string
		want    string
	}{
		{
			name: "conversation field string",
			body: `{"model":"gpt-4.1","input":"hi","conversation":"conv_123"}`,
			want: "openai-conv_123",
		},
		{
			name: "conversation field object",
			body: `{"model":"gpt-4.1","input":"hi","conversation":{"id":"conv_456"}}`,
			want: "openai-conv_456",
		},
		{
			name:    "session header wins over conversation",
			headers: map[string]string{"session_id": "sess-1"},
			body:    `{"model":"gpt-4.1","input":"hi","conversation":"conv_123"}`,
			want:    "openai-sess-1",
		},
		{
			name: "prompt cache key fallback",
			body: `{"model":"gpt-4.1","input":"hi","prompt_cache_key":"cache-key-1"}`,
			want: "openai-5ad4a8", // first 6 hex chars of sha256("cache-key-1")
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := provider.ParseFullRequest("api.openai.com", tt.headers, []byte(tt.body))
			if err != nil {
				t.Fatalf("ParseFullRequest() error = %v", err)
			}
			if info.ConversationID != tt.want {
				t.Errorf("ConversationID = %q, want %q", info.ConversationID, tt.want)
			}
		})
	}
}

func TestOpenAIResponsesParseResponse(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	t.Run("text reasoning and tool call", func(t *testing.T) {
		body := `{
			"id": "resp_1",
			"object": "response",
			"status": "completed",
			"model": "gpt-5",
			"output": [
				{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "Need to check weather."}]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Let me check. "}, {"type": "output_text", "text": "One moment."}]},
				{"type": "function_call", "id": "fc_1", "call_id": "call_w1", "name": "get_weather", "arguments": "{\"city\":\"Beijing\"}"}
			],
			"usage": {"input_tokens": 36, "output_tokens": 87, "total_tokens": 123}
		}`
		resp, err := provider.ParseResponse("/v1/responses", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Content != "Let me check. One moment." {
			t.Errorf("Content = %q", resp.Content)
		}
		if resp.Thinking != "Need to check weather." {
			t.Errorf("Thinking = %q", resp.Thinking)
		}
		if resp.StopReason != "completed" {
			t.Errorf("StopReason = %q, want completed", resp.StopReason)
		}
		if resp.Usage.InputTokens != 36 || resp.Usage.OutputTokens != 87 {
			t.Errorf("Usage = %+v, want 36/87", resp.Usage)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_w1" || resp.ToolCalls[0].Function.Name != "get_weather" || resp.ToolCalls[0].Function.Arguments != `{"city":"Beijing"}` {
			t.Errorf("ToolCalls = %#v", resp.ToolCalls)
		}
	})

	t.Run("incomplete reason", func(t *testing.T) {
		body := `{"id":"resp_2","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`
		resp, err := provider.ParseResponse("/v1/responses", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.StopReason != "max_output_tokens" {
			t.Errorf("StopReason = %q, want max_output_tokens", resp.StopReason)
		}
	})

	t.Run("refusal", func(t *testing.T) {
		body := `{"id":"resp_3","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I can't help with that."}]}]}`
		resp, err := provider.ParseResponse("/v1/responses", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Content != "[Refusal] I can't help with that." {
			t.Errorf("Content = %q", resp.Content)
		}
	})

	t.Run("non-response body", func(t *testing.T) {
		body := `{"object":"list","data":[{"id":"resp_1"}]}`
		if _, err := provider.ParseResponse("/v1/responses", []byte(body)); err == nil {
			t.Error("ParseResponse() error = nil, want error for non-response body")
		}
	})

	t.Run("api error", func(t *testing.T) {
		body := `{"error":{"message":"Invalid model","type":"invalid_request_error","code":"model_not_found"}}`
		resp, err := provider.ParseResponse("/v1/responses", []byte(body))
		if err != nil {
			t.Fatalf("ParseResponse() error = %v", err)
		}
		if resp.Error == nil || resp.Error.Type != "model_not_found" || resp.Error.Message != "Invalid model" {
			t.Errorf("Error = %#v, want model_not_found", resp.Error)
		}
	})
}

func responsesSSEStream() string {
	return strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		``,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"delta":"Thinking "}`,
		``,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"delta":"hard."}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_w1","name":"get_weather","arguments":""}}`,
		``,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"city\":\""}`,
		``,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"Beijing\"}"}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":2,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":2,"content_index":0,"delta":"Hello"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":2,"content_index":0,"delta":" World"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":36,"output_tokens":87,"total_tokens":123}}}`,
		``,
	}, "\n")
}

func TestOpenAIResponsesParseSSEStream(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	deltas := provider.ParseSSEStreamFrom([]byte(responsesSSEStream()), 0)

	var text, thinking strings.Builder
	var toolNames, toolIDs, toolData []string
	completed := false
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

	if text.String() != "Hello World" {
		t.Errorf("text = %q, want Hello World", text.String())
	}
	if thinking.String() != "Thinking hard." {
		t.Errorf("thinking = %q, want Thinking hard.", thinking.String())
	}
	if len(toolNames) != 1 || toolNames[0] != "get_weather" {
		t.Errorf("toolNames = %v, want [get_weather]", toolNames)
	}
	if len(toolData) != 1 || toolData[0] != `{"city":"Beijing"}` {
		t.Errorf("toolData = %v, want merged arguments", toolData)
	}
	for _, id := range toolIDs {
		if id != "call_w1" {
			t.Errorf("toolID = %q, want call_w1", id)
		}
	}
	if !completed || stopReason != "completed" {
		t.Errorf("completed = %v stopReason = %q, want completed", completed, stopReason)
	}
	if usage.InputTokens != 36 || usage.OutputTokens != 87 {
		t.Errorf("usage = %+v, want 36/87", usage)
	}
}

func TestOpenAIResponsesParseSSEStreamAcrossChunks(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}
	state := &StreamState{}

	stream := []byte(responsesSSEStream())
	// Split between the two tool argument deltas and before response.completed,
	// always at line boundaries the way the inspector feeds the parser.
	beijingLine := strings.Index(string(stream), "\"delta\":\"Beijing")
	firstCut := strings.LastIndex(string(stream[:beijingLine]), "event: response.function_call_arguments.delta")
	secondCut := strings.Index(string(stream), "event: response.completed")
	if beijingLine < 0 || firstCut < 0 || secondCut < 0 {
		t.Fatalf("test stream not shaped as expected")
	}

	_ = provider.ParseSSEStreamWithState(stream[:firstCut], 0, state)

	// Second chunk starts after the tool call was announced but before the argument deltas finish.
	deltas2 := provider.ParseSSEStreamWithState(stream[:secondCut], firstCut, state)
	foundArgs := false
	for _, d := range deltas2 {
		if d.ToolData == `Beijing"}` {
			foundArgs = true
			if d.ToolID != "call_w1" {
				t.Errorf("argument delta ToolID = %q, want call_w1 carried in state", d.ToolID)
			}
		}
		if d.IsComplete {
			t.Errorf("chunk before completion must not be complete: %+v", d)
		}
	}
	if !foundArgs {
		t.Errorf("chunk 2 deltas = %+v, want remaining tool argument", deltas2)
	}

	deltas3 := provider.ParseSSEStreamWithState(stream, secondCut, state)
	completed := false
	for _, d := range deltas3 {
		if d.IsComplete {
			completed = true
			if d.Usage.InputTokens != 36 || d.Usage.OutputTokens != 87 {
				t.Errorf("final usage = %+v, want 36/87", d.Usage)
			}
			if d.StopReason != "completed" {
				t.Errorf("StopReason = %q, want completed", d.StopReason)
			}
		}
	}
	if !completed {
		t.Errorf("chunk 3 deltas = %+v, want completion", deltas3)
	}
	if state.Usage.InputTokens != 36 || state.Usage.OutputTokens != 87 {
		t.Errorf("state usage = %+v, want 36/87", state.Usage)
	}
}

func TestOpenAIResponsesParseSSEStreamFailed(t *testing.T) {
	provider := openaiResponsesProvider{logger: slog.Default()}

	stream := strings.Join([]string{
		`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"boom"}}}`,
		``,
	}, "\n")

	deltas := provider.ParseSSEStreamFrom([]byte(stream), 0)
	var text strings.Builder
	var completed bool
	for _, d := range deltas {
		text.WriteString(d.Text)
		if d.IsComplete {
			completed = true
			if d.StopReason != "failed" {
				t.Errorf("StopReason = %q, want failed", d.StopReason)
			}
		}
	}
	if text.String() != "[Error: server_error] boom" {
		t.Errorf("error text = %q", text.String())
	}
	if !completed {
		t.Errorf("deltas = %+v, want completion", deltas)
	}
}
