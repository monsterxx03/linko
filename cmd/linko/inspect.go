package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/monsterxx03/linko/pkg/admin"
	"github.com/monsterxx03/linko/pkg/mitm/llm"
	"github.com/monsterxx03/linko/pkg/record"
	"github.com/spf13/cobra"
)

var (
	inspectJSON           bool
	inspectWeb            bool
	inspectWebAddr        string
	inspectNoOpen         bool
	inspectConversations  bool
	inspectConversationID string
	inspectEventID        string
	inspectStats          bool
	inspectHosts          string
	inspectMethods        string
	inspectStatuses       string
	inspectPath           string
	inspectGrep           string
	inspectSince          string
	inspectUntil          string
	inspectMaxBody        int
)

var inspectCmd = &cobra.Command{
	Use:   "inspect <file.linko.jsonl>",
	Short: "Inspect a .linko.jsonl recording offline",
	Long: `Inspect reads a .linko.jsonl recording and prints a compact, filterable view of
it without needing a running linko proxy.

Modes:
  (default)               one line per merged HTTP request
  --web                   start a read-only local web UI to view the recording
  --event <id>            full request/response headers and body of one request
  --conversations         list reconstructed LLM conversations
  --conversation <id>     full messages of one LLM conversation
  --stats                 aggregate counts by host, status, model, tokens

Filters (all CLI modes; HTTP-only filters do not apply to LLM modes):
  --host, --method, --status, --path, --grep, --since, --until

Bodies and message content are truncated to --max-body bytes (0 = unlimited).`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runInspect,
}

func init() {
	inspectCmd.Flags().BoolVar(&inspectJSON, "json", false, "Print structured JSON output")
	inspectCmd.Flags().BoolVar(&inspectWeb, "web", false, "Start a read-only local web UI to view the recording (no proxy/sudo)")
	inspectCmd.Flags().StringVar(&inspectWebAddr, "addr", "", "Listen address for --web (default 127.0.0.1:9810, falls back to a free port if busy)")
	inspectCmd.Flags().BoolVar(&inspectNoOpen, "no-open", false, "Do not automatically open the browser when using --web")
	inspectCmd.Flags().BoolVar(&inspectConversations, "conversations", false, "List LLM conversations")
	inspectCmd.Flags().StringVar(&inspectConversationID, "conversation", "", "Print one LLM conversation's messages")
	inspectCmd.Flags().StringVar(&inspectEventID, "event", "", "Print full details of one request by event ID")
	inspectCmd.Flags().BoolVar(&inspectStats, "stats", false, "Print aggregate statistics")
	inspectCmd.Flags().StringVar(&inspectHosts, "host", "", "Comma-separated host filter (supports *.example.com)")
	inspectCmd.Flags().StringVar(&inspectMethods, "method", "", "Comma-separated HTTP method filter (e.g. GET,POST)")
	inspectCmd.Flags().StringVar(&inspectStatuses, "status", "", "Comma-separated status filter (e.g. 200,4xx,5xx)")
	inspectCmd.Flags().StringVar(&inspectPath, "path", "", "Request path regular expression")
	inspectCmd.Flags().StringVar(&inspectGrep, "grep", "", "Case-insensitive text search in URL, headers, bodies and messages")
	inspectCmd.Flags().StringVar(&inspectSince, "since", "", "Only events at or after this offset (e.g. 2s or 500ms)")
	inspectCmd.Flags().StringVar(&inspectUntil, "until", "", "Only events at or before this offset (e.g. 10s)")
	inspectCmd.Flags().IntVar(&inspectMaxBody, "max-body", 4096, "Max bytes shown per body or message content (0 = unlimited)")
}

func runInspect(cmd *cobra.Command, args []string) error {
	if inspectMaxBody < 0 {
		return errors.New("--max-body must be >= 0")
	}
	modes := 0
	for _, set := range []bool{inspectWeb, inspectConversations, inspectConversationID != "", inspectEventID != "", inspectStats} {
		if set {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("use only one of --web, --conversations, --conversation, --event, --stats")
	}
	if inspectWeb && inspectJSON {
		return errors.New("--web cannot be combined with --json")
	}
	if inspectWeb && hasAnyInspectFilter() {
		return errors.New("--web displays the full recording; filter directly in the web UI")
	}

	filter, err := buildInspectFilter()
	if err != nil {
		return err
	}

	rec, err := record.LoadRecording(args[0])
	if err != nil {
		return err
	}

	if inspectWeb {
		return runInspectWeb(args[0])
	}

	llmMode := inspectConversations || inspectConversationID != ""
	if llmMode && filter.HasTrafficOnlyFilters() {
		return errors.New("--host, --method, --status and --path only apply to HTTP traffic; LLM views support --grep, --since and --until")
	}

	switch {
	case inspectEventID != "":
		return inspectEvent(rec, inspectEventID)
	case inspectConversations:
		return inspectConversationList(rec, filter)
	case inspectConversationID != "":
		return inspectConversationDetail(rec, inspectConversationID, filter)
	case inspectStats:
		return inspectStatsView(rec, filter)
	default:
		return inspectTrafficList(rec, filter)
	}
}

func hasAnyInspectFilter() bool {
	return inspectHosts != "" || inspectMethods != "" || inspectStatuses != "" ||
		inspectPath != "" || inspectGrep != "" || inspectSince != "" || inspectUntil != ""
}

func runInspectWeb(recordingPath string) error {
	srv := admin.NewInspectServer(inspectWebAddr, recordingPath)
	if err := srv.Start(); err != nil {
		return err
	}
	defer srv.Stop()

	url := srv.URL()
	fmt.Printf("Inspect UI (read-only): %s\n", url)
	fmt.Printf("Recording: %s\n", recordingPath)
	fmt.Println("Press Ctrl+C to stop")

	if !inspectNoOpen {
		openBrowser(url)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	return nil
}

func openBrowser(url string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", url).Start()
	case "linux":
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return
		}
		_ = exec.Command("xdg-open", url).Start()
	}
}

func buildInspectFilter() (*record.Filter, error) {
	f := &record.Filter{
		Hosts:   splitCSV(inspectHosts),
		Methods: splitCSV(inspectMethods),
		Grep:    strings.ToLower(strings.TrimSpace(inspectGrep)),
	}
	for _, s := range splitCSV(inspectStatuses) {
		if err := record.ValidateStatusPattern(s); err != nil {
			return nil, err
		}
		f.Statuses = append(f.Statuses, strings.ToLower(s))
	}
	if inspectPath != "" {
		re, err := regexp.Compile(inspectPath)
		if err != nil {
			return nil, fmt.Errorf("invalid --path regexp: %w", err)
		}
		f.Path = re
	}
	if inspectSince != "" {
		ms, err := parseOffset(inspectSince)
		if err != nil {
			return nil, fmt.Errorf("invalid --since: %w", err)
		}
		f.SinceMs = &ms
	}
	if inspectUntil != "" {
		ms, err := parseOffset(inspectUntil)
		if err != nil {
			return nil, fmt.Errorf("invalid --until: %w", err)
		}
		f.UntilMs = &ms
	}
	if f.SinceMs != nil && f.UntilMs != nil && *f.SinceMs > *f.UntilMs {
		return nil, errors.New("--since must not be greater than --until")
	}
	return f, nil
}

// parseOffset parses a recording offset: a Go duration ("2s", "500ms") or a
// bare number of milliseconds.
func parseOffset(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if d, err := time.ParseDuration(s); err == nil {
		if d < 0 {
			return 0, fmt.Errorf("offset must be >= 0: %q", s)
		}
		return d.Milliseconds(), nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("offset must be >= 0: %q", s)
		}
		return n, nil
	}
	return 0, fmt.Errorf("cannot parse %q as a duration or millisecond count", s)
}

// ---- traffic list ----

type trafficListItem struct {
	ID            string `json:"id"`
	OffsetMs      int64  `json:"offset_ms"`
	Host          string `json:"host,omitempty"`
	Method        string `json:"method,omitempty"`
	Path          string `json:"path,omitempty"`
	StatusCode    int    `json:"status_code,omitempty"`
	ContentType   string `json:"content_type,omitempty"`
	RequestBytes  int    `json:"request_bytes,omitempty"`
	ResponseBytes int    `json:"response_bytes,omitempty"`
	LatencyMs     int64  `json:"latency_ms,omitempty"`
}

type trafficListOutput struct {
	File     string            `json:"file"`
	Masked   bool              `json:"masked"`
	Count    int               `json:"count"`
	Requests []trafficListItem `json:"requests"`
}

func inspectTrafficList(rec *record.Recording, filter *record.Filter) error {
	var items []trafficListItem
	for _, e := range rec.Traffic() {
		if !filter.MatchTraffic(e) {
			continue
		}
		items = append(items, toTrafficListItem(e))
	}
	if inspectJSON {
		return writeJSON(trafficListOutput{
			File:     rec.Path,
			Masked:   rec.Meta.Masked,
			Count:    len(items),
			Requests: items,
		})
	}
	if len(items) == 0 {
		fmt.Println("no matching requests")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "OFFSET\tMETHOD\tTARGET\tSTATUS\tLATENCY\tSIZE\tID")
	for _, e := range trafficEntriesFor(rec, filter) {
		status := "-"
		if e.Response != nil {
			status = strconv.Itoa(e.Response.StatusCode)
		}
		latency := "-"
		if e.Response != nil && e.Response.Latency > 0 {
			latency = formatDur(e.Response.Latency)
		}
		size := "-"
		if n := responseBytes(e); n > 0 {
			size = formatSize(n)
		}
		method := "-"
		if e.Request != nil && e.Request.Method != "" {
			method = e.Request.Method
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatOffset(e.OffsetMs), method, trafficTarget(e), status, latency, size, e.ID)
	}
	return tw.Flush()
}

func trafficEntriesFor(rec *record.Recording, filter *record.Filter) []*record.TrafficEntry {
	var out []*record.TrafficEntry
	for _, e := range rec.Traffic() {
		if filter.MatchTraffic(e) {
			out = append(out, e)
		}
	}
	return out
}

func toTrafficListItem(e *record.TrafficEntry) trafficListItem {
	item := trafficListItem{
		ID:            e.ID,
		OffsetMs:      e.OffsetMs,
		Host:          trafficHostFor(e),
		RequestBytes:  requestBytes(e),
		ResponseBytes: responseBytes(e),
	}
	if e.Request != nil {
		item.Method = e.Request.Method
		item.Path = e.Request.URL
		item.RequestBytes = len(e.Request.Body)
	}
	if e.Response != nil {
		item.StatusCode = e.Response.StatusCode
		item.ContentType = e.Response.ContentType
		item.LatencyMs = e.Response.Latency
	}
	return item
}

func trafficHostFor(e *record.TrafficEntry) string {
	if e.Hostname != "" {
		return e.Hostname
	}
	if e.Request != nil {
		return e.Request.Host
	}
	return ""
}

func trafficTarget(e *record.TrafficEntry) string {
	host := trafficHostFor(e)
	if e.Request != nil && e.Request.URL != "" {
		if host == "" {
			return e.Request.URL
		}
		return host + e.Request.URL
	}
	if host != "" {
		return host
	}
	return "-"
}

func requestBytes(e *record.TrafficEntry) int {
	if e.Request == nil {
		return 0
	}
	if e.Request.ContentLength > 0 {
		return int(e.Request.ContentLength)
	}
	return len(e.Request.Body)
}

func responseBytes(e *record.TrafficEntry) int {
	if e.Response == nil {
		return 0
	}
	if e.Response.ContentLength > 0 {
		return int(e.Response.ContentLength)
	}
	return len(e.Response.Body)
}

// ---- event detail ----

type requestDetail struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Host          string            `json:"host,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Body          string            `json:"body,omitempty"`
	BodyLength    int               `json:"body_length"`
	BodyTruncated bool              `json:"body_truncated"`
	ContentType   string            `json:"content_type,omitempty"`
	ContentLength int64             `json:"content_length,omitempty"`
}

type responseDetail struct {
	Status        string            `json:"status,omitempty"`
	StatusCode    int               `json:"status_code"`
	Headers       map[string]string `json:"headers,omitempty"`
	Body          string            `json:"body,omitempty"`
	BodyLength    int               `json:"body_length"`
	BodyTruncated bool              `json:"body_truncated"`
	ContentType   string            `json:"content_type,omitempty"`
	ContentLength int64             `json:"content_length,omitempty"`
	LatencyMs     int64             `json:"latency_ms,omitempty"`
}

type eventDetailOutput struct {
	ID           string          `json:"id"`
	OffsetMs     int64           `json:"offset_ms"`
	LastOffsetMs int64           `json:"last_offset_ms,omitempty"`
	Events       int             `json:"events"`
	Hostname     string          `json:"hostname,omitempty"`
	RequestID    string          `json:"request_id,omitempty"`
	Request      *requestDetail  `json:"request,omitempty"`
	Response     *responseDetail `json:"response,omitempty"`
}

func inspectEvent(rec *record.Recording, id string) error {
	var entry *record.TrafficEntry
	for _, e := range rec.Traffic() {
		if e.ID == id {
			entry = e
			break
		}
	}
	if entry == nil {
		return fmt.Errorf("event %q not found in %s", id, rec.Path)
	}

	detail := eventDetailOutput{
		ID:           entry.ID,
		OffsetMs:     entry.OffsetMs,
		LastOffsetMs: entry.LastOffsetMs,
		Events:       entry.Events,
		Hostname:     entry.Hostname,
		RequestID:    entry.RequestID,
	}
	if entry.Request != nil {
		body, truncated := record.TruncateBody(entry.Request.Body, inspectMaxBody)
		detail.Request = &requestDetail{
			Method:        entry.Request.Method,
			URL:           entry.Request.URL,
			Host:          entry.Request.Host,
			Headers:       entry.Request.Headers,
			Body:          body,
			BodyLength:    len(entry.Request.Body),
			BodyTruncated: truncated,
			ContentType:   entry.Request.ContentType,
			ContentLength: entry.Request.ContentLength,
		}
	}
	if entry.Response != nil {
		body, truncated := record.TruncateBody(entry.Response.Body, inspectMaxBody)
		detail.Response = &responseDetail{
			Status:        entry.Response.Status,
			StatusCode:    entry.Response.StatusCode,
			Headers:       entry.Response.Headers,
			Body:          body,
			BodyLength:    len(entry.Response.Body),
			BodyTruncated: truncated,
			ContentType:   entry.Response.ContentType,
			ContentLength: entry.Response.ContentLength,
			LatencyMs:     entry.Response.Latency,
		}
	}

	if inspectJSON {
		return writeJSON(detail)
	}

	fmt.Printf("id: %s\n", detail.ID)
	fmt.Printf("offset: %s (%d events)\n", formatOffset(detail.OffsetMs), detail.Events)
	fmt.Printf("hostname: %s\n", detail.Hostname)
	if detail.RequestID != "" {
		fmt.Printf("request_id: %s\n", detail.RequestID)
	}
	if detail.Request != nil {
		fmt.Printf("\nrequest: %s %s\n", detail.Request.Method, detail.Request.URL)
		if detail.Request.Host != "" {
			fmt.Printf("host: %s\n", detail.Request.Host)
		}
		printHeaders("request headers", detail.Request.Headers)
		printBody("request body", detail.Request.Body, detail.Request.BodyLength, detail.Request.BodyTruncated)
	}
	if detail.Response != nil {
		fmt.Printf("\nresponse: %d %s\n", detail.Response.StatusCode, detail.Response.Status)
		printHeaders("response headers", detail.Response.Headers)
		printBody("response body", detail.Response.Body, detail.Response.BodyLength, detail.Response.BodyTruncated)
	}
	return nil
}

func printHeaders(title string, headers map[string]string) {
	if len(headers) == 0 {
		return
	}
	fmt.Printf("%s:\n", title)
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %s: %s\n", k, headers[k])
	}
}

func printBody(title, body string, length int, truncated bool) {
	if body == "" {
		return
	}
	if truncated {
		fmt.Printf("%s (%d bytes, showing %d):\n%s\n", title, length, len(body), body)
	} else {
		fmt.Printf("%s (%d bytes):\n%s\n", title, len(body), body)
	}
}

// ---- conversations ----

type conversationListOutput struct {
	File          string                        `json:"file"`
	Masked        bool                          `json:"masked"`
	Count         int                           `json:"count"`
	Conversations []record.ConversationOverview `json:"conversations"`
}

func inspectConversationList(rec *record.Recording, filter *record.Filter) error {
	overviews := make([]record.ConversationOverview, 0)
	for _, c := range rec.Conversations() {
		if filter.MatchConversation(c) {
			overviews = append(overviews, c.Overview())
		}
	}
	if inspectJSON {
		return writeJSON(conversationListOutput{
			File:          rec.Path,
			Masked:        rec.Meta.Masked,
			Count:         len(overviews),
			Conversations: overviews,
		})
	}
	if len(overviews) == 0 {
		fmt.Println("no matching conversations")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tMODEL\tSTATUS\tMSGS\tTOKENS\tSPAN\tSTART")
	for _, c := range overviews {
		model := c.Model
		if model == "" {
			model = "-"
		}
		status := c.Status
		if status == "" {
			status = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			c.ID, model, status, c.MessageCount, c.TotalTokens, formatDur(c.DurationMs), formatOffset(c.StartOffsetMs))
	}
	return tw.Flush()
}

type conversationMessageView struct {
	ID          string           `json:"id"`
	RequestID   string           `json:"request_id,omitempty"`
	OffsetMs    int64            `json:"offset_ms"`
	Role        string           `json:"role"`
	Name        string           `json:"name,omitempty"`
	Content     []string         `json:"content,omitempty"`
	Thinking    string           `json:"thinking,omitempty"`
	ToolCalls   []llm.ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []llm.ToolResult `json:"tool_results,omitempty"`
	System      []string         `json:"system,omitempty"`
	Tokens      int              `json:"tokens,omitempty"`
	InProgress  bool             `json:"in_progress,omitempty"`
	Truncated   bool             `json:"truncated,omitempty"`
}

type conversationDetailOutput struct {
	ID            string                    `json:"id"`
	Model         string                    `json:"model,omitempty"`
	Status        string                    `json:"status,omitempty"`
	TotalTokens   int                       `json:"total_tokens,omitempty"`
	StartOffsetMs int64                     `json:"start_offset_ms"`
	EndOffsetMs   int64                     `json:"end_offset_ms"`
	DurationMs    int64                     `json:"duration_ms"`
	MessageCount  int                       `json:"message_count"`
	Messages      []conversationMessageView `json:"messages"`
}

func inspectConversationDetail(rec *record.Recording, id string, filter *record.Filter) error {
	conv, err := findConversation(rec.Conversations(), id)
	if err != nil {
		return err
	}

	out := conversationDetailOutput{
		ID:            conv.ID,
		Model:         conv.Model,
		Status:        conv.Status,
		TotalTokens:   conv.TotalTokens,
		StartOffsetMs: conv.StartOffsetMs,
		EndOffsetMs:   conv.EndOffsetMs,
		DurationMs:    conv.DurationMs(),
	}
	for _, m := range conv.Messages {
		if !filter.MatchMessage(m) {
			continue
		}
		out.Messages = append(out.Messages, buildMessageView(m, inspectMaxBody))
	}
	out.MessageCount = len(out.Messages)

	if inspectJSON {
		return writeJSON(out)
	}

	model := conv.Model
	if model == "" {
		model = "-"
	}
	status := conv.Status
	if status == "" {
		status = "-"
	}
	fmt.Printf("conversation: %s\n", conv.ID)
	fmt.Printf("model: %s  status: %s  messages: %d  tokens: %d  span: %s..%s\n",
		model, status, out.MessageCount, conv.TotalTokens, formatOffset(conv.StartOffsetMs), formatOffset(conv.EndOffsetMs))
	if len(out.Messages) == 0 {
		fmt.Println("no matching messages")
		return nil
	}
	for _, m := range out.Messages {
		renderMessageText(m)
	}
	return nil
}

func renderMessageText(m conversationMessageView) {
	header := fmt.Sprintf("\n[%s] %s", formatOffset(m.OffsetMs), m.Role)
	if m.Name != "" {
		header += " name=" + m.Name
	}
	if m.Tokens > 0 {
		header += fmt.Sprintf(" tokens=%d", m.Tokens)
	}
	if m.InProgress {
		header += " (streaming, incomplete)"
	}
	if m.Truncated {
		header += " (truncated)"
	}
	fmt.Println(header)
	for _, s := range m.System {
		fmt.Printf("system: %s\n", s)
	}
	if m.Thinking != "" {
		fmt.Printf("thinking: %s\n", m.Thinking)
	}
	for _, c := range m.Content {
		if strings.TrimSpace(c) == "" {
			continue
		}
		fmt.Println(c)
	}
	for _, tc := range m.ToolCalls {
		fmt.Printf("tool_call: %s(%s)\n", tc.Function.Name, tc.Function.Arguments)
	}
	for _, tr := range m.ToolResults {
		fmt.Printf("tool_result(%s): %s\n", tr.ToolUseID, tr.Content)
	}
}

func buildMessageView(m *record.ConversationMessage, maxBody int) conversationMessageView {
	truncated := false
	content, t := truncateStrings(m.Content, maxBody)
	truncated = truncated || t
	thinking, t := record.TruncateBody(m.Thinking, maxBody)
	truncated = truncated || t
	system, t := truncateStrings(m.System, maxBody)
	truncated = truncated || t

	v := conversationMessageView{
		ID:         m.ID,
		RequestID:  m.RequestID,
		OffsetMs:   m.OffsetMs,
		Role:       m.Role,
		Name:       m.Name,
		Content:    content,
		Thinking:   thinking,
		System:     system,
		Tokens:     m.Tokens,
		InProgress: m.InProgress,
	}
	for _, tc := range m.ToolCalls {
		cp := tc
		cp.Function.Arguments, t = record.TruncateBody(tc.Function.Arguments, maxBody)
		truncated = truncated || t
		v.ToolCalls = append(v.ToolCalls, cp)
	}
	for _, tr := range m.ToolResults {
		cp := tr
		cp.Content, t = record.TruncateBody(tr.Content, maxBody)
		truncated = truncated || t
		v.ToolResults = append(v.ToolResults, cp)
	}
	v.Truncated = truncated
	return v
}

func truncateStrings(values []string, max int) ([]string, bool) {
	if len(values) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(values))
	truncated := false
	for _, s := range values {
		cut, t := record.TruncateBody(s, max)
		truncated = truncated || t
		out = append(out, cut)
	}
	return out, truncated
}

func findConversation(convs []*record.Conversation, id string) (*record.Conversation, error) {
	for _, c := range convs {
		if c.ID == id {
			return c, nil
		}
	}
	var matches []*record.Conversation
	for _, c := range convs {
		if strings.HasPrefix(c.ID, id) {
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("conversation %q not found", id)
	default:
		ids := make([]string, 0, len(matches))
		for _, c := range matches {
			ids = append(ids, c.ID)
		}
		return nil, fmt.Errorf("conversation %q is ambiguous; matches: %s", id, strings.Join(ids, ", "))
	}
}

// ---- stats ----

func inspectStatsView(rec *record.Recording, filter *record.Filter) error {
	st := rec.Stats(filter)
	if inspectJSON {
		return writeJSON(st)
	}
	fmt.Printf("file: %s\n", st.File)
	fmt.Printf("version: %d  masked: %v  started_at: %s\n", st.Version, st.Masked, st.StartedAt.Format(time.RFC3339))
	fmt.Printf("events: %d\n", st.EventsTotal)
	fmt.Printf("requests: %d\n", st.Requests)
	if len(st.Hosts) > 0 {
		fmt.Println("hosts:")
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, h := range st.Hosts {
			fmt.Fprintf(tw, "  %s\t%d\n", h.Host, h.Requests)
		}
		_ = tw.Flush()
	}
	if len(st.StatusCodes) > 0 {
		fmt.Printf("status_codes: %s\n", formatCountMap(st.StatusCodes))
	}
	if len(st.StatusClasses) > 0 {
		fmt.Printf("status_classes: %s\n", formatCountMap(st.StatusClasses))
	}
	fmt.Printf("conversations: %d  messages: %d  tokens: %d\n", st.Conversations, st.Messages, st.TotalTokens)
	if len(st.Models) > 0 {
		fmt.Printf("models: %s\n", formatCountMap(st.Models))
	}
	return nil
}

func formatCountMap(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// ---- output helpers ----

func writeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	return enc.Encode(v)
}

func sortedStatusKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ni, erri := strconv.Atoi(keys[i])
		nj, errj := strconv.Atoi(keys[j])
		if erri == nil && errj == nil {
			return ni < nj
		}
		return keys[i] < keys[j]
	})
	return keys
}

func formatOffset(ms int64) string {
	return "+" + formatDur(ms)
}

func formatDur(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60000 {
		return fmt.Sprintf("%.2fs", float64(ms)/1000)
	}
	return fmt.Sprintf("%dm%ds", ms/60000, (ms%60000)/1000)
}

func formatSize(n int) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := n, 0
	for div >= unit && exp < 3 {
		div /= unit
		exp++
	}
	units := []string{"KB", "MB", "GB"}
	return fmt.Sprintf("%.1f %s", float64(div), units[exp-1])
}
