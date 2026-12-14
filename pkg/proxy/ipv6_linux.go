//go:build linux

package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
)

const linuxIPv6StatePath = "/etc/nftables/linko.ipv6.json"

type linuxIPv6State struct {
	Interface string `json:"interface"`
	PrevValue string `json:"prev_value"`
}

type linuxCmdRunner func(stdin string, name string, args ...string) (stdout string, stderr string, err error)

func defaultLinuxCmdRunner(stdin string, name string, args ...string) (string, string, error) {
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func parseLinuxDefaultInterface(routeOutput string) string {
	for raw := range strings.SplitSeq(routeOutput, "\n") {
		fields := strings.Fields(strings.TrimSpace(raw))
		if len(fields) == 0 || fields[0] != "default" {
			continue
		}
		for i := 1; i+1 < len(fields); i++ {
			if fields[i] == "dev" {
				return fields[i+1]
			}
		}
	}
	return ""
}

func (l *linuxFirewallManager) ipv6StateFile() string {
	if l.ipv6StatePath != "" {
		return l.ipv6StatePath
	}
	return linuxIPv6StatePath
}

func (l *linuxFirewallManager) sysctlKey(iface string) string {
	return "net.ipv6.conf." + iface + ".disable_ipv6"
}

func (l *linuxFirewallManager) detectDefaultIPv6Interface() string {
	runner := l.runCmd
	if runner == nil {
		runner = defaultLinuxCmdRunner
	}
	for _, args := range [][]string{
		{"-6", "route", "show", "default"},
		{"-4", "route", "show", "default"},
	} {
		out, _, err := runner("", "ip", args...)
		if err == nil {
			if iface := parseLinuxDefaultInterface(out); iface != "" {
				return iface
			}
		}
	}
	return ""
}

func (l *linuxFirewallManager) disableInterfaceIPv6() {
	runner := l.runCmd
	if runner == nil {
		runner = defaultLinuxCmdRunner
	}
	readFn := l.readFile
	if readFn == nil {
		readFn = os.ReadFile
	}

	iface := l.detectDefaultIPv6Interface()
	if iface == "" {
		return
	}

	// Preserve existing saved state across repeated starts after a crash.
	if data, err := readFn(l.ipv6StateFile()); err == nil && len(data) > 0 {
		_, _, _ = runner("", "sudo", "sysctl", "-w", l.sysctlKey(iface)+"=1")
		return
	}

	curOut, _, err := runner("", "sysctl", "-n", l.sysctlKey(iface))
	if err != nil {
		slog.Warn("failed to read IPv6 sysctl setting", "interface", iface, "error", err)
		return
	}
	prev := strings.TrimSpace(curOut)
	if prev == "1" {
		return
	}

	state := linuxIPv6State{Interface: iface, PrevValue: prev}
	encoded, err := json.Marshal(state)
	if err != nil {
		return
	}
	if _, stderr, err := runner(string(encoded)+"\n", "sudo", "tee", l.ipv6StateFile()); err != nil {
		slog.Warn("failed to save Linux IPv6 state, skipping auto-disable", "error", err, "stderr", stderr)
		return
	}

	if _, stderr, err := runner("", "sudo", "sysctl", "-w", l.sysctlKey(iface)+"=1"); err != nil {
		slog.Warn("failed to disable IPv6 on Linux interface", "interface", iface, "error", err, "stderr", stderr)
	} else {
		slog.Info("temporarily disabled IPv6 on interface", "interface", iface)
	}
}

func (l *linuxFirewallManager) restoreInterfaceIPv6() error {
	runner := l.runCmd
	if runner == nil {
		runner = defaultLinuxCmdRunner
	}
	readFn := l.readFile
	if readFn == nil {
		readFn = os.ReadFile
	}

	data, err := readFn(l.ipv6StateFile())
	if err != nil || len(data) == 0 {
		return nil
	}

	var state linuxIPv6State
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("parse %s: %w", l.ipv6StateFile(), err)
	}
	if state.Interface != "" && state.PrevValue != "" {
		if _, stderr, err := runner("", "sudo", "sysctl", "-w", l.sysctlKey(state.Interface)+"="+state.PrevValue); err != nil {
			return fmt.Errorf("restore %s=%s: %w (%s)", l.sysctlKey(state.Interface), state.PrevValue, err, stderr)
		}
		slog.Info("restored IPv6 on interface", "interface", state.Interface, "disable_ipv6", state.PrevValue)
	}
	_, _, _ = runner("", "sudo", "rm", "-f", l.ipv6StateFile())
	return nil
}

// RestoreIPv6Rules restores any Linux sysctl IPv6 state saved by a previous
// linko session (used both during normal shutdown and by `linko cleanup`).
func RestoreIPv6Rules() error {
	lfm := &linuxFirewallManager{
		runCmd:   defaultLinuxCmdRunner,
		readFile: os.ReadFile,
	}
	return lfm.restoreInterfaceIPv6()
}
