package record

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/monsterxx03/linko/pkg/mitm"
	"github.com/monsterxx03/linko/pkg/mitm/llm"
)

// Recording is a parsed .linko.jsonl file: the meta line plus every recorded
// timeline event in file order.
type Recording struct {
	Path   string
	Meta   MetaLine
	Events []RecordedEvent
}

// RecordedEvent is one event line from a recording.
type RecordedEvent struct {
	OffsetMs int64
	Channel  string
	Event    string
	Data     json.RawMessage
}

// LoadRecording parses a .linko.jsonl file. The first non-empty line must be
// the meta line; event payloads are kept raw and decoded on demand.
func LoadRecording(filePath string) (*Recording, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	rec := &Recording{Path: filePath}
	reader := bufio.NewReaderSize(f, 64*1024)

	haveMeta := false
	lineNo := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("read %s: %w", filePath, readErr)
		}
		lineNo++
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			if errors.Is(readErr, io.EOF) {
				break
			}
			continue
		}

		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
			return nil, fmt.Errorf("%s:%d: invalid JSON line: %w", filePath, lineNo, err)
		}

		switch envelope.Type {
		case "meta":
			var meta MetaLine
			if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
				return nil, fmt.Errorf("%s:%d: invalid meta line: %w", filePath, lineNo, err)
			}
			rec.Meta = meta
			haveMeta = true
		case "event":
			var ev EventLine
			if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
				return nil, fmt.Errorf("%s:%d: invalid event line: %w", filePath, lineNo, err)
			}
			rec.Events = append(rec.Events, RecordedEvent{
				OffsetMs: ev.OffsetMs,
				Channel:  ev.Channel,
				Event:    ev.Event,
				Data:     ev.Data,
			})
		default:
			return nil, fmt.Errorf("%s:%d: unknown line type %q", filePath, lineNo, envelope.Type)
		}

		if errors.Is(readErr, io.EOF) {
			break
		}
	}

	if !haveMeta {
		return nil, fmt.Errorf("%s: not a linko recording (missing meta line)", filePath)
	}
	return rec, nil
}

// TrafficEntry is one merged request/response pair. Streaming responses emit
// several traffic events with the same ID; the latest response snapshot and
// the first request are kept, matching how the UI merges events.
type TrafficEntry struct {
	ID           string
	Hostname     string
	OffsetMs     int64
	LastOffsetMs int64
	ConnectionID string
	RequestID    string
	Request      *mitm.HTTPRequest
	Response     *mitm.HTTPResponse
	Events       int
}

// Traffic returns merged traffic entries in first-seen order.
func (r *Recording) Traffic() []*TrafficEntry {
	var order []*TrafficEntry
	byID := make(map[string]*TrafficEntry)

	for _, ev := range r.Events {
		if ev.Channel != ChannelTraffic {
			continue
		}
		var te mitm.TrafficEvent
		if err := json.Unmarshal(ev.Data, &te); err != nil {
			continue
		}
		id := te.ID
		if id == "" {
			id = te.RequestID
		}
		if id == "" {
			id = fmt.Sprintf("event-%d", ev.OffsetMs)
		}

		entry, ok := byID[id]
		if !ok {
			entry = &TrafficEntry{ID: id, OffsetMs: ev.OffsetMs}
			byID[id] = entry
			order = append(order, entry)
		}
		entry.LastOffsetMs = ev.OffsetMs
		entry.Events++
		if te.Hostname != "" {
			entry.Hostname = te.Hostname
		}
		if te.ConnectionID != "" {
			entry.ConnectionID = te.ConnectionID
		}
		if te.RequestID != "" {
			entry.RequestID = te.RequestID
		}
		if te.Request != nil {
			entry.Request = te.Request
		}
		if te.Response != nil {
			entry.Response = te.Response
		}
	}

	for _, entry := range order {
		if entry.Hostname == "" && entry.Request != nil {
			entry.Hostname = entry.Request.Host
		}
	}
	return order
}

// Conversation is a reconstructed LLM conversation.
type Conversation struct {
	ID            string                 `json:"id"`
	Model         string                 `json:"model,omitempty"`
	Status        string                 `json:"status,omitempty"`
	TotalTokens   int                    `json:"total_tokens,omitempty"`
	StartOffsetMs int64                  `json:"start_offset_ms"`
	EndOffsetMs   int64                  `json:"end_offset_ms"`
	Messages      []*ConversationMessage `json:"messages"`
}

// DurationMs is the time span between the first and last event of the
// conversation.
func (c *Conversation) DurationMs() int64 {
	return max(c.EndOffsetMs-c.StartOffsetMs, 0)
}

// ConversationOverview is the compact summary of a conversation.
type ConversationOverview struct {
	ID            string `json:"id"`
	Model         string `json:"model,omitempty"`
	Status        string `json:"status,omitempty"`
	MessageCount  int    `json:"message_count"`
	TotalTokens   int    `json:"total_tokens,omitempty"`
	StartOffsetMs int64  `json:"start_offset_ms"`
	EndOffsetMs   int64  `json:"end_offset_ms"`
	DurationMs    int64  `json:"duration_ms"`
}

// Overview returns the summary view of the conversation.
func (c *Conversation) Overview() ConversationOverview {
	return ConversationOverview{
		ID:            c.ID,
		Model:         c.Model,
		Status:        c.Status,
		MessageCount:  len(c.Messages),
		TotalTokens:   c.TotalTokens,
		StartOffsetMs: c.StartOffsetMs,
		EndOffsetMs:   c.EndOffsetMs,
		DurationMs:    c.DurationMs(),
	}
}

// ConversationMessage is one message of a reconstructed conversation. Messages
// synthesized from streaming token deltas whose final message event was never
// recorded keep InProgress set.
type ConversationMessage struct {
	ID          string           `json:"id"`
	RequestID   string           `json:"request_id,omitempty"`
	Role        string           `json:"role"`
	Name        string           `json:"name,omitempty"`
	OffsetMs    int64            `json:"offset_ms"`
	Content     []string         `json:"content,omitempty"`
	Thinking    string           `json:"thinking,omitempty"`
	ToolCalls   []llm.ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []llm.ToolResult `json:"tool_results,omitempty"`
	System      []string         `json:"system,omitempty"`
	Tokens      int              `json:"tokens,omitempty"`
	InProgress  bool             `json:"in_progress,omitempty"`
}

// Conversations reconstructs LLM conversations from the llm channel.
//
// Message events carry the final text of every message (the streaming
// completion message is published with the full accumulated content), so the
// conversation is built from llm_message events. Token deltas are folded in
// so a stream cut off before its final message still shows what arrived.
func (r *Recording) Conversations() []*Conversation {
	type builder struct {
		conv  *Conversation
		byMsg map[string]*ConversationMessage
	}
	builders := make(map[string]*builder)
	var order []*builder

	ensure := func(id string, offset int64) *builder {
		if b, ok := builders[id]; ok {
			return b
		}
		b := &builder{
			conv:  &Conversation{ID: id, StartOffsetMs: offset, EndOffsetMs: offset},
			byMsg: make(map[string]*ConversationMessage),
		}
		builders[id] = b
		order = append(order, b)
		return b
	}

	for _, ev := range r.Events {
		if ev.Channel != ChannelLLM {
			continue
		}
		switch ev.Event {
		case "llm_message":
			var me llm.LLMMessageEvent
			if err := json.Unmarshal(ev.Data, &me); err != nil || me.ConversationID == "" {
				continue
			}
			b := ensure(me.ConversationID, ev.OffsetMs)
			b.conv.EndOffsetMs = max(b.conv.EndOffsetMs, ev.OffsetMs)
			if me.Model != "" {
				b.conv.Model = me.Model
			}
			b.conv.TotalTokens = max(b.conv.TotalTokens, me.TotalTokens)

			msgID := me.ID
			if msgID == "" {
				msgID = fmt.Sprintf("message-%d", ev.OffsetMs)
			}
			msg, ok := b.byMsg[msgID]
			if !ok {
				msg = &ConversationMessage{ID: msgID, OffsetMs: ev.OffsetMs}
				b.byMsg[msgID] = msg
				b.conv.Messages = append(b.conv.Messages, msg)
			}
			mergeMessageEvent(msg, &me)

		case "llm_token":
			var te llm.LLMTokenEvent
			if err := json.Unmarshal(ev.Data, &te); err != nil || te.ConversationID == "" {
				continue
			}
			b := ensure(te.ConversationID, ev.OffsetMs)
			b.conv.EndOffsetMs = max(b.conv.EndOffsetMs, ev.OffsetMs)
			b.conv.TotalTokens = max(b.conv.TotalTokens, te.TotalTokens)

			msgID := te.ID
			if msgID == "" {
				msgID = fmt.Sprintf("stream-%d", ev.OffsetMs)
			}
			msg, ok := b.byMsg[msgID]
			if !ok {
				msg = &ConversationMessage{
					ID:         msgID,
					RequestID:  te.ID,
					Role:       "assistant",
					OffsetMs:   ev.OffsetMs,
					Content:    []string{""},
					InProgress: true,
				}
				b.byMsg[msgID] = msg
				b.conv.Messages = append(b.conv.Messages, msg)
			}
			mergeTokenEvent(msg, &te)

		case "conversation":
			var ce llm.ConversationUpdateEvent
			if err := json.Unmarshal(ev.Data, &ce); err != nil || ce.ConversationID == "" {
				continue
			}
			b := ensure(ce.ConversationID, ev.OffsetMs)
			b.conv.EndOffsetMs = max(b.conv.EndOffsetMs, ev.OffsetMs)
			if ce.Model != "" {
				b.conv.Model = ce.Model
			}
			if ce.Status != "" {
				b.conv.Status = ce.Status
			}
			b.conv.TotalTokens = max(b.conv.TotalTokens, ce.TotalTokens)

		default:
			// llm_error events reach the llm channel under the name "traffic".
			if ev.Event != "traffic" {
				continue
			}
			var le struct {
				ConversationID string `json:"conversation_id"`
			}
			if err := json.Unmarshal(ev.Data, &le); err != nil || le.ConversationID == "" {
				continue
			}
			b := ensure(le.ConversationID, ev.OffsetMs)
			b.conv.EndOffsetMs = max(b.conv.EndOffsetMs, ev.OffsetMs)
			b.conv.Status = "error"
		}
	}

	convs := make([]*Conversation, 0, len(order))
	for _, b := range order {
		convs = append(convs, b.conv)
	}
	return convs
}

func mergeMessageEvent(msg *ConversationMessage, me *llm.LLMMessageEvent) {
	if me.RequestID != "" {
		msg.RequestID = me.RequestID
	}
	if me.Message.Role != "" {
		msg.Role = me.Message.Role
	}
	if hasNonEmptyString(me.Message.Content) {
		msg.Content = me.Message.Content
	}
	if me.Message.Thinking != "" {
		msg.Thinking = me.Message.Thinking
	}
	if me.Message.Name != "" {
		msg.Name = me.Message.Name
	}
	if len(me.Message.ToolCalls) > 0 {
		msg.ToolCalls = me.Message.ToolCalls
	}
	if len(me.Message.ToolResults) > 0 {
		msg.ToolResults = me.Message.ToolResults
	}
	if len(me.Message.System) > 0 {
		msg.System = me.Message.System
	}
	if me.TokenCount > 0 {
		msg.Tokens = me.TokenCount
	}
	msg.InProgress = false
}

func mergeTokenEvent(msg *ConversationMessage, te *llm.LLMTokenEvent) {
	if te.ToolName != "" || te.ToolData != "" || te.ToolID != "" {
		mergeToolDelta(msg, te)
	} else if te.Delta != "" {
		if len(msg.Content) == 0 {
			msg.Content = []string{""}
		}
		last := len(msg.Content) - 1
		msg.Content[last] += te.Delta
	}
	if te.Thinking != "" {
		msg.Thinking += te.Thinking
	}
	if te.TokenCount > 0 {
		msg.Tokens = te.TokenCount
	}
	if te.IsComplete {
		msg.InProgress = false
	}
}

// mergeToolDelta folds one streaming tool delta into the message's tool calls,
// mirroring how the LLM inspector accumulates streamed tool calls.
func mergeToolDelta(msg *ConversationMessage, te *llm.LLMTokenEvent) {
	var cur *llm.ToolCall
	if te.ToolID != "" {
		for i := range msg.ToolCalls {
			if msg.ToolCalls[i].ID == te.ToolID {
				cur = &msg.ToolCalls[i]
				break
			}
		}
	} else if len(msg.ToolCalls) > 0 {
		cur = &msg.ToolCalls[len(msg.ToolCalls)-1]
	}

	if cur == nil && (te.ToolName != "" || te.ToolID != "") {
		msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
			ID:   te.ToolID,
			Type: "function",
		})
		cur = &msg.ToolCalls[len(msg.ToolCalls)-1]
	}
	if cur == nil {
		return
	}
	if te.ToolName != "" && cur.Function.Name == "" {
		cur.Function.Name = te.ToolName
	}
	if te.ToolData != "" {
		cur.Function.Arguments += te.ToolData
	}
}

func hasNonEmptyString(values []string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// Filter selects traffic entries or conversations. Empty fields match
// everything; WhenMs/UntilMs are offsets in milliseconds since the recording
// origin (UntilMs is inclusive).
type Filter struct {
	Hosts    []string
	Methods  []string
	Statuses []string
	Path     *regexp.Regexp
	Grep     string
	SinceMs  *int64
	UntilMs  *int64
}

// HasTrafficOnlyFilters reports whether any filter that only applies to HTTP
// traffic (host/method/status/path) is set.
func (f *Filter) HasTrafficOnlyFilters() bool {
	if f == nil {
		return false
	}
	return len(f.Hosts) > 0 || len(f.Methods) > 0 || len(f.Statuses) > 0 || f.Path != nil
}

func (f *Filter) inWindow(offsetMs int64) bool {
	if f == nil {
		return true
	}
	if f.SinceMs != nil && offsetMs < *f.SinceMs {
		return false
	}
	if f.UntilMs != nil && offsetMs > *f.UntilMs {
		return false
	}
	return true
}

// MatchTraffic reports whether the entry matches all filters.
func (f *Filter) MatchTraffic(e *TrafficEntry) bool {
	if f == nil {
		return true
	}
	if !f.inWindow(e.OffsetMs) {
		return false
	}
	if !matchHostPatterns(f.Hosts, trafficHost(e)) {
		return false
	}
	if len(f.Methods) > 0 {
		if e.Request == nil || !matchFoldAny(f.Methods, e.Request.Method) {
			return false
		}
	}
	if len(f.Statuses) > 0 {
		if e.Response == nil || !matchStatusPatterns(f.Statuses, e.Response.StatusCode) {
			return false
		}
	}
	if f.Path != nil {
		if e.Request == nil || !f.Path.MatchString(e.Request.URL) {
			return false
		}
	}
	if f.Grep != "" && !strings.Contains(strings.ToLower(trafficSearchText(e)), f.Grep) {
		return false
	}
	return true
}

// MatchConversation reports whether the whole conversation matches the
// conversation-relevant filters (grep and time window).
func (f *Filter) MatchConversation(c *Conversation) bool {
	if f == nil {
		return true
	}
	if f.SinceMs != nil && c.EndOffsetMs < *f.SinceMs {
		return false
	}
	if f.UntilMs != nil && c.StartOffsetMs > *f.UntilMs {
		return false
	}
	if f.Grep != "" {
		if strings.Contains(strings.ToLower(c.ID+" "+c.Model), f.Grep) {
			return true
		}
		for _, m := range c.Messages {
			if strings.Contains(strings.ToLower(messageSearchText(m)), f.Grep) {
				return true
			}
		}
		return false
	}
	return true
}

// MatchMessage reports whether one message matches the message-level filters
// (grep and time window) used when rendering a single conversation.
func (f *Filter) MatchMessage(m *ConversationMessage) bool {
	if f == nil {
		return true
	}
	if !f.inWindow(m.OffsetMs) {
		return false
	}
	if f.Grep != "" && !strings.Contains(strings.ToLower(messageSearchText(m)), f.Grep) {
		return false
	}
	return true
}

func trafficHost(e *TrafficEntry) string {
	if e.Hostname != "" {
		return e.Hostname
	}
	if e.Request != nil {
		return e.Request.Host
	}
	return ""
}

func trafficSearchText(e *TrafficEntry) string {
	var b strings.Builder
	b.WriteString(e.Hostname)
	if e.Request != nil {
		b.WriteByte('\n')
		b.WriteString(e.Request.Method)
		b.WriteByte(' ')
		b.WriteString(e.Request.URL)
		b.WriteByte(' ')
		b.WriteString(e.Request.Host)
		b.WriteByte(' ')
		b.WriteString(e.Request.Body)
		for k, v := range e.Request.Headers {
			b.WriteByte('\n')
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
		}
	}
	if e.Response != nil {
		b.WriteByte('\n')
		b.WriteString(e.Response.Status)
		b.WriteByte(' ')
		b.WriteString(e.Response.Body)
		for k, v := range e.Response.Headers {
			b.WriteByte('\n')
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
		}
	}
	return b.String()
}

func messageSearchText(m *ConversationMessage) string {
	var b strings.Builder
	b.WriteString(m.Role)
	b.WriteByte(' ')
	b.WriteString(m.Name)
	b.WriteString(m.Thinking)
	for _, c := range m.Content {
		b.WriteByte('\n')
		b.WriteString(c)
	}
	for _, c := range m.ToolCalls {
		b.WriteByte('\n')
		b.WriteString(c.Function.Name)
		b.WriteByte(' ')
		b.WriteString(c.Function.Arguments)
	}
	for _, r := range m.ToolResults {
		b.WriteByte('\n')
		b.WriteString(r.Content)
	}
	for _, s := range m.System {
		b.WriteByte('\n')
		b.WriteString(s)
	}
	return b.String()
}

func matchFoldAny(patterns []string, value string) bool {
	for _, p := range patterns {
		if strings.EqualFold(strings.TrimSpace(p), value) {
			return true
		}
	}
	return false
}

// matchHostPatterns matches a host against whitelist-style patterns: exact
// names, "*.example.com" suffix wildcards, or path.Match globs.
func matchHostPatterns(patterns []string, host string) bool {
	if len(patterns) == 0 {
		return true
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, raw := range patterns {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == h {
			return true
		}
		if base, ok := strings.CutPrefix(p, "*."); ok {
			if strings.HasSuffix(h, "."+base) {
				return true
			}
			continue
		}
		if matched, err := path.Match(p, h); err == nil && matched {
			return true
		}
	}
	return false
}

// matchStatusPatterns matches a status code against exact codes ("429") or
// classes ("4xx").
func matchStatusPatterns(patterns []string, code int) bool {
	for _, raw := range patterns {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if len(p) == 3 && p[1:] == "xx" && p[0] >= '1' && p[0] <= '5' {
			if code/100 == int(p[0]-'0') {
				return true
			}
			continue
		}
		if n, err := strconv.Atoi(p); err == nil && n == code {
			return true
		}
	}
	return false
}

// HostStat is the per-host request count.
type HostStat struct {
	Host     string `json:"host"`
	Requests int    `json:"requests"`
}

// Stats is the aggregated view of a recording, optionally narrowed by Filter.
type Stats struct {
	File          string         `json:"file"`
	Version       int            `json:"version"`
	StartedAt     time.Time      `json:"started_at"`
	Masked        bool           `json:"masked"`
	EventsTotal   int            `json:"events_total"`
	Requests      int            `json:"requests"`
	Hosts         []HostStat     `json:"hosts,omitempty"`
	StatusCodes   map[string]int `json:"status_codes,omitempty"`
	StatusClasses map[string]int `json:"status_classes,omitempty"`
	Conversations int            `json:"conversations"`
	Messages      int            `json:"messages"`
	TotalTokens   int            `json:"total_tokens,omitempty"`
	Models        map[string]int `json:"models,omitempty"`
}

// Stats aggregates traffic and conversations matched by filter.
func (r *Recording) Stats(f *Filter) *Stats {
	st := &Stats{
		File:          r.Path,
		Version:       r.Meta.Version,
		StartedAt:     r.Meta.StartedAt,
		Masked:        r.Meta.Masked,
		EventsTotal:   len(r.Events),
		StatusCodes:   make(map[string]int),
		StatusClasses: make(map[string]int),
		Models:        make(map[string]int),
	}

	hostCounts := make(map[string]int)
	for _, e := range r.Traffic() {
		if !f.MatchTraffic(e) {
			continue
		}
		st.Requests++
		host := trafficHost(e)
		if host == "" {
			host = "-"
		}
		hostCounts[host]++
		if e.Response != nil {
			st.StatusCodes[strconv.Itoa(e.Response.StatusCode)]++
			st.StatusClasses[statusClass(e.Response.StatusCode)]++
		}
	}
	for host, n := range hostCounts {
		st.Hosts = append(st.Hosts, HostStat{Host: host, Requests: n})
	}
	sort.Slice(st.Hosts, func(i, j int) bool {
		if st.Hosts[i].Requests != st.Hosts[j].Requests {
			return st.Hosts[i].Requests > st.Hosts[j].Requests
		}
		return st.Hosts[i].Host < st.Hosts[j].Host
	})

	for _, c := range r.Conversations() {
		if !f.MatchConversation(c) {
			continue
		}
		st.Conversations++
		st.Messages += len(c.Messages)
		st.TotalTokens += c.TotalTokens
		if c.Model != "" {
			st.Models[c.Model]++
		}
	}
	if len(st.StatusCodes) == 0 {
		st.StatusCodes = nil
	}
	if len(st.StatusClasses) == 0 {
		st.StatusClasses = nil
	}
	if len(st.Models) == 0 {
		st.Models = nil
	}
	return st
}

func statusClass(code int) string {
	c := code / 100
	if c >= 1 && c <= 5 {
		return fmt.Sprintf("%dxx", c)
	}
	return "other"
}

// TruncateBody cuts s to at most max bytes without splitting a UTF-8 rune.
// max <= 0 disables truncation.
func TruncateBody(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// ValidateStatusPattern checks a status filter token: a 3-digit code or a
// class like "4xx".
func ValidateStatusPattern(raw string) error {
	p := strings.ToLower(strings.TrimSpace(raw))
	if len(p) == 3 && p[0] >= '1' && p[0] <= '5' {
		if p[1:] == "xx" {
			return nil
		}
		if _, err := strconv.Atoi(p); err == nil {
			return nil
		}
	}
	return fmt.Errorf("invalid status filter %q (want a code like 429 or a class like 4xx)", raw)
}
