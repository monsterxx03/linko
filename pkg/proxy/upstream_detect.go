package proxy

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/monsterxx03/linko/pkg/config"
)

// ResolveUpstream determines the upstream proxy configuration for a capture
// session in priority order:
//  1. Explicit flagValue ("none"/"direct" disables upstream; URL or host:port enables it)
//  2. Process proxy environment variables (HTTPS_PROXY, HTTP_PROXY, ALL_PROXY)
//  3. OS system proxy settings (e.g. macOS scutil --proxy)
//  4. Direct connection (disabled)
func ResolveUpstream(flagValue string) (config.UpstreamConfig, string, error) {
	return resolveUpstreamWith(flagValue, os.Getenv, detectSystemProxy)
}

func resolveUpstreamWith(
	flagValue string,
	getenv func(string) string,
	sysProxyFn func() (config.UpstreamConfig, bool),
) (config.UpstreamConfig, string, error) {
	v := strings.TrimSpace(flagValue)
	if v != "" {
		lower := strings.ToLower(v)
		if lower == "none" || lower == "direct" || lower == "off" {
			return config.UpstreamConfig{Enable: false}, "flag:direct", nil
		}
		cfg, err := ParseUpstreamURL(v)
		if err != nil {
			return config.UpstreamConfig{}, "", err
		}
		return cfg, "flag", nil
	}

	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if raw := strings.TrimSpace(getenv(key)); raw != "" {
			cfg, err := ParseUpstreamURL(raw)
			if err == nil && cfg.Enable {
				return cfg, "env:" + key, nil
			}
		}
	}

	if sysProxyFn != nil {
		if cfg, ok := sysProxyFn(); ok && cfg.Enable {
			return cfg, "system", nil
		}
	}

	return config.UpstreamConfig{Enable: false}, "direct", nil
}

// ParseUpstreamURL parses an upstream proxy specification such as:
//   - "http://127.0.0.1:7890"
//   - "socks5://127.0.0.1:7891"
//   - "socks5h://127.0.0.1:7891"
//   - "127.0.0.1:7890" (defaults to http)
func ParseUpstreamURL(raw string) (config.UpstreamConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return config.UpstreamConfig{Enable: false}, nil
	}

	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil {
		return config.UpstreamConfig{}, fmt.Errorf("invalid upstream proxy %q: %w", raw, err)
	}

	scheme := strings.ToLower(u.Scheme)
	var typ string
	switch scheme {
	case "http", "https":
		typ = "http"
	case "socks5", "socks5h", "socks":
		typ = "socks5"
	default:
		return config.UpstreamConfig{}, fmt.Errorf("unsupported upstream proxy scheme %q (use http or socks5)", u.Scheme)
	}

	if u.Host == "" {
		return config.UpstreamConfig{}, fmt.Errorf("invalid upstream proxy %q: missing host", raw)
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		return config.UpstreamConfig{}, fmt.Errorf("invalid upstream proxy %q: host must include port (e.g. 127.0.0.1:7890)", raw)
	}

	cfg := config.UpstreamConfig{
		Enable: true,
		Type:   typ,
		Addr:   u.Host,
	}
	if u.User != nil {
		cfg.Username = u.User.Username()
		cfg.Password, _ = u.User.Password()
	}
	return cfg, nil
}
