package mitm

import (
	"log/slog"
)

type LogInspector struct {
	*BaseInspector
	logger *slog.Logger
	opts   LogInspectorOptions
}

type LogInspectorOptions struct {
	MaxBodySize int64
}

func NewLogInspector(logger *slog.Logger, hostname string, opts LogInspectorOptions) *LogInspector {
	if opts.MaxBodySize == 0 {
		opts.MaxBodySize = DefaultMaxBodySize
	}
	return &LogInspector{
		BaseInspector: NewBaseInspector("log-inspector", hostname),
		logger:        logger,
		opts:          opts,
	}
}

func (l *LogInspector) Inspect(direction Direction, data []byte, hostname string, connectionID string) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}

	// Trim the preview to MaxBodySize bytes before converting to string, so
	// huge bodies are not copied whole just to be cut afterwards.
	preview := data
	if int64(len(preview)) > l.opts.MaxBodySize {
		preview = preview[:l.opts.MaxBodySize]
	}

	l.logger.Debug("MITM traffic",
		"direction", direction,
		"hostname", hostname,
		"connection_id", connectionID,
		"preview", string(preview),
	)

	return data, nil
}
