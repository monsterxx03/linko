package mitm

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Manager is the main MITM manager
type Manager struct {
	certManager     *CertManager
	siteCertManager *SiteCertManager
	logger          *slog.Logger
	enabled         bool
	inspector       *InspectorChain
	eventBus        *EventBus
	llmEventBus     *EventBus
	serverRootCAs   *x509.CertPool
	mu              sync.RWMutex
}

// ManagerConfig contains MITM manager configuration
type ManagerConfig struct {
	CACertPath          string
	CAKeyPath           string
	CertCacheDir        string
	SiteCertValidity    time.Duration
	CACertValidity      time.Duration
	Enabled             bool
	MaxBodySize         int64
	EventHistorySize    int
	LLMEventHistorySize int // Event history size for LLM inspector
	ServerRootCAs       *x509.CertPool
}

// NewManager creates a new MITM manager
func NewManager(config ManagerConfig, logger *slog.Logger) (*Manager, error) {
	// Default site certificate validity is 7 days
	siteValidity := 168 * time.Hour
	if config.SiteCertValidity > 0 {
		siteValidity = config.SiteCertValidity
	}

	// Default CA certificate validity is 365 days
	caValidity := 365 * 24 * time.Hour
	if config.CACertValidity > 0 {
		caValidity = config.CACertValidity
	}

	// Create certificate manager (loads or creates CA)
	certManager, err := NewCertManager(config.CACertPath, config.CAKeyPath, caValidity)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate manager: %w", err)
	}

	// Create site certificate manager using CA's private key for signing
	// The CA key (RSA or ECDSA) is obtained from certManager
	siteCertManager, err := NewSiteCertManager(
		certManager.GetCACertificate(),
		certManager.GetCAPrivateKey(), // Use CA's actual private key
		config.CertCacheDir,
		siteValidity,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create site certificate manager: %w", err)
	}

	maxBodySize := config.MaxBodySize
	if maxBodySize == 0 {
		maxBodySize = DefaultMaxBodySize
	}

	m := &Manager{
		certManager:     certManager,
		siteCertManager: siteCertManager,
		logger:          logger,
		enabled:         config.Enabled,
		inspector:       NewInspectorChain(),
		eventBus:        NewEventBus(logger, config.EventHistorySize),
		llmEventBus:     NewEventBus(logger, config.LLMEventHistorySize),
		serverRootCAs:   config.ServerRootCAs,
	}

	// Share one HTTPProcessor across inspectors so each HTTP message is
	// framed and decompressed only once.
	m.inspector.SetHTTPProcessor(NewHTTPProcessor(logger, maxBodySize))

	// Add both inspectors - they publish to separate event buses
	// SSEInspector must in the last
	m.inspector.Add(NewLLMInspector(logger, m.llmEventBus, ""))
	m.inspector.Add(NewSSEInspector(logger, m.eventBus, "", maxBodySize))

	return m, nil
}

// IsEnabled returns whether MITM is enabled
func (m *Manager) IsEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enabled
}

// GetCACertificatePath returns the CA certificate path
func (m *Manager) GetCACertificatePath() string {
	return m.certManager.GetCACertPath()
}

// GetCACertificate returns the loaded or generated CA certificate.
func (m *Manager) GetCACertificate() *x509.Certificate {
	return m.certManager.GetCACertificate()
}

// GetSiteCertificate returns a leaf certificate for hostname signed by this Manager's CA.
func (m *Manager) GetSiteCertificate(hostname string) (*tls.Certificate, error) {
	return m.siteCertManager.GetCertificate(hostname)
}

// SetServerRootCAs sets a custom root CA pool for upstream TLS verification.
func (m *Manager) SetServerRootCAs(pool *x509.CertPool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serverRootCAs = pool
}

// ConnectionHandlerWithPeekReader returns a connection handler that uses the provided PeekReader
func (m *Manager) ConnectionHandlerWithPeekReader(upstream UpstreamClient, peekReader *PeekReader) *ConnectionHandler {
	m.mu.RLock()
	rootCAs := m.serverRootCAs
	m.mu.RUnlock()
	h := NewConnectionHandler(m.siteCertManager, m.logger, upstream, m.inspector, peekReader)
	h.serverRootCAs = rootCAs
	return h
}

// GetEventBus returns the event bus for traffic events
func (m *Manager) GetEventBus() *EventBus {
	return m.eventBus
}

// GetLLMEventBus returns the event bus for LLM conversation events
func (m *Manager) GetLLMEventBus() *EventBus {
	return m.llmEventBus
}
