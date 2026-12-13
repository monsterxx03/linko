//go:build darwin

package proxy

import (
	"context"
	"strings"
	"testing"
)

func TestDarwinFirewallManager_RenderAndParse(t *testing.T) {
	fm := NewFirewallManager(
		"9890",
		"6363",
		[]string{"223.5.5.5", "114.114.114.114"},
		RedirectOption{RedirectDNS: true, RedirectHTTP: true, RedirectHTTPS: true, RedirectSSH: true, ForceIPv4: true},
		[]string{"10.20.0.0/16"},
		nil,
		8001,
		false,
	)
	dfm := fm.impl.(*darwinFirewallManager)
	dfm.runCmd = func(_ context.Context, _ string, name string, args ...string) (string, string, error) {
		if name == "route" {
			return "   interface: en0\n", "", nil
		}
		return "", "", nil
	}

	rules, err := dfm.renderFirewallRules("9890", "6363", fm.cnDNS, pfTableName, pfForceTableName, []string{"127.0.0.0/8"}, fm.forceProxyIPs)
	if err != nil {
		t.Fatalf("renderFirewallRules failed: %v", err)
	}
	for _, want := range []string{
		`ext_if = "en0"`,
		`linko_port = "9890"`,
		`dns_port = "6363"`,
		`{ 80, 443, 22 }`,
		`10.20.0.0/16`,
		`group != 8001`,
		`block return-rst out quick on $ext_if inet6 proto tcp from any to any port { 80, 443, 22 } group != 8001`,
		`block return out quick on $ext_if inet6 proto { udp, tcp } from any to any port 53 group != 8001`,
		`group = 8001`,
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("rendered rules missing %q:\n%s", want, rules)
		}
	}

	parsed := dfm.parseMacOSRules("rdr pass on lo0 inet proto udp ... port 53 -> ...\nrdr pass on lo0 inet proto tcp ... port 80 -> ...\nrdr pass on lo0 inet proto tcp ... port 443 -> ...\n")
	if len(parsed) != 3 {
		t.Fatalf("parsed rules count = %d, want 3", len(parsed))
	}
}

func TestDarwinFirewallManager_SetupAndCleanup_RespectsExistingPF(t *testing.T) {
	for _, alreadyEnabled := range []bool{false, true} {
		name := "pf_initially_disabled"
		if alreadyEnabled {
			name = "pf_initially_enabled"
		}
		t.Run(name, func(t *testing.T) {
			fm := NewFirewallManager("9890", "6363", []string{"223.5.5.5"}, RedirectOption{RedirectHTTPS: true}, nil, nil, 8001, false)
			dfm := fm.impl.(*darwinFirewallManager)

			var cmds []string
			pfConf := "# existing pf.conf\n"
			dfm.readFile = func(path string) ([]byte, error) {
				if path == "/etc/pf.conf" {
					return []byte(pfConf), nil
				}
				return nil, nil
			}
			dfm.runCmd = func(_ context.Context, stdin string, bin string, args ...string) (string, string, error) {
				full := bin + " " + strings.Join(args, " ")
				cmds = append(cmds, full)
				if bin == "route" {
					return "interface: en0\n", "", nil
				}
				if strings.Contains(full, "pfctl -s info") {
					if alreadyEnabled {
						return "Status: Enabled\n", "", nil
					}
					return "Status: Disabled\n", "", nil
				}
				if strings.Contains(full, "tee -a /etc/pf.conf") {
					pfConf += stdin
				} else if strings.Contains(full, "tee /etc/pf.conf") {
					pfConf = stdin
				}
				return "", "", nil
			}

			if err := fm.SetupFirewallRules(); err != nil {
				t.Fatalf("SetupFirewallRules failed: %v", err)
			}
			if !strings.Contains(pfConf, `load anchor "com.apple/linko"`) {
				t.Fatalf("expected anchor line in /etc/pf.conf, got:\n%s", pfConf)
			}

			if err := fm.CleanupFirewallRules(); err != nil {
				t.Fatalf("CleanupFirewallRules failed: %v", err)
			}
			if strings.Contains(pfConf, `load anchor "com.apple/linko"`) {
				t.Fatalf("anchor line not removed from /etc/pf.conf:\n%s", pfConf)
			}

			joined := strings.Join(cmds, "\n")
			hasEnable := strings.Contains(joined, "pfctl -e")
			hasDisable := strings.Contains(joined, "pfctl -d")
			if alreadyEnabled && (hasEnable || hasDisable) {
				t.Fatalf("must not toggle pfctl -e/-d when pf was already enabled, cmds:\n%s", joined)
			}
			if !alreadyEnabled && (!hasEnable || !hasDisable) {
				t.Fatalf("expected pfctl -e and pfctl -d when pf was disabled, cmds:\n%s", joined)
			}
		})
	}
}
