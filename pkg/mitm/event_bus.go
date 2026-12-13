package mitm

import (
	"encoding/json"
	"log/slog"
	"sync"
	"time"
)

// TrafficEvent represents a single MITM traffic event
type TrafficEvent struct {
	ID           string        `json:"id"`                 // Unique event ID
	Hostname     string        `json:"hostname"`           // Target hostname
	Timestamp    time.Time     `json:"timestamp"`          // Event timestamp
	Direction    string        `json:"direction"`          // Traffic direction
	ConnectionID string        `json:"connection_id"`      // Unique connection ID
	RequestID    string        `json:"request_id"`         // Unique request ID (per connection)
	Request      *HTTPRequest  `json:"request,omitempty"`  // Request details if available
	Response     *HTTPResponse `json:"response,omitempty"` // Response details if available
	Extra        any           `json:"extra,omitempty"`    // Extra data for LLM events
}

// HTTPRequest represents an HTTP request
type HTTPRequest struct {
	Method        string            `json:"method"`         // HTTP method
	URL           string            `json:"url"`            // Request URL
	Host          string            `json:"host"`           // Request host
	Headers       map[string]string `json:"headers"`        // Request headers
	Body          string            `json:"body"`           // Request body (truncated)
	ContentType   string            `json:"content_type"`   // Content-Type header
	ContentLength int64             `json:"content_length"` // Content-Length header
}

// HTTPResponse represents an HTTP response
type HTTPResponse struct {
	Status        string            `json:"status"`         // Status line
	StatusCode    int               `json:"status_code"`    // Status code
	Headers       map[string]string `json:"headers"`        // Response headers
	Body          string            `json:"body"`           // Response body (truncated)
	ContentType   string            `json:"content_type"`   // Content-Type header
	ContentLength int64             `json:"content_length"` // Content-Length header
	Latency       int64             `json:"latency"`        // Response latency in milliseconds
}

// PublishedEvent is a single publication: the event itself plus its
// pre-serialized SSE representation, computed once at publish time and
// shared by all subscribers (previously each subscriber serialized the
// same event independently).
type PublishedEvent struct {
	Event *TrafficEvent // The original event
	Name  string        // SSE event type (e.g. "traffic", "llm_token")
	Data  []byte        // Serialized JSON payload
	Err   error         // Serialization error, if any
}

// SerializeFunc converts an event to its SSE representation (event name +
// JSON payload).
type SerializeFunc func(event *TrafficEvent) (name string, data []byte, err error)

// Subscriber represents an event subscriber
type Subscriber struct {
	ID      string               // Unique subscriber ID
	Name    string               // Subscriber name for logging
	Channel chan *PublishedEvent // Channel for receiving events
}

// EventBus manages the publishing and subscribing of traffic events
type EventBus struct {
	subscribers map[*Subscriber]bool // Active subscribers
	mu          sync.RWMutex         // Mutex for thread safety
	logger      *slog.Logger         // Logger for error and warning messages
	history     []*PublishedEvent    // Historical events for replay
	historySize int                  // Maximum number of historical events to keep
	serialize   SerializeFunc        // Optional serializer; defaults to whole-event JSON
}

// NewEventBus creates a new EventBus with the specified history size
func NewEventBus(logger *slog.Logger, historySize int) *EventBus {
	if historySize <= 0 {
		historySize = 10 // Default to 10 events
	}
	return &EventBus{
		subscribers: make(map[*Subscriber]bool),
		logger:      logger,
		history:     make([]*PublishedEvent, 0, historySize),
		historySize: historySize,
	}
}

// SetSerializer sets the function used to serialize events for subscribers.
// It must be called before the bus is used concurrently (during startup
// wiring); the admin server sets it for the buses it consumes.
func (eb *EventBus) SetSerializer(fn SerializeFunc) {
	eb.serialize = fn
}

// Publish publishes a traffic event to all subscribers
func (eb *EventBus) Publish(event *TrafficEvent) {
	// Generate a unique ID if not provided
	if event.ID == "" {
		event.ID = time.Now().Format("20060102150405.000000") + "-" + event.Hostname
	}

	// Set timestamp if not provided
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}

	// Serialize once for all subscribers (done before taking the lock to
	// keep the critical section short).
	published := &PublishedEvent{Event: event}
	if eb.serialize != nil {
		published.Name, published.Data, published.Err = eb.serialize(event)
	} else {
		published.Name = "traffic"
		published.Data, published.Err = json.Marshal(event)
	}

	// Lock for writing
	eb.mu.Lock()

	// Add to history (keep only the latest N events)
	eb.history = append(eb.history, published)
	if len(eb.history) > eb.historySize {
		eb.history = eb.history[len(eb.history)-eb.historySize:]
	}

	// Publish to all subscribers
	for subscriber := range eb.subscribers {
		select {
		case subscriber.Channel <- published:
			// Event sent successfully
		default:
			eb.logger.Warn("Subscriber channel is full, skipping event",
				"subscriber_id", subscriber.ID,
				"subscriber_name", subscriber.Name,
				"event_id", event.ID,
				"hostname", event.Hostname)
		}
	}

	eb.mu.Unlock()
}

// subscriberChannelSize is the buffer size of a subscriber's channel.
const subscriberChannelSize = 100

// Subscribe creates a new subscriber and returns it
func (eb *EventBus) Subscribe() *Subscriber {
	return eb.subscribe("", true)
}

// SubscribeWithName creates a new subscriber with a given name for logging
func (eb *EventBus) SubscribeWithName(name string) *Subscriber {
	return eb.subscribe(name, true)
}

// SubscribeLiveWithName creates a subscriber that receives only future events
// published after subscription, skipping buffered history.
func (eb *EventBus) SubscribeLiveWithName(name string) *Subscriber {
	return eb.subscribe(name, false)
}

func (eb *EventBus) subscribe(name string, replayHistory bool) *Subscriber {
	subscriber := &Subscriber{
		ID:      time.Now().Format("20060102150405.000000") + "-sub",
		Name:    name,
		Channel: make(chan *PublishedEvent, subscriberChannelSize),
	}

	eb.mu.Lock()

	// Replay history into the channel before the subscriber goes live:
	//  - history is always queued ahead of live events, and
	//  - the replay cannot race with Unsubscribe closing the channel (a
	//    goroutine sending after Subscribe returned could otherwise panic
	//    with "send on closed channel" when a client disconnected early).
	// When history exceeds the buffer, the oldest entries are dropped.
	if replayHistory {
		for _, ev := range eb.history {
			select {
			case subscriber.Channel <- ev:
			default:
				<-subscriber.Channel
				subscriber.Channel <- ev
			}
		}
	}

	eb.subscribers[subscriber] = true
	eb.mu.Unlock()

	return subscriber
}

// Unsubscribe removes a subscriber from the event bus
func (eb *EventBus) Unsubscribe(subscriber *Subscriber) {
	eb.mu.Lock()
	if _, ok := eb.subscribers[subscriber]; ok {
		delete(eb.subscribers, subscriber)
		close(subscriber.Channel)
	}
	eb.mu.Unlock()
}

// GetSubscriberCount returns the number of active subscribers
func (eb *EventBus) GetSubscriberCount() int {
	eb.mu.RLock()
	defer eb.mu.RUnlock()

	return len(eb.subscribers)
}
