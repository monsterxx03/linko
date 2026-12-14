package record

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/monsterxx03/linko/pkg/mitm"
)

const (
	// FormatVersion identifies the JSONL recording schema version.
	FormatVersion = 1

	ChannelTraffic = "traffic"
	ChannelLLM     = "llm"
)

var sensitiveHeaderNames = map[string]struct{}{
	"authorization":       {},
	"cookie":              {},
	"set-cookie":          {},
	"x-api-key":           {},
	"x-access-token":      {},
	"x-csrf-token":        {},
	"proxy-authorization": {},
	"x-auth-token":        {},
	"authentication":      {},
	"token":               {},
	"x-token":             {},
	"api-key":             {},
	"api-key-id":          {},
	"api-secret":          {},
	"x-secret":            {},
	"x-password":          {},
	"password":            {},
	"session":             {},
	"session-id":          {},
	"x-session-id":        {},
}

// MetaLine is the first line of every .linko.jsonl recording file. StartedAt
// is the timeline origin, i.e. the instant the first event was recorded; event
// offsets are measured from it, so recordings never begin with idle time.
type MetaLine struct {
	Type      string    `json:"type"`
	Version   int       `json:"version"`
	StartedAt time.Time `json:"started_at"`
	Masked    bool      `json:"masked"`
}

// EventLine represents one recorded SSE event in the timeline.
type EventLine struct {
	Type     string          `json:"type"`
	OffsetMs int64           `json:"offset_ms"`
	Channel  string          `json:"channel"`
	Event    string          `json:"event"`
	Data     json.RawMessage `json:"data"`
}

// Status describes the current state of a BusRecorder.
type Status struct {
	Recording  bool      `json:"recording"`
	EventCount int64     `json:"event_count"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	Masked     bool      `json:"masked"`
	HasFile    bool      `json:"has_file"`
	FilePath   string    `json:"-"`
}

// MaskHeaderValue hides sensitive header contents while keeping scheme prefixes
// such as "Bearer " on Authorization headers.
func MaskHeaderValue(key, value string) string {
	lower := strings.ToLower(key)
	if _, ok := sensitiveHeaderNames[lower]; !ok {
		return value
	}
	if lower == "authorization" {
		if parts := strings.SplitN(value, " ", 2); len(parts) == 2 {
			return parts[0] + " ***"
		}
	}
	return "***"
}

// MaskTrafficJSON masks sensitive headers inside a serialized TrafficEvent JSON
// payload without mutating non-header fields.
func MaskTrafficJSON(raw []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return raw
	}
	changed := false
	for _, section := range []string{"request", "response"} {
		obj, ok := payload[section].(map[string]any)
		if !ok {
			continue
		}
		headers, ok := obj["headers"].(map[string]any)
		if !ok {
			continue
		}
		for k, v := range headers {
			str, ok := v.(string)
			if !ok {
				continue
			}
			masked := MaskHeaderValue(k, str)
			if masked != str {
				headers[k] = masked
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return encoded
}

// FileWriter appends recorded timeline events safely to a single .linko.jsonl file.
type FileWriter struct {
	mu          sync.Mutex
	file        *os.File
	buf         *bufio.Writer
	path        string
	masked      bool
	createdAt   time.Time
	origin      time.Time
	metaWritten bool
	eventCount  int64
	closed      bool
}

// NewFileWriter creates path and prepares the writer for append-only event
// recording. The metadata line is deferred until the first event arrives, so
// the metadata's timestamp can be the timeline origin.
func NewFileWriter(path string, masked bool) (*FileWriter, error) {
	if path == "" {
		return nil, errors.New("recording output path is required")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create recording directory: %w", err)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create recording file: %w", err)
	}

	return &FileWriter{
		file:      f,
		buf:       bufio.NewWriterSize(f, 32*1024),
		path:      path,
		masked:    masked,
		createdAt: time.Now().UTC(),
	}, nil
}

// writeMetaLocked writes the metadata header line once, anchored to the
// timeline origin (or the file creation time when nothing was recorded).
func (w *FileWriter) writeMetaLocked(startedAt time.Time) error {
	if w.metaWritten {
		return nil
	}
	meta := MetaLine{
		Type:      "meta",
		Version:   FormatVersion,
		StartedAt: startedAt,
		Masked:    w.masked,
	}
	if err := w.writeJSONLine(meta); err != nil {
		return err
	}
	w.metaWritten = true
	return nil
}

func (w *FileWriter) writeJSONLine(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.buf.Write(line); err != nil {
		return err
	}
	if err := w.buf.WriteByte('\n'); err != nil {
		return err
	}
	return w.buf.Flush()
}

// WriteEvent writes one timeline event with its millisecond offset since start.
func (w *FileWriter) WriteEvent(channel, eventName string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	payload := data
	if w.masked && channel == ChannelTraffic {
		payload = MaskTrafficJSON(data)
	}
	if !json.Valid(payload) {
		return fmt.Errorf("invalid JSON payload for %s/%s", channel, eventName)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("recording writer is closed")
	}

	// The first event defines the timeline origin, so leading idle time between
	// pressing record and the first traffic never lands in the file.
	if w.origin.IsZero() {
		w.origin = time.Now().UTC()
	}
	if err := w.writeMetaLocked(w.origin); err != nil {
		return err
	}

	offsetMs := max(time.Since(w.origin).Milliseconds(), 0)
	entry := EventLine{
		Type:     "event",
		OffsetMs: offsetMs,
		Channel:  channel,
		Event:    eventName,
		Data:     json.RawMessage(payload),
	}
	if err := w.writeJSONLine(entry); err != nil {
		return err
	}
	w.eventCount++
	return nil
}

// EventCount returns the number of recorded events written so far.
func (w *FileWriter) EventCount() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.eventCount
}

// Path returns the underlying output file path.
func (w *FileWriter) Path() string {
	return w.path
}

// Close flushes buffered data and closes the underlying file. A recording that
// never saw an event still gets its metadata line, timestamped at creation.
func (w *FileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	metaErr := w.writeMetaLocked(w.createdAt)
	flushErr := w.buf.Flush()
	closeErr := w.file.Close()
	return errors.Join(metaErr, flushErr, closeErr)
}

// BusRecorder records events from live traffic and LLM EventBuses into a file.
type BusRecorder struct {
	trafficBus *mitm.EventBus
	llmBus     *mitm.EventBus

	mu         sync.Mutex
	active     bool
	writer     *FileWriter
	trafficSub *mitm.Subscriber
	llmSub     *mitm.Subscriber
	wg         sync.WaitGroup

	lastPath   string
	lastCount  int64
	lastStart  time.Time
	lastDurMs  int64
	lastMasked bool
}

// NewBusRecorder builds a recorder attached to the given traffic and LLM buses.
func NewBusRecorder(trafficBus, llmBus *mitm.EventBus) *BusRecorder {
	return &BusRecorder{
		trafficBus: trafficBus,
		llmBus:     llmBus,
	}
}

// Start begins recording live events to outputPath.
func (r *BusRecorder) Start(outputPath string, masked bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.active {
		return errors.New("recording is already active")
	}

	w, err := NewFileWriter(outputPath, masked)
	if err != nil {
		return err
	}

	r.active = true
	r.writer = w
	r.lastStart = w.createdAt
	r.lastMasked = masked

	if r.trafficBus != nil {
		sub := r.trafficBus.SubscribeLiveWithName("recorder-traffic")
		r.trafficSub = sub
		r.wg.Go(func() { r.pump(ChannelTraffic, sub, w) })
	}
	if r.llmBus != nil {
		sub := r.llmBus.SubscribeLiveWithName("recorder-llm")
		r.llmSub = sub
		r.wg.Go(func() { r.pump(ChannelLLM, sub, w) })
	}
	return nil
}

func (r *BusRecorder) pump(channel string, sub *mitm.Subscriber, w *FileWriter) {
	for ev := range sub.Channel {
		if ev == nil || ev.Err != nil {
			continue
		}
		_ = w.WriteEvent(channel, ev.Name, ev.Data)
	}
}

// Stop halts recording, drains remaining queued events, and closes the file.
func (r *BusRecorder) Stop() (Status, error) {
	r.mu.Lock()
	if !r.active {
		st := r.statusLocked()
		r.mu.Unlock()
		return st, nil
	}

	r.active = false
	if r.trafficBus != nil && r.trafficSub != nil {
		r.trafficBus.Unsubscribe(r.trafficSub)
	}
	if r.llmBus != nil && r.llmSub != nil {
		r.llmBus.Unsubscribe(r.llmSub)
	}
	writer := r.writer
	r.trafficSub = nil
	r.llmSub = nil
	r.writer = nil
	r.mu.Unlock()

	r.wg.Wait()

	// Drain any remaining events queued before Unsubscribe closed the channel.
	err := writer.Close()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastPath = writer.Path()
	r.lastCount = writer.EventCount()
	r.lastDurMs = max(time.Since(r.lastStart).Milliseconds(), 0)
	return r.statusLocked(), err
}

// Status returns a snapshot of the current or most recent recording session.
func (r *BusRecorder) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked()
}

func (r *BusRecorder) statusLocked() Status {
	if r.active && r.writer != nil {
		return Status{
			Recording:  true,
			EventCount: r.writer.EventCount(),
			StartedAt:  r.lastStart,
			DurationMs: max(time.Since(r.lastStart).Milliseconds(), 0),
			Masked:     r.lastMasked,
			HasFile:    false,
			FilePath:   r.writer.Path(),
		}
	}
	return Status{
		Recording:  false,
		EventCount: r.lastCount,
		StartedAt:  r.lastStart,
		DurationMs: r.lastDurMs,
		Masked:     r.lastMasked,
		HasFile:    r.lastPath != "",
		FilePath:   r.lastPath,
	}
}

// Cleanup stops any active recording and deletes the recorded file if managed as
// a temporary artifact.
func (r *BusRecorder) Cleanup() {
	st, _ := r.Stop()
	if st.FilePath != "" {
		_ = os.Remove(st.FilePath)
	}
}

// RecordSSEStreams connects to a running AdminServer's traffic and LLM SSE
// endpoints and records all received events until ctx is canceled.
func RecordSSEStreams(ctx context.Context, baseURL string, writer *FileWriter) error {
	base := strings.TrimRight(baseURL, "/")
	client := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 10 * time.Second,
		},
	}

	errCh := make(chan error, 2)
	var wg sync.WaitGroup

	connectStream := func(channel, path string) {
		defer wg.Done()
		err := streamSSEToWriter(ctx, client, base+path+"?live=1", channel, writer)
		if err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
			errCh <- err
		}
	}

	wg.Add(2)
	go connectStream(ChannelTraffic, "/api/mitm/traffic/sse")
	go connectStream(ChannelLLM, "/api/llm/conversation/sse")

	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func streamSSEToWriter(ctx context.Context, client *http.Client, url, channel string, writer *FileWriter) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("SSE endpoint %s returned HTTP %d", url, resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	eventName := "message"
	var dataLines []string

	flushEvent := func() error {
		if len(dataLines) == 0 {
			eventName = "message"
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		name := eventName
		eventName = "message"
		dataLines = dataLines[:0]

		if name == "welcome" {
			return nil
		}
		return writer.WriteEvent(channel, name, []byte(payload))
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if err := flushEvent(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "event:"); ok {
			eventName = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimSpace(after))
		}
	}
	if err := flushEvent(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
