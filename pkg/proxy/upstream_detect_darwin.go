//go:build darwin

package proxy

import (
	"context"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/monsterxx03/linko/pkg/config"
)

// detectSystemProxy reads the active macOS system proxy via `scutil --proxy`.
func detectSystemProxy() (config.UpstreamConfig, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "scutil", "--proxy").Output()
	if err != nil {
		return config.UpstreamConfig{}, false
	}
	return parseScutilProxy(string(out))
}

func parseScutilProxy(output string) (config.UpstreamConfig, bool) {
	kv := make(map[string]string)
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}

	// Prefer HTTPS proxy, then HTTP proxy, then SOCKS proxy.
	candidates := []struct {
		enableKey string
		hostKey   string
		portKey   string
		typ       string
	}{
		{"HTTPSEnable", "HTTPSProxy", "HTTPSPort", "http"},
		{"HTTPEnable", "HTTPProxy", "HTTPPort", "http"},
		{"SOCKSEnable", "SOCKSProxy", "SOCKSPort", "socks5"},
	}

	for _, c := range candidates {
		if kv[c.enableKey] != "1" {
			continue
		}
		host := kv[c.hostKey]
		portStr := kv[c.portKey]
		port, err := strconv.Atoi(portStr)
		if host == "" || err != nil || port <= 0 || port > 65535 {
			continue
		}
		return config.UpstreamConfig{
			Enable: true,
			Type:   c.typ,
			Addr:   net.JoinHostPort(host, portStr),
		}, true
	}

	return config.UpstreamConfig{}, false
}
