package llm

import (
	"log/slog"
)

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

// FindProvider returns the appropriate provider for the given request, based
// on the hosts and paths each provider is known to serve.
func FindProvider(hostname, path string, body []byte, logger *slog.Logger) Provider {
	providers := []Provider{
		anthropicProvider{logger: logger},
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
