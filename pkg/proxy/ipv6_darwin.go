//go:build darwin

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strings"
	"time"
)

const darwinIPv6StatePath = "/etc/pf.linko.ipv6.json"

type darwinIPv6ServiceState struct {
	Service      string `json:"service"`
	Mode         string `json:"mode"` // "Automatic", "LinkLocal", "Manual"
	Address      string `json:"address,omitempty"`
	PrefixLength string `json:"prefix_length,omitempty"`
	Router       string `json:"router,omitempty"`
}

var (
	serviceOrderHeaderRe = regexp.MustCompile(`^\((\d+|\*)\)\s+(.+)$`)
	serviceOrderDeviceRe = regexp.MustCompile(`Device:\s*([^,\)]+)`)
)

// parseNetworkServicesForDevice returns all enabled macOS network service names
// attached to the given BSD device (e.g. "en8").
func parseNetworkServicesForDevice(output, device string) []string {
	var services []string
	var pendingService string

	for raw := range strings.SplitSeq(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if m := serviceOrderHeaderRe.FindStringSubmatch(line); m != nil {
			if m[1] == "*" {
				pendingService = "" // disabled service
			} else {
				pendingService = strings.TrimSpace(m[2])
			}
			continue
		}
		if pendingService != "" {
			if dm := serviceOrderDeviceRe.FindStringSubmatch(line); dm != nil {
				if strings.TrimSpace(dm[1]) == device {
					services = append(services, pendingService)
				}
				pendingService = ""
			}
		}
	}
	return services
}

// parseServiceIPv6Info parses the output of `networksetup -getinfo <service>`.
func parseServiceIPv6Info(output string) (mode, address, prefixLen, router string) {
	for raw := range strings.SplitSeq(output, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "IPv6:"):
			val := strings.TrimSpace(strings.TrimPrefix(line, "IPv6:"))
			switch val {
			case "Automatic":
				mode = "Automatic"
			case "Link-local only":
				mode = "LinkLocal"
			case "Manual":
				mode = "Manual"
			case "Off":
				mode = "Off"
			}
		case strings.HasPrefix(line, "IPv6 IP address:"):
			val := strings.TrimSpace(strings.TrimPrefix(line, "IPv6 IP address:"))
			if val != "none" {
				address = val
			}
		case strings.HasPrefix(line, "IPv6 Prefix Length:"):
			val := strings.TrimSpace(strings.TrimPrefix(line, "IPv6 Prefix Length:"))
			if val != "none" {
				prefixLen = val
			}
		case strings.HasPrefix(line, "IPv6 Router:"):
			val := strings.TrimSpace(strings.TrimPrefix(line, "IPv6 Router:"))
			if val != "none" {
				router = val
			}
		}
	}
	return mode, address, prefixLen, router
}

// parseGlobalIPv6Addresses returns all non-link-local, non-loopback IPv6
// addresses currently configured on an interface from `ifconfig <iface>`.
func parseGlobalIPv6Addresses(ifconfigOut string) []string {
	var addrs []string
	for raw := range strings.SplitSeq(ifconfigOut, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "inet6 ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		addr := fields[1]
		if idx := strings.IndexByte(addr, '%'); idx >= 0 {
			addr = addr[:idx]
		}
		ip := net.ParseIP(addr)
		if ip == nil || ip.To4() != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		addrs = append(addrs, fields[1])
	}
	return addrs
}

func (d *darwinFirewallManager) statePath() string {
	if d.ipv6StatePath != "" {
		return d.ipv6StatePath
	}
	return darwinIPv6StatePath
}

// disableInterfaceIPv6 saves the original IPv6 configuration for all enabled
// macOS network services bound to extIf, disables IPv6 on them, clears any
// lingering global SLAAC addresses, and flushes the macOS DNS cache.
func (d *darwinFirewallManager) disableInterfaceIPv6(extIf string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	orderOut, _, err := d.runCmd(ctx, "", "networksetup", "-listnetworkserviceorder")
	if err != nil {
		slog.Warn("failed to list network services for IPv6 disable", "error", err)
		return
	}

	services := parseNetworkServicesForDevice(orderOut, extIf)
	if len(services) == 0 {
		return
	}

	existing := make(map[string]darwinIPv6ServiceState)
	for _, st := range d.loadSavedIPv6State() {
		existing[st.Service] = st
	}

	var toDisable []string
	for _, svc := range services {
		infoOut, _, err := d.runCmd(ctx, "", "networksetup", "-getinfo", svc)
		if err != nil {
			slog.Warn("failed to inspect IPv6 config for service", "service", svc, "error", err)
			continue
		}
		mode, addr, prefixLen, router := parseServiceIPv6Info(infoOut)
		if mode == "" || mode == "Off" {
			continue
		}
		if _, alreadySaved := existing[svc]; !alreadySaved {
			existing[svc] = darwinIPv6ServiceState{
				Service:      svc,
				Mode:         mode,
				Address:      addr,
				PrefixLength: prefixLen,
				Router:       router,
			}
		}
		toDisable = append(toDisable, svc)
	}

	if len(existing) > 0 && len(toDisable) > 0 {
		states := make([]darwinIPv6ServiceState, 0, len(existing))
		for _, st := range existing {
			states = append(states, st)
		}
		encoded, err := json.MarshalIndent(states, "", "  ")
		if err == nil {
			if _, stderr, werr := d.runCmd(ctx, string(encoded)+"\n", "sudo", "tee", d.statePath()); werr != nil {
				slog.Warn("failed to save IPv6 state file, skipping auto-disable", "error", werr, "stderr", stderr)
				return
			}
		}
	}

	for _, svc := range toDisable {
		if _, stderr, err := d.runCmd(ctx, "", "sudo", "networksetup", "-setv6off", svc); err != nil {
			slog.Warn("failed to disable IPv6 on service", "service", svc, "error", err, "stderr", stderr)
		} else {
			slog.Info("temporarily disabled IPv6 on network service", "service", svc, "interface", extIf)
		}
	}

	// Remove any already-assigned global SLAAC IPv6 addresses and default IPv6 route
	// without bringing down the interface (preserves IPv4 connections/SSH).
	ifOut, _, err := d.runCmd(ctx, "", "ifconfig", extIf)
	if err == nil {
		for _, addr := range parseGlobalIPv6Addresses(ifOut) {
			if _, stderr, derr := d.runCmd(ctx, "", "sudo", "ifconfig", extIf, "inet6", addr, "delete"); derr != nil {
				slog.Debug("failed to delete IPv6 alias", "interface", extIf, "address", addr, "error", derr, "stderr", stderr)
			}
		}
	}
	_, _, _ = d.runCmd(ctx, "", "sudo", "route", "-n", "delete", "-inet6", "default")
	_, _, _ = d.runCmd(ctx, "", "sudo", "dscacheutil", "-flushcache")
	_, _, _ = d.runCmd(ctx, "", "sudo", "killall", "-HUP", "mDNSResponder")
}

func (d *darwinFirewallManager) loadSavedIPv6State() []darwinIPv6ServiceState {
	data, err := d.readFile(d.statePath())
	if err != nil || len(data) == 0 {
		return nil
	}
	var states []darwinIPv6ServiceState
	if err := json.Unmarshal(data, &states); err != nil {
		slog.Warn("failed to parse saved IPv6 state", "path", d.statePath(), "error", err)
		return nil
	}
	return states
}

func (d *darwinFirewallManager) restoreInterfaceIPv6() error {
	states := d.loadSavedIPv6State()
	if len(states) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var errs []error
	for _, st := range states {
		var args []string
		switch st.Mode {
		case "Automatic":
			args = []string{"networksetup", "-setv6automatic", st.Service}
		case "LinkLocal":
			args = []string{"networksetup", "-setv6LinkLocal", st.Service}
		case "Manual":
			if st.Address == "" || st.PrefixLength == "" {
				args = []string{"networksetup", "-setv6automatic", st.Service}
			} else {
				router := st.Router
				if router == "" {
					router = "::"
				}
				args = []string{"networksetup", "-setv6manual", st.Service, st.Address, st.PrefixLength, router}
			}
		default:
			continue
		}

		if _, stderr, err := d.runCmd(ctx, "", "sudo", args...); err != nil {
			errs = append(errs, fmt.Errorf("restore IPv6 for %q (%s): %w (%s)", st.Service, st.Mode, err, stderr))
		} else {
			slog.Info("restored IPv6 on network service", "service", st.Service, "mode", st.Mode)
		}
	}

	if _, stderr, err := d.runCmd(ctx, "", "sudo", "rm", "-f", d.statePath()); err != nil {
		errs = append(errs, fmt.Errorf("remove %s: %w (%s)", d.statePath(), err, stderr))
	}
	return errors.Join(errs...)
}

// RestoreIPv6Rules restores any macOS IPv6 settings saved by a previous linko
// session (used both during normal shutdown and by `linko cleanup`).
func RestoreIPv6Rules() error {
	dfm := &darwinFirewallManager{
		runCmd:   defaultDarwinCmdRunner,
		readFile: os.ReadFile,
	}
	return dfm.restoreInterfaceIPv6()
}
