package proxy

import (
	"testing"

	"github.com/monsterxx03/linko/pkg/config"
)

func TestParseUpstreamURL(t *testing.T) {
	tests := []struct {
		in      string
		wantEn  bool
		wantTyp string
		wantAdr string
		wantErr bool
	}{
		{"http://127.0.0.1:7890", true, "http", "127.0.0.1:7890", false},
		{"https://127.0.0.1:7890", true, "http", "127.0.0.1:7890", false},
		{"socks5://127.0.0.1:7891", true, "socks5", "127.0.0.1:7891", false},
		{"socks5h://127.0.0.1:7891", true, "socks5", "127.0.0.1:7891", false},
		{"127.0.0.1:7890", true, "http", "127.0.0.1:7890", false},
		{"ftp://127.0.0.1:21", false, "", "", true},
		{"http://127.0.0.1", false, "", "", true},
	}
	for _, tt := range tests {
		got, err := ParseUpstreamURL(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseUpstreamURL(%q) err=%v, wantErr=%v", tt.in, err, tt.wantErr)
			continue
		}
		if tt.wantErr {
			continue
		}
		if got.Enable != tt.wantEn || got.Type != tt.wantTyp || got.Addr != tt.wantAdr {
			t.Errorf("ParseUpstreamURL(%q) = %+v, want Enable=%v Type=%s Addr=%s", tt.in, got, tt.wantEn, tt.wantTyp, tt.wantAdr)
		}
	}
}

func TestResolveUpstreamPriority(t *testing.T) {
	env := map[string]string{
		"HTTPS_PROXY": "http://127.0.0.1:8080",
	}
	getenv := func(k string) string { return env[k] }
	sysProxy := func() (config.UpstreamConfig, bool) {
		return config.UpstreamConfig{Enable: true, Type: "http", Addr: "127.0.0.1:7890"}, true
	}

	// 1. Flag "none" overrides env and system proxy.
	cfg, src, err := resolveUpstreamWith("none", getenv, sysProxy)
	if err != nil || cfg.Enable || src != "flag:direct" {
		t.Fatalf("flag=none: got (%+v, %q, %v)", cfg, src, err)
	}

	// 2. Explicit flag overrides env and system proxy.
	cfg, src, err = resolveUpstreamWith("socks5://127.0.0.1:9999", getenv, sysProxy)
	if err != nil || !cfg.Enable || cfg.Type != "socks5" || cfg.Addr != "127.0.0.1:9999" || src != "flag" {
		t.Fatalf("explicit flag: got (%+v, %q, %v)", cfg, src, err)
	}

	// 3. Env beats system proxy when flag is empty.
	cfg, src, err = resolveUpstreamWith("", getenv, sysProxy)
	if err != nil || !cfg.Enable || cfg.Addr != "127.0.0.1:8080" || src != "env:HTTPS_PROXY" {
		t.Fatalf("env priority: got (%+v, %q, %v)", cfg, src, err)
	}

	// 4. System proxy used when env is empty.
	cfg, src, err = resolveUpstreamWith("", func(string) string { return "" }, sysProxy)
	if err != nil || !cfg.Enable || cfg.Addr != "127.0.0.1:7890" || src != "system" {
		t.Fatalf("system fallback: got (%+v, %q, %v)", cfg, src, err)
	}

	// 5. Direct when nothing is configured.
	cfg, src, err = resolveUpstreamWith("", func(string) string { return "" }, func() (config.UpstreamConfig, bool) {
		return config.UpstreamConfig{}, false
	})
	if err != nil || cfg.Enable || src != "direct" {
		t.Fatalf("direct fallback: got (%+v, %q, %v)", cfg, src, err)
	}
}
