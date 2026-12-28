//go:build linux

package proxy

import (
	"strings"
	"testing"
)

func TestLinuxFirewallManager_RenderNftablesConfig(t *testing.T) {
	fm := NewFirewallManager(
		"9890",
		"6363",
		[]string{"223.5.5.5", "2400:3200::1", "114.114.114.114"},
		RedirectOption{RedirectDNS: true, RedirectHTTP: true, RedirectHTTPS: true, ForceIPv4: true},
		[]string{"10.20.0.0/16"},
		nil,
		8001,
		false,
	)
	lfm := fm.impl.(*linuxFirewallManager)

	cfg, err := lfm.renderNftablesConfig("9890", "6363", fm.cnDNS, []string{"127.0.0.0/8", "fe80::/10"}, fm.forceProxyIPs)
	if err != nil {
		t.Fatalf("renderNftablesConfig failed: %v", err)
	}

	for _, want := range []string{
		`table ip linko`,
		`table ip6 linko_v6`,
		`udp dport 53 counter reject with icmpv6 type adm-prohibited`,
		`counter reject with tcp reset`,
		`223.5.5.5`,
		`114.114.114.114`,
		`10.20.0.0/16`,
		`dnat to 127.0.0.1:9890`,
		`dnat to 127.0.0.1:6363`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("nftables config missing %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "2400:3200::1") {
		t.Errorf("IPv6 DNS must be filtered from ipv4_addr set:\n%s", cfg)
	}
}

func TestLinuxFirewallManager_RenderNftablesScopedCgroup(t *testing.T) {
	fm := NewFirewallManager(
		"9890",
		"6363",
		[]string{"223.5.5.5"},
		RedirectOption{RedirectHTTPS: true, ForceIPv4: true, TargetCgroup: "/linko_target_42"},
		nil,
		nil,
		8001,
		false,
	)
	lfm := fm.impl.(*linuxFirewallManager)

	cfg, err := lfm.renderNftablesConfig("9890", "6363", fm.cnDNS, []string{"127.0.0.0/8"}, fm.forceProxyIPs)
	if err != nil {
		t.Fatalf("renderNftablesConfig failed: %v", err)
	}

	for _, want := range []string{
		`socket cgroupv2 level 1 "/linko_target_42" jump output_target`,
		`chain output_target`,
		`socket cgroupv2 level 1 "/linko_target_42" jump output_filter_target`,
		`chain output_filter_target`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("scoped nftables config missing %q:\n%s", want, cfg)
		}
	}
}
