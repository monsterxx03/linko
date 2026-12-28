package proxy

import (
	"log/slog"
	"net"
	"strings"
)

type FirewallManagerInterface interface {
	SetupFirewallRules() error
	CleanupFirewallRules() error
	GetCurrentRules() ([]FirewallRule, error)
	CheckFirewallStatus() (map[string]any, error)
}

type FirewallRule struct {
	Protocol string
	SrcIP    string
	SrcPort  string
	DstIP    string
	DstPort  string
	Target   string
}

// RedirectOption contains redirect-related settings
type RedirectOption struct {
	// Enable DNS redirect (UDP 53 -> local DNS server)
	RedirectDNS bool

	// Enable HTTP redirect (TCP 80 -> proxy)
	RedirectHTTP bool

	// Enable HTTPS redirect (TCP 443 -> proxy)
	RedirectHTTPS bool

	// Enable SSH redirect (TCP 22 -> proxy)
	RedirectSSH bool

	// Reject IPv6 TCP connections on redirected ports so clients fall back to IPv4
	ForceIPv4 bool

	// TargetGID (macOS): when > 0, redirect only traffic owned by this GID
	// (the spawned target command and its descendants) instead of all system
	// traffic, without disturbing existing connections or interface IPv6.
	TargetGID int

	// TargetCgroup (Linux): when non-empty (e.g. "/linko_target"), redirect only
	// traffic from sockets in this cgroupv2 hierarchy.
	TargetCgroup string
}

// IsScoped reports whether redirection is restricted to a specific target
// process group/cgroup rather than system-wide.
func (o RedirectOption) IsScoped() bool {
	return o.TargetGID > 0 || o.TargetCgroup != ""
}

type FirewallManager struct {
	proxyPort         string
	dnsServerPort     string
	redirectOpt       RedirectOption
	cnDNS             []string
	forceProxyIPs     []string
	reservedDomains   []string
	resolvedDomainIPs []string
	mitmGID           int
	skipCN            bool // whether to skip China IP ranges in firewall rules
	impl              FirewallManagerInterface
}

func NewFirewallManager(proxyPort string, dnsServerPort string, cnDNS []string, redirectOpt RedirectOption, forceProxyIPs []string, reservedDomains []string, mitmGID int, skipCN bool) *FirewallManager {
	fm := &FirewallManager{
		proxyPort:       proxyPort,
		dnsServerPort:   dnsServerPort,
		cnDNS:           cnDNS,
		redirectOpt:     redirectOpt,
		forceProxyIPs:   forceProxyIPs,
		reservedDomains: reservedDomains,
		mitmGID:         mitmGID,
		skipCN:          skipCN,
	}
	fm.impl = newFirewallManagerImpl(fm)
	return fm
}

func (fm *FirewallManager) SetupFirewallRules() error {
	return fm.impl.SetupFirewallRules()
}

func (fm *FirewallManager) CleanupFirewallRules() error {
	return fm.impl.CleanupFirewallRules()
}

func (fm *FirewallManager) GetCurrentRules() ([]FirewallRule, error) {
	return fm.impl.GetCurrentRules()
}

func (fm *FirewallManager) CheckFirewallStatus() (map[string]any, error) {
	return fm.impl.CheckFirewallStatus()
}

// resolveReservedDomains resolves reserved domains using Chinese DNS
func (fm *FirewallManager) resolveReservedDomains() error {
	if len(fm.reservedDomains) == 0 {
		return nil
	}

	ips, err := ResolveHosts(fm.reservedDomains, fm.cnDNS)
	if err != nil {
		slog.Warn("Failed to resolve reserved domains", "error", err)
		return err
	}
	fm.resolvedDomainIPs = ips
	slog.Info("Resolved reserved domains", "domains", fm.reservedDomains, "ips", ips)
	return nil
}

// FilterIPv4CIDRs validates CIDR list entries and keeps only IPv4 networks,
// normalized to their canonical form. Firewall force sets are IPv4-only
// (nftables "ipv4_addr" interval sets and pf "inet" tables), so invalid
// entries and IPv6 CIDRs are dropped with a warning.
func FilterIPv4CIDRs(cidrs []string) []string {
	var out []string
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		_, ipNet, err := net.ParseCIDR(c)
		if err != nil {
			slog.Warn("invalid force proxy CIDR, skipping", "cidr", c, "error", err)
			continue
		}
		if ipNet.IP.To4() == nil {
			slog.Warn("force proxy CIDR is not IPv4, skipping", "cidr", c)
			continue
		}
		out = append(out, ipNet.String())
	}
	return out
}
