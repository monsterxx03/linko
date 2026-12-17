package llm

import (
	"log/slog"
)

// StreamToolInfo stores tool metadata captured when a streamed tool call starts.
type StreamToolInfo struct {
	ID   string
	Name string
}

// StreamState carries parser state across incremental ParseSSEStreamWithState
// calls so usage and indexed tool-call metadata survive chunk boundaries.
type StreamState struct {
	Usage           TokenUsage
	ToolInfoByIndex map[int]StreamToolInfo
}

// EnsureMap initializes ToolInfoByIndex if nil and returns it.
func (s *StreamState) ensureToolMap() map[int]StreamToolInfo {
	if s.ToolInfoByIndex == nil {
		s.ToolInfoByIndex = make(map[int]StreamToolInfo)
	}
	return s.ToolInfoByIndex
}

// Provider interface defines the contract for LLM API parsers
type Provider interface {
	Match(hostname, path string, body []byte) bool
	ParseResponse(path string, body []byte) (*LLMResponse, error)
	// ParseSSEStreamFrom parses SSE stream from a specific position (for incremental processing)
	ParseSSEStreamFrom(body []byte, startPos int) []TokenDelta
	// ParseFullRequest parses the request body once and returns all extracted info
	// This avoids multiple JSON unmarshaling of the same request
	ParseFullRequest(hostname string, headers map[string]string, body []byte) (*RequestInfo, error)
}

// StatefulStreamProvider is an optional extension of Provider that preserves
// parser state across incremental chunk reads.
type StatefulStreamProvider interface {
	ParseSSEStreamWithState(body []byte, startPos int, state *StreamState) []TokenDelta
}

// FindProvider returns the appropriate provider for the given request, based
// on the hosts and paths each provider is known to serve.
func FindProvider(hostname, path string, body []byte, logger *slog.Logger) Provider {
	providers := []Provider{
		anthropicProvider{logger: logger},
		openaiResponsesProvider{logger: logger},
		openaiProvider{logger: logger},
		geminiProvider{logger: logger},
	}

	for _, p := range providers {
		if p.Match(hostname, path, body) {
			return p
		}
	}
	return nil
}
