package record

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/monsterxx03/linko/pkg/mitm"
	"github.com/monsterxx03/linko/pkg/mitm/llm"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestLoadRecordingRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.linko.jsonl")
	w, err := NewFileWriter(path, false)
	if err != nil {
		t.Fatalf("NewFileWriter: %v", err)
	}
	traffic := mitm.TrafficEvent{
		ID:       "c1-1",
		Hostname: "api.example.com",
		Request: &mitm.HTTPRequest{
			Method: "POST",
			URL:    "/v1/messages",
			Host:   "api.example.com",
			Body:   `{"hello":"world"}`,
		},
		Response: &mitm.HTTPResponse{StatusCode: 200, Status: "OK", Body: "ok"},
	}
	if err := w.WriteEvent(ChannelTraffic, "traffic", mustJSON(t, traffic)); err != nil {
		t.Fatalf("WriteEvent traffic: %v", err)
	}
	msg := llm.LLMMessageEvent{
		ID:             "m1",
		Timestamp:      time.Now(),
		ConversationID: "conv-1",
		RequestID:      "c1-1",
		Message:        llm.LLMMessage{Role: "user", Content: []string{"hi"}},
	}
	if err := w.WriteEvent(ChannelLLM, "llm_message", mustJSON(t, msg)); err != nil {
		t.Fatalf("WriteEvent llm: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rec, err := LoadRecording(path)
	if err != nil {
		t.Fatalf("LoadRecording: %v", err)
	}
	if rec.Meta.Version != FormatVersion || rec.Meta.Masked {
		t.Fatalf("unexpected meta: %+v", rec.Meta)
	}
	if len(rec.Events) != 2 {
		t.Fatalf("events = %d, want 2", len(rec.Events))
	}
	entries := rec.Traffic()
	if len(entries) != 1 || entries[0].Hostname != "api.example.com" {
		t.Fatalf("unexpected traffic: %+v", entries)
	}
	convs := rec.Conversations()
	if len(convs) != 1 || len(convs[0].Messages) != 1 || convs[0].Messages[0].Role != "user" {
		t.Fatalf("unexpected conversations: %+v", convs)
	}
}

func TestLoadRecordingRequiresMeta(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.linko.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"event","offset_ms":0,"channel":"traffic","event":"traffic","data":{}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRecording(path); err == nil {
		t.Fatal("expected error for recording without meta line")
	}
}

func TestTrafficMergeKeepsLatestResponse(t *testing.T) {
	events := []RecordedEvent{
		{
			OffsetMs: 0, Channel: ChannelTraffic, Event: "traffic",
			Data: mustJSON(t, mitm.TrafficEvent{
				ID: "c-1", Hostname: "api.foo.com",
				Request:  &mitm.HTTPRequest{Method: "POST", URL: "/v1/messages", Host: "api.foo.com"},
				Response: &mitm.HTTPResponse{StatusCode: 200, Body: "first"},
			}),
		},
		{
			OffsetMs: 150, Channel: ChannelTraffic, Event: "traffic",
			Data: mustJSON(t, mitm.TrafficEvent{
				ID:       "c-1",
				Response: &mitm.HTTPResponse{StatusCode: 200, Body: "second", Latency: 42},
			}),
		},
		{
			OffsetMs: 200, Channel: ChannelTraffic, Event: "traffic",
			Data: mustJSON(t, mitm.TrafficEvent{
				ID: "c-2", Hostname: "api.bar.com",
				Request:  &mitm.HTTPRequest{Method: "GET", URL: "/x", Host: "api.bar.com"},
				Response: &mitm.HTTPResponse{StatusCode: 404, Body: "nope"},
			}),
		},
	}
	rec := &Recording{Meta: MetaLine{Type: "meta", Version: FormatVersion}, Events: events}

	entries := rec.Traffic()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	e := entries[0]
	if e.Request == nil || e.Request.Method != "POST" {
		t.Fatalf("request lost during merge: %+v", e.Request)
	}
	if e.Response == nil || e.Response.Body != "second" || e.Response.Latency != 42 {
		t.Fatalf("latest response not kept: %+v", e.Response)
	}
	if e.Events != 2 || e.LastOffsetMs != 150 {
		t.Fatalf("events=%d last=%d, want 2/150", e.Events, e.LastOffsetMs)
	}
}

func TestConversationReconstruction(t *testing.T) {
	streamID := "c-1"
	events := []RecordedEvent{
		{OffsetMs: 0, Channel: ChannelLLM, Event: "llm_message", Data: mustJSON(t, llm.LLMMessageEvent{
			ID: "u1", ConversationID: "conv-1", RequestID: "c-1",
			Message: llm.LLMMessage{Role: "user", Content: []string{"hello"}, System: []string{"sys"}},
		})},
		{OffsetMs: 10, Channel: ChannelLLM, Event: "conversation", Data: mustJSON(t, llm.ConversationUpdateEvent{
			ConversationID: "conv-1", Status: "streaming", Model: "claude-test",
		})},
		{OffsetMs: 20, Channel: ChannelLLM, Event: "llm_token", Data: mustJSON(t, llm.LLMTokenEvent{
			ID: streamID, ConversationID: "conv-1", Delta: "hel", ToolName: "bash", ToolID: "t1",
		})},
		{OffsetMs: 30, Channel: ChannelLLM, Event: "llm_token", Data: mustJSON(t, llm.LLMTokenEvent{
			ID: streamID, ConversationID: "conv-1", ToolData: `{"cmd":"ls"}`,
		})},
		{OffsetMs: 40, Channel: ChannelLLM, Event: "llm_token", Data: mustJSON(t, llm.LLMTokenEvent{
			ID: streamID, ConversationID: "conv-1", Delta: "lo", IsComplete: true, TotalTokens: 55,
		})},
		{OffsetMs: 50, Channel: ChannelLLM, Event: "llm_message", Data: mustJSON(t, llm.LLMMessageEvent{
			ID: streamID, ConversationID: "conv-1", RequestID: streamID,
			Message: llm.LLMMessage{
				Role:    "assistant",
				Content: []string{"hello"},
				ToolCalls: []llm.ToolCall{
					{ID: "t1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"cmd":"ls"}`}},
				},
			},
			TokenCount: 12, TotalTokens: 55,
		})},
		{OffsetMs: 60, Channel: ChannelLLM, Event: "conversation", Data: mustJSON(t, llm.ConversationUpdateEvent{
			ConversationID: "conv-1", Status: "complete", TotalTokens: 55,
		})},
		// Mid-stream capture: only token deltas, no final message event.
		{OffsetMs: 70, Channel: ChannelLLM, Event: "llm_token", Data: mustJSON(t, llm.LLMTokenEvent{
			ID: "c-2", ConversationID: "conv-2", Delta: "partial",
		})},
	}
	rec := &Recording{Meta: MetaLine{Type: "meta", Version: FormatVersion}, Events: events}

	convs := rec.Conversations()
	if len(convs) != 2 {
		t.Fatalf("conversations = %d, want 2", len(convs))
	}
	c := convs[0]
	if c.ID != "conv-1" || c.Model != "claude-test" || c.Status != "complete" || c.TotalTokens != 55 {
		t.Fatalf("unexpected conversation: %+v", c)
	}
	if len(c.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(c.Messages))
	}
	if c.Messages[0].Role != "user" || len(c.Messages[0].System) != 1 {
		t.Fatalf("unexpected user message: %+v", c.Messages[0])
	}
	assistant := c.Messages[1]
	if assistant.InProgress {
		t.Errorf("completed assistant message still InProgress")
	}
	if len(assistant.Content) != 1 || assistant.Content[0] != "hello" {
		t.Errorf("assistant content = %v, want [hello]", assistant.Content)
	}
	if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].Function.Name != "bash" ||
		assistant.ToolCalls[0].Function.Arguments != `{"cmd":"ls"}` {
		t.Errorf("assistant tool calls = %+v", assistant.ToolCalls)
	}
	if assistant.Tokens != 12 {
		t.Errorf("assistant tokens = %d, want 12", assistant.Tokens)
	}
	if c.DurationMs() != 60 {
		t.Errorf("duration = %d, want 60", c.DurationMs())
	}

	partial := convs[1]
	if len(partial.Messages) != 1 || !partial.Messages[0].InProgress {
		t.Fatalf("partial stream message not marked InProgress: %+v", partial.Messages)
	}
	if partial.Messages[0].Content[0] != "partial" {
		t.Errorf("partial content = %v, want [partial]", partial.Messages[0].Content)
	}
}

func TestFilterMatching(t *testing.T) {
	rec := &Recording{Meta: MetaLine{Type: "meta", Version: FormatVersion}, Events: []RecordedEvent{
		{OffsetMs: 100, Channel: ChannelTraffic, Event: "traffic", Data: mustJSON(t, mitm.TrafficEvent{
			ID: "a", Hostname: "api.anthropic.com",
			Request:  &mitm.HTTPRequest{Method: "POST", URL: "/v1/messages", Body: `{"model":"claude"}`},
			Response: &mitm.HTTPResponse{StatusCode: 200, Body: "ok"},
		})},
		{OffsetMs: 2000, Channel: ChannelTraffic, Event: "traffic", Data: mustJSON(t, mitm.TrafficEvent{
			ID: "b", Hostname: "api.openai.com",
			Request:  &mitm.HTTPRequest{Method: "POST", URL: "/v1/chat/completions", Body: `{"error":"rate limit"}`},
			Response: &mitm.HTTPResponse{StatusCode: 429, Body: "too many requests"},
		})},
		{OffsetMs: 3000, Channel: ChannelTraffic, Event: "traffic", Data: mustJSON(t, mitm.TrafficEvent{
			ID: "c", Hostname: "sub.api.openai.com",
			Request:  &mitm.HTTPRequest{Method: "GET", URL: "/v1/models"},
			Response: &mitm.HTTPResponse{StatusCode: 500, Body: "boom"},
		})},
	}}
	entries := rec.Traffic()

	check := func(name string, f *Filter, wantIDs ...string) {
		t.Helper()
		var got []string
		for _, e := range entries {
			if f.MatchTraffic(e) {
				got = append(got, e.ID)
			}
		}
		if len(got) != len(wantIDs) {
			t.Fatalf("%s: got %v, want %v", name, got, wantIDs)
		}
		for i := range got {
			if got[i] != wantIDs[i] {
				t.Fatalf("%s: got %v, want %v", name, got, wantIDs)
			}
		}
	}

	check("host exact", &Filter{Hosts: []string{"api.anthropic.com"}}, "a")
	check("host wildcard", &Filter{Hosts: []string{"*.openai.com"}}, "b", "c")
	check("method", &Filter{Methods: []string{"get"}}, "c")
	check("status class", &Filter{Statuses: []string{"4xx", "5xx"}}, "b", "c")
	check("status exact", &Filter{Statuses: []string{"429"}}, "b")
	check("path regexp", &Filter{Path: regexp.MustCompile(`/v1/chat`)}, "b")
	check("grep body", &Filter{Grep: "rate limit"}, "b")
	check("grep header/host", &Filter{Grep: "anthropic"}, "a")
	since := int64(1500)
	check("since", &Filter{SinceMs: &since}, "b", "c")
	until := int64(1500)
	check("until", &Filter{UntilMs: &until}, "a")
	check("combined", &Filter{Hosts: []string{"*.openai.com"}, Methods: []string{"POST"}}, "b")
}

func TestStatsAndOverview(t *testing.T) {
	rec := &Recording{Meta: MetaLine{Type: "meta", Version: FormatVersion}, Events: []RecordedEvent{
		{OffsetMs: 0, Channel: ChannelTraffic, Event: "traffic", Data: mustJSON(t, mitm.TrafficEvent{
			ID: "a", Hostname: "api.anthropic.com",
			Request:  &mitm.HTTPRequest{Method: "POST", URL: "/v1/messages"},
			Response: &mitm.HTTPResponse{StatusCode: 200},
		})},
		{OffsetMs: 10, Channel: ChannelTraffic, Event: "traffic", Data: mustJSON(t, mitm.TrafficEvent{
			ID: "b", Hostname: "api.openai.com",
			Request:  &mitm.HTTPRequest{Method: "POST", URL: "/v1/chat"},
			Response: &mitm.HTTPResponse{StatusCode: 429},
		})},
		{OffsetMs: 20, Channel: ChannelLLM, Event: "conversation", Data: mustJSON(t, llm.ConversationUpdateEvent{
			ConversationID: "conv-1", Status: "complete", TotalTokens: 100, Model: "claude-test",
		})},
		{OffsetMs: 30, Channel: ChannelLLM, Event: "llm_message", Data: mustJSON(t, llm.LLMMessageEvent{
			ID: "m1", ConversationID: "conv-1", Message: llm.LLMMessage{Role: "user", Content: []string{"hi"}},
		})},
	}}
	rec.Path = "/tmp/example.linko.jsonl"

	st := rec.Stats(nil)
	if st.Requests != 2 || st.Conversations != 1 || st.Messages != 1 || st.TotalTokens != 100 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.StatusClasses["2xx"] != 1 || st.StatusClasses["4xx"] != 1 {
		t.Fatalf("status classes = %v", st.StatusClasses)
	}
	if st.Models["claude-test"] != 1 {
		t.Fatalf("models = %v", st.Models)
	}
	if len(st.Hosts) != 2 {
		t.Fatalf("hosts = %+v", st.Hosts)
	}

	filtered := rec.Stats(&Filter{Statuses: []string{"4xx"}})
	if filtered.Requests != 1 || filtered.Hosts[0].Host != "api.openai.com" {
		t.Fatalf("filtered stats = %+v", filtered)
	}

	overview := rec.Conversations()[0].Overview()
	if overview.MessageCount != 1 || overview.Model != "claude-test" || overview.DurationMs != 10 {
		t.Fatalf("overview = %+v", overview)
	}
}

func TestTruncateBodyUTF8(t *testing.T) {
	s := "你好世界"
	out, truncated := TruncateBody(s, 7) // 7 lands inside the second rune (3-byte runes)
	if !truncated {
		t.Fatal("expected truncated")
	}
	if out != "你好" {
		t.Fatalf("truncated = %q, want %q", out, "你好")
	}
	if out, truncated := TruncateBody(s, 0); truncated || out != s {
		t.Fatalf("max=0 should not truncate: %q %v", out, truncated)
	}
}

func TestValidateStatusPattern(t *testing.T) {
	for _, ok := range []string{"200", "429", "4xx", "5XX"} {
		if err := ValidateStatusPattern(ok); err != nil {
			t.Errorf("ValidateStatusPattern(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "4x", "600", "abc", "4xxx"} {
		if err := ValidateStatusPattern(bad); err == nil {
			t.Errorf("ValidateStatusPattern(%q) = nil, want error", bad)
		}
	}
}
