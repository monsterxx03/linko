package mitm

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
)

// httpMessageInspector is an optional interface for inspectors that can consume
// an HTTPMessage already parsed by InspectorChain's shared HTTPProcessor.
type httpMessageInspector interface {
	Inspector
	InspectHTTP(direction Direction, rawData []byte, httpMsg *HTTPMessage, complete bool, hostname, connectionID, requestID string) (streamDone bool, err error)
}

type InspectorChain struct {
	inspectors []Inspector
	httpProc   HTTPProcessorInterface
}

func NewInspectorChain() *InspectorChain {
	return &InspectorChain{
		inspectors: make([]Inspector, 0),
	}
}

// SetHTTPProcessor configures a shared HTTPProcessor so all httpMessageInspectors
// in the chain reuse a single HTTP parse and decompression pass.
func (c *InspectorChain) SetHTTPProcessor(proc HTTPProcessorInterface) {
	c.httpProc = proc
}

func (c *InspectorChain) Add(inspector Inspector) {
	c.inspectors = append(c.inspectors, inspector)
}

func (c *InspectorChain) Inspect(direction Direction, data []byte, hostname string, connectionID, requestID string) error {
	if c.httpProc != nil && len(data) > 0 {
		return c.inspectWithSharedHTTP(direction, data, hostname, connectionID, requestID)
	}

	errs := make([]error, 0)
	for _, inspector := range c.inspectors {
		_, err := inspector.Inspect(direction, data, hostname, connectionID, requestID)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *InspectorChain) inspectWithSharedHTTP(direction Direction, data []byte, hostname string, connectionID, requestID string) error {
	var (
		resultData []byte
		httpMsg    *HTTPMessage
		complete   bool
		err        error
	)

	if direction == DirectionClientToServer {
		if isHTTP2(data) {
			return nil
		}
		resultData, httpMsg, complete, err = c.httpProc.ProcessRequest(data, requestID)
	} else {
		resultData, httpMsg, complete, err = c.httpProc.ProcessResponse(data, requestID)
	}

	if err != nil {
		return err
	}

	errs := make([]error, 0)
	anyStreamDone := false
	for _, inspector := range c.inspectors {
		if hi, ok := inspector.(httpMessageInspector); ok {
			if httpMsg == nil {
				continue
			}
			done, iErr := hi.InspectHTTP(direction, resultData, httpMsg, complete, hostname, connectionID, requestID)
			if done {
				anyStreamDone = true
			}
			if iErr != nil {
				errs = append(errs, iErr)
			}
			continue
		}
		if _, iErr := inspector.Inspect(direction, data, hostname, connectionID, requestID); iErr != nil {
			errs = append(errs, iErr)
		}
	}

	if complete || anyStreamDone {
		c.httpProc.ClearPending(requestID)
	}

	return errors.Join(errs...)
}

func (c *InspectorChain) ShouldInspect(hostname string) bool {
	for _, inspector := range c.inspectors {
		if inspector.ShouldInspect(hostname) {
			return true
		}
	}
	return false
}

// connectionCloseListener is an optional interface for inspectors that keep
// per-connection state. It is called when a connection closes so leftover
// state (e.g. from streams that never terminated cleanly) can be purged.
type connectionCloseListener interface {
	OnConnectionClosed(connectionID string)
}

// NotifyConnectionClosed notifies all inspectors implementing
// connectionCloseListener that the given connection has closed.
func (c *InspectorChain) NotifyConnectionClosed(connectionID string) {
	for _, inspector := range c.inspectors {
		if listener, ok := inspector.(connectionCloseListener); ok {
			listener.OnConnectionClosed(connectionID)
		}
	}
	if c.httpProc != nil {
		c.httpProc.ClearPendingByPrefix(connectionID + "-")
	}
}

// RequestIDGenerator generates unique request IDs for HTTP request/response pairs
type RequestIDGenerator struct {
	connectionID string
	seq          uint64
	mu           sync.Mutex
}

// NewRequestIDGenerator creates a new RequestIDGenerator
func NewRequestIDGenerator(connectionID string) *RequestIDGenerator {
	return &RequestIDGenerator{
		connectionID: connectionID,
		seq:          0,
	}
}

// Next generates the next request ID
func (g *RequestIDGenerator) Next() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seq++
	return g.connectionID + "-" + strconv.FormatUint(g.seq, 10)
}

// Current returns the current request ID without incrementing
func (g *RequestIDGenerator) Current() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.connectionID + "-" + strconv.FormatUint(g.seq, 10)
}

// ConnectionID returns the connection ID
func (g *RequestIDGenerator) ConnectionID() string {
	return g.connectionID
}

type InspectReader struct {
	r           io.Reader
	inspector   *InspectorChain
	hostname    string
	direction   Direction
	logger      *slog.Logger
	idGenerator *RequestIDGenerator
	methodBuf   []byte // holds tiny (<8B) split HTTP method prefix for inspection only
}

func NewInspectReader(r io.Reader, inspector *InspectorChain, hostname string, direction Direction, logger *slog.Logger, idGenerator *RequestIDGenerator) *InspectReader {
	return &InspectReader{
		r:           r,
		inspector:   inspector,
		hostname:    hostname,
		direction:   direction,
		logger:      logger,
		idGenerator: idGenerator,
	}
}

func (ir *InspectReader) Read(p []byte) (n int, err error) {
	n, err = ir.r.Read(p)
	if n > 0 && ir.inspector.ShouldInspect(ir.hostname) {
		data := make([]byte, n)
		copy(data, p[:n])

		if ir.direction == DirectionClientToServer {
			ir.inspectClientData(data)
		} else {
			requestID := ir.idGenerator.Current()
			if iErr := ir.inspector.Inspect(ir.direction, data, ir.hostname, ir.idGenerator.ConnectionID(), requestID); iErr != nil {
				ir.logger.Warn("inspect error", "error", iErr)
			}
		}
	}
	if err != nil && len(ir.methodBuf) > 0 && ir.direction == DirectionClientToServer {
		// Flush any buffered method prefix on EOF/error.
		if iErr := ir.inspector.Inspect(ir.direction, ir.methodBuf, ir.hostname, ir.idGenerator.ConnectionID(), ir.idGenerator.Current()); iErr != nil {
			ir.logger.Warn("inspect error", "error", iErr)
		}
		ir.methodBuf = nil
	}
	return n, err
}

func (ir *InspectReader) inspectClientData(data []byte) {
	if len(ir.methodBuf) > 0 {
		combined := make([]byte, len(ir.methodBuf)+len(data))
		copy(combined, ir.methodBuf)
		copy(combined[len(ir.methodBuf):], data)
		data = combined
		ir.methodBuf = nil
	}

	// If this tiny read is a strict prefix of an HTTP method (e.g. "PO" before
	// "ST /..."), buffer it briefly for inspection without delaying the relay.
	if len(data) < 8 && couldBeHTTPPrefix(data) && !isHTTPPrefix(data) {
		ir.methodBuf = append([]byte(nil), data...)
		return
	}

	requestID := ir.determineRequestID(data)
	if iErr := ir.inspector.Inspect(ir.direction, data, ir.hostname, ir.idGenerator.ConnectionID(), requestID); iErr != nil {
		ir.logger.Warn("inspect error", "error", iErr)
	}
}

// determineRequestID returns the appropriate request ID for the current data
func (ir *InspectReader) determineRequestID(data []byte) string {
	// For response data (server->client), use the current request ID
	// which was generated when the corresponding request was sent
	if ir.direction == DirectionServerToClient {
		return ir.idGenerator.Current()
	}

	// For request data (client->server):
	// Only generate a new request ID when detecting a new HTTP request starts
	// Otherwise, continue using the current request ID
	if isHTTPPrefix(data) || bytes.HasPrefix(data, []byte("PRI ")) {
		return ir.idGenerator.Next()
	}
	return ir.idGenerator.Current()
}
