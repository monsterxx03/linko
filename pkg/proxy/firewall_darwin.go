//go:build darwin

package proxy

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"text/template"
	"time"

	"github.com/monsterxx03/linko/pkg/ipdb"
)

const pfAnchorName = "com.apple/linko"
const pfTableName = "linko_reserved"
const pfForceTableName = "linko_force"
const pfConfPath = "/etc/pf.linko.conf"

type darwinCmdRunner func(ctx context.Context, stdin string, name string, args ...string) (stdout string, stderr string, err error)

type darwinFirewallManager struct {
	fm            *FirewallManager
	runCmd        darwinCmdRunner
	readFile      func(string) ([]byte, error)
	pfEnabledByUs bool
	ipv6StatePath string
}

func defaultDarwinCmdRunner(ctx context.Context, stdin string, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func newFirewallManagerImpl(fm *FirewallManager) FirewallManagerInterface {
	return &darwinFirewallManager{
		fm:       fm,
		runCmd:   defaultDarwinCmdRunner,
		readFile: os.ReadFile,
	}
}

func (d *darwinFirewallManager) SetupFirewallRules() error {
	slog.Info("setting up macOS firewall rules", "proxyPort", d.fm.proxyPort, "dnsPort", d.fm.dnsServerPort)

	// 解析 reserved domains
	slog.Info("resolving reserved domains...")
	if err := d.fm.resolveReservedDomains(); err != nil {
		slog.Warn("Failed to resolve reserved domains", "error", err)
	}

	if d.fm.skipCN {
		slog.Info("loading China IP ranges...")
		if err := ipdb.LoadChinaIPRanges(); err != nil {
			slog.Warn("Failed to load cached China IP ranges", "error", err)
			slog.Info("Run 'linko update-cn-ip' to download China IP data")
		}
	}

	chinaCIDRs, _ := ipdb.GetChinaCIDRs()
	reservedCIDRs := ipdb.GetReservedCIDRs()
	var allCIDRs []string
	if d.fm.skipCN {
		allCIDRs = append(reservedCIDRs, chinaCIDRs...)
	} else {
		allCIDRs = reservedCIDRs
	}
	// 追加域名解析出的 IP
	allCIDRs = append(allCIDRs, d.fm.resolvedDomainIPs...)
	proxyPort := d.fm.proxyPort
	dnsServerPort := d.fm.dnsServerPort
	cnDNS := d.fm.cnDNS
	forceProxyIPs := d.fm.forceProxyIPs

	slog.Info("CIDR summary", "reservedCIDRs", len(reservedCIDRs), "chinaCIDRs", len(chinaCIDRs),
		"resolvedDomainIPs", len(d.fm.resolvedDomainIPs), "totalCIDRs", len(allCIDRs),
		"forceProxyIPs", len(forceProxyIPs))

	slog.Info("rendering firewall rules...")
	ruleConfig, err := d.renderFirewallRules(proxyPort, dnsServerPort, cnDNS, pfTableName, pfForceTableName, allCIDRs, forceProxyIPs)
	if err != nil {
		return fmt.Errorf("failed to render firewall rules: %w", err)
	}

	slog.Info("writing pf config to", "path", pfConfPath)
	if err := d.writeMacOSRules(ruleConfig); err != nil {
		return fmt.Errorf("failed to write MacOS rules: %w", err)
	}

	slog.Info("ensuring pf anchor line in /etc/pf.conf...")
	if err := d.ensurePfAnchorLine(); err != nil {
		return fmt.Errorf("failed to ensure pf anchor line: %w", err)
	}

	slog.Info("loading pf anchor...")
	if err := d.loadMacOSAnchor(); err != nil {
		return fmt.Errorf("failed to load pf anchor: %w", err)
	}

	slog.Info("enabling pf...")
	if err := d.enablePf(); err != nil {
		return fmt.Errorf("failed to enable pf: %w", err)
	}

	if d.fm.redirectOpt.ForceIPv4 && !d.fm.redirectOpt.IsScoped() {
		d.disableInterfaceIPv6(d.getDefaultInterface())
	}

	if !d.fm.redirectOpt.IsScoped() {
		slog.Info("killing existing pf states for redirected ports...")
		d.killPfStates()
	}
	slog.Info("firewall rules setup complete")
	return nil
}

type firewallRuleData struct {
	ProxyPort      string
	DNSPort        string
	CNDNS          []string
	TableName      string
	ForceTableName string
	CIDRs          []string
	ForceProxyIPs  []string
	RedirectDNS    bool
	RedirectPorts  []int // 通用重定向端口列表: 80(HTTP), 443(HTTPS), 22(SSH)
	ForceIPv4      bool
	MITMGID        int
	TargetGID      int
	ExtIf          string // 动态检测的默认网络接口
}

func (d *darwinFirewallManager) renderFirewallRules(proxyPort, dnsPort string, cnDNS []string, tableName string, forceTableName string, cidrs []string, forceProxyIPs []string) (string, error) {
	// 构建重定向端口列表
	var redirectPorts []int
	if d.fm.redirectOpt.RedirectHTTP {
		redirectPorts = append(redirectPorts, 80)
	}
	if d.fm.redirectOpt.RedirectHTTPS {
		redirectPorts = append(redirectPorts, 443)
	}
	if d.fm.redirectOpt.RedirectSSH {
		redirectPorts = append(redirectPorts, 22)
	}

	const ruleTemplate = `# Linko Transparent Proxy Rules
ext_if = "{{.ExtIf}}"
lo_if = "lo0"
linko_port = "{{.ProxyPort}}"
dns_port = "{{.DNSPort}}"

# Options and table definition
table <{{.TableName}}> const { {{range $i, $cidr := .CIDRs}}{{if $i}}, {{end}}{{$cidr}}{{end}} }
table <{{.ForceTableName}}> { {{range $i, $ip := .ForceProxyIPs}}{{if $i}}, {{end}}{{$ip}}{{end}} }

{{if .RedirectDNS}}
rdr pass on $lo_if inet proto udp from $ext_if to any port 53 -> 127.0.0.1 port $dns_port
{{end}}

{{if .RedirectPorts}}
rdr pass on $lo_if inet proto tcp from $ext_if to any port { {{range $i, $port := .RedirectPorts}}{{if $i}}, {{end}}{{$port}}{{end}} } -> 127.0.0.1 port $linko_port
{{end}}

{{if .TargetGID}}
pass out proto tcp from any to <{{.ForceTableName}}> group = {{.TargetGID}} tag FORCE_PROXY

# Filtering rules (scoped to target process GID {{.TargetGID}})
{{if and .ForceIPv4 .RedirectPorts}}
block return-rst out quick on $ext_if inet6 proto tcp from any to any port { {{range $i, $port := .RedirectPorts}}{{if $i}}, {{end}}{{$port}}{{end}} } group = {{.TargetGID}}
{{end}}
{{if and .ForceIPv4 .RedirectDNS}}
block return out quick on $ext_if inet6 proto { udp, tcp } from any to any port 53 group = {{.TargetGID}}
{{end}}
{{if .RedirectDNS}}
pass out on $ext_if route-to $lo_if inet proto udp from $ext_if to any port 53 group = {{.TargetGID}}
{{end}}

{{if .RedirectPorts}}
pass out on $ext_if route-to $lo_if inet proto tcp from $ext_if to any port { {{range $i, $port := .RedirectPorts}}{{if $i}}, {{end}}{{$port}}{{end}} } group = {{.TargetGID}} keep state
{{end}}

pass out quick proto tcp from any to <{{.TableName}}> group = {{.TargetGID}} ! tagged FORCE_PROXY
{{else}}
pass out proto tcp from any to <{{.ForceTableName}}> tag FORCE_PROXY

# Filtering rules (must come after translation)
{{if and .ForceIPv4 .RedirectPorts}}
block return-rst out quick on $ext_if inet6 proto tcp from any to any port { {{range $i, $port := .RedirectPorts}}{{if $i}}, {{end}}{{$port}}{{end}} } group != {{.MITMGID}}
{{end}}
{{if and .ForceIPv4 .RedirectDNS}}
block return out quick on $ext_if inet6 proto { udp, tcp } from any to any port 53 group != {{.MITMGID}}
{{end}}
{{if .RedirectDNS}}
pass out on $ext_if route-to $lo_if inet proto udp from $ext_if to any port 53 group != {{.MITMGID}}
{{end}}

{{if .RedirectPorts}}
pass out on $ext_if route-to $lo_if inet proto tcp from $ext_if to any port { {{range $i, $port := .RedirectPorts}}{{if $i}}, {{end}}{{$port}}{{end}} } group != {{.MITMGID}} keep state
{{end}}

pass out quick proto udp from any to { {{range $i, $ip := .CNDNS}}{{if $i}}, {{end}}{{$ip}}{{end}} } port 53 group = {{.MITMGID}} # skip cn dns for linko itself
pass out quick proto tcp from any to <{{.TableName}}> ! tagged FORCE_PROXY
{{end}}
`

	data := firewallRuleData{
		ProxyPort:      proxyPort,
		DNSPort:        dnsPort,
		CNDNS:          cnDNS,
		TableName:      tableName,
		ForceTableName: forceTableName,
		CIDRs:          cidrs,
		ForceProxyIPs:  forceProxyIPs,
		RedirectDNS:    d.fm.redirectOpt.RedirectDNS,
		RedirectPorts:  redirectPorts,
		ForceIPv4:      d.fm.redirectOpt.ForceIPv4,
		MITMGID:        d.fm.mitmGID,
		TargetGID:      d.fm.redirectOpt.TargetGID,
		ExtIf:          d.getDefaultInterface(),
	}

	var buf bytes.Buffer
	tmpl, err := template.New("pfRules").Parse(ruleTemplate)
	if err != nil {
		return "", fmt.Errorf("failed to parse template: %w", err)
	}

	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template: %w", err)
	}

	return buf.String(), nil
}

// getDefaultInterface returns the network interface used for the default route.
// This handles cases where a Mac has both Ethernet and WiFi connected —
// "en0" is not always the active interface.
func (d *darwinFirewallManager) getDefaultInterface() string {
	stdout, _, err := d.runCmd(context.Background(), "", "route", "-n", "get", "default")
	if err != nil {
		slog.Warn("failed to detect default interface, falling back to en0", "error", err)
		return "en0"
	}

	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "interface:"); ok {
			iface := strings.TrimSpace(after)
			if iface != "" {
				slog.Info("detected default network interface", "interface", iface)
				return iface
			}
		}
	}

	slog.Warn("could not parse default interface, falling back to en0")
	return "en0"
}

func (d *darwinFirewallManager) CleanupFirewallRules() error {
	const cleanupTimeout = 10 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	if _, _, err := d.runCmd(ctx, "", "sudo", "pfctl", "-a", pfAnchorName, "-F", "all"); err != nil {
		return fmt.Errorf("failed to flush linko anchor: %w", err)
	}

	if d.pfEnabledByUs {
		if err := d.disablePf(ctx); err != nil {
			slog.Warn("failed to disable pf", "error", err)
		} else {
			d.pfEnabledByUs = false
		}
	}

	if err := d.removeConfigFile(); err != nil {
		slog.Warn("failed to remove config file", "error", err)
	}

	if err := d.removePfAnchorLine(); err != nil {
		slog.Warn("failed to remove anchor line from /etc/pf.conf", "error", err)
	}

	if err := d.restoreInterfaceIPv6(); err != nil {
		slog.Warn("failed to restore IPv6 interface configuration", "error", err)
	}

	return nil
}

func (d *darwinFirewallManager) disablePf(ctx context.Context) error {
	if _, stderr, err := d.runCmd(ctx, "", "sudo", "pfctl", "-d"); err != nil {
		return fmt.Errorf("pfctl -d failed: %w\nstderr: %s", err, stderr)
	}
	return nil
}

func (d *darwinFirewallManager) isPfEnabled() bool {
	stdout, _, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-s", "info")
	if err != nil {
		slog.Warn("failed to check pf status", "error", err)
		return false
	}
	return strings.Contains(stdout, "Status: Enabled")
}

func (d *darwinFirewallManager) enablePf() error {
	if d.isPfEnabled() {
		slog.Info("pf already enabled, skipping pfctl -e")
		return nil
	}
	if _, stderr, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-e"); err != nil {
		return fmt.Errorf("pfctl -e failed: %w\nstderr: %s", err, stderr)
	}
	d.pfEnabledByUs = true
	return nil
}

// killPfStates terminates existing pf states.
// Any TCP connections established before pf rules were loaded would bypass
// the rdr (redirect) rules, since pf only matches the initial SYN packet.
// Killing those states forces clients to reconnect, at which point the
// new SYN packets will match the rdr rules and get redirected to the proxy.
//
// We use pfctl -k 0.0.0.0/0 to kill all states, which is equivalent to
// "all hosts". Using -k instead of -F state avoids any side effects of
// flushing the entire state table, while achieving the same outcome:
// all existing connections will be re-established and match our rdr rules.
func (d *darwinFirewallManager) killPfStates() {
	if _, stderr, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-k", "0.0.0.0/0"); err != nil {
		slog.Warn("failed to kill IPv4 pf states", "error", err, "stderr", stderr)
	}
	if _, stderr, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-k", "::/0"); err != nil {
		slog.Warn("failed to kill IPv6 pf states", "error", err, "stderr", stderr)
	} else {
		slog.Info("killed all pf states, connections will re-establish through proxy")
	}
}

func (d *darwinFirewallManager) removeConfigFile() error {
	if _, _, err := d.runCmd(context.Background(), "", "sudo", "rm", "-f", pfConfPath); err != nil {
		return fmt.Errorf("failed to remove config file: %w", err)
	}
	return nil
}

func (d *darwinFirewallManager) removePfAnchorLine() error {
	anchorLine := fmt.Sprintf(`load anchor "%s" from "%s"`, pfAnchorName, pfConfPath)

	data, err := d.readFile("/etc/pf.conf")
	if err != nil {
		return fmt.Errorf("failed to read /etc/pf.conf: %w", err)
	}

	if !strings.Contains(string(data), anchorLine) {
		return nil // nothing to remove
	}

	// Filter out the anchor line
	var lines []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) != anchorLine {
			lines = append(lines, line)
		}
	}
	newContent := strings.Join(lines, "\n") + "\n"

	if _, stderr, err := d.runCmd(context.Background(), newContent, "sudo", "tee", "/etc/pf.conf"); err != nil {
		return fmt.Errorf("failed to write /etc/pf.conf: %w\nstderr: %s", err, stderr)
	}
	return nil
}

func (d *darwinFirewallManager) writeMacOSRules(rules string) error {
	if _, stderr, err := d.runCmd(context.Background(), rules, "sudo", "tee", pfConfPath); err != nil {
		return fmt.Errorf("failed to write pf config: %w\nstderr: %s", err, stderr)
	}
	return nil
}

func (d *darwinFirewallManager) loadMacOSAnchor() error {
	if _, stderr, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-f", "/etc/pf.conf"); err != nil {
		return fmt.Errorf("failed to load pf config: %w\nstderr: %s", err, stderr)
	}

	return nil
}

func (d *darwinFirewallManager) ensurePfAnchorLine() error {
	anchorLine := fmt.Sprintf(`load anchor "%s" from "%s"`, pfAnchorName, pfConfPath)

	data, err := d.readFile("/etc/pf.conf")
	if err != nil {
		return fmt.Errorf("failed to read /etc/pf.conf: %w", err)
	}

	if strings.Contains(string(data), anchorLine) {
		return nil
	}

	if _, stderr, err := d.runCmd(context.Background(), anchorLine+"\n", "sudo", "tee", "-a", "/etc/pf.conf"); err != nil {
		return fmt.Errorf("failed to append anchor line to /etc/pf.conf: %w\nstderr: %s", err, stderr)
	}
	return nil
}

func (d *darwinFirewallManager) CheckFirewallStatus() (map[string]any, error) {
	stats := make(map[string]any)

	stdout, _, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-s", "info")
	if err != nil {
		stats["enabled"] = false
		stats["error"] = err.Error()
	} else {
		stats["enabled"] = true
		stats["output"] = stdout
	}

	tableOut, _, _ := d.runCmd(context.Background(), "", "sudo", "pfctl", "-t", pfTableName, "-T", "show")
	stats["table"] = tableOut

	anchorOut, _, _ := d.runCmd(context.Background(), "", "sudo", "pfctl", "-a", pfAnchorName, "-s", "nat")
	stats["anchor_rules"] = anchorOut

	return stats, nil
}

func (d *darwinFirewallManager) GetCurrentRules() ([]FirewallRule, error) {
	stdout, _, err := d.runCmd(context.Background(), "", "sudo", "pfctl", "-a", pfAnchorName, "-s", "nat")
	if err != nil {
		return nil, fmt.Errorf("failed to get MacOS rules: %w", err)
	}

	return d.parseMacOSRules(stdout), nil
}

func (d *darwinFirewallManager) parseMacOSRules(output string) []FirewallRule {
	var rules []FirewallRule
	lines := strings.SplitSeq(output, "\n")

	for line := range lines {
		if strings.Contains(line, "rdr") && strings.Contains(line, "53") {
			rules = append(rules, FirewallRule{
				Protocol: "udp",
				DstPort:  "53",
				Target:   "REDIRECT",
			})
		}
		if strings.Contains(line, "rdr") && strings.Contains(line, "80") {
			rules = append(rules, FirewallRule{
				Protocol: "tcp",
				DstPort:  "80",
				Target:   "REDIRECT",
			})
		}
		if strings.Contains(line, "rdr") && strings.Contains(line, "443") {
			rules = append(rules, FirewallRule{
				Protocol: "tcp",
				DstPort:  "443",
				Target:   "REDIRECT",
			})
		}
	}

	return rules
}
