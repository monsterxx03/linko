//go:build darwin

package proxy

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseNetworkServicesForDevice(t *testing.T) {
	sample := `An asterisk (*) denotes that a network service is disabled.
(1) USB 10/100/1000 LAN
(Hardware Port: USB 10/100/1000 LAN, Device: en7)

(2) USB 10/100/1G/2.5G LAN
(Hardware Port: USB 10/100/1G/2.5G LAN, Device: en8)

(3) USB 2.5G
(Hardware Port: USB 10/100/1G/2.5G LAN, Device: en8)

(*) Disabled LAN
(Hardware Port: USB LAN, Device: en8)

(4) Wi-Fi
(Hardware Port: Wi-Fi, Device: en0)
`

	got := parseNetworkServicesForDevice(sample, "en8")
	want := []string{"USB 10/100/1G/2.5G LAN", "USB 2.5G"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseNetworkServicesForDevice = %v, want %v", got, want)
	}
}

func TestParseServiceIPv6InfoAndGlobalAddrs(t *testing.T) {
	mode, addr, prefix, router := parseServiceIPv6Info(`DHCP Configuration
IP address: 192.168.5.40
IPv6: Automatic
IPv6 IP address: none
IPv6 Router: none`)
	if mode != "Automatic" || addr != "" || prefix != "" || router != "" {
		t.Fatalf("got (%q,%q,%q,%q), want Automatic with empty fields", mode, addr, prefix, router)
	}

	mode, addr, prefix, router = parseServiceIPv6Info(`Manual Configuration
IPv6: Manual
IPv6 IP address: 2001:db8::10
IPv6 Prefix Length: 64
IPv6 Router: 2001:db8::1`)
	if mode != "Manual" || addr != "2001:db8::10" || prefix != "64" || router != "2001:db8::1" {
		t.Fatalf("got (%q,%q,%q,%q), want Manual fields", mode, addr, prefix, router)
	}

	ifOut := `en8: flags=8863<UP,BROADCAST,SMART,RUNNING,SIMPLEX,MULTICAST> mtu 1500
	inet 192.168.5.40 netmask 0xffffff00 broadcast 192.168.5.255
	inet6 fe80::89:bf1a:68cc:b87a%en8 prefixlen 64 secured scopeid 0xd
	inet6 240e:b8f:6bf4:c801:14a4:a38d:163a:edff prefixlen 64 autoconf secured
	inet6 240e:b8f:6bf4:c801:c17b:4e8b:cc3d:d36c prefixlen 64 autoconf temporary`
	addrs := parseGlobalIPv6Addresses(ifOut)
	wantAddrs := []string{
		"240e:b8f:6bf4:c801:14a4:a38d:163a:edff",
		"240e:b8f:6bf4:c801:c17b:4e8b:cc3d:d36c",
	}
	if !slices.Equal(addrs, wantAddrs) {
		t.Fatalf("parseGlobalIPv6Addresses = %v, want %v", addrs, wantAddrs)
	}
}

func TestDarwinFirewallManager_DisableAndRestoreIPv6(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "ipv6-state.json")
	svcModes := map[string]string{
		"USB 10/100/1G/2.5G LAN": "Automatic",
		"USB 2.5G":               "Link-local only",
	}
	var cmds []string

	dfm := &darwinFirewallManager{
		ipv6StatePath: statePath,
		readFile:      os.ReadFile,
		runCmd: func(_ context.Context, stdin string, bin string, args ...string) (string, string, error) {
			full := bin + " " + strings.Join(args, " ")
			cmds = append(cmds, full)
			switch bin {
			case "networksetup":
				if args[0] == "-listnetworkserviceorder" {
					return `(2) USB 10/100/1G/2.5G LAN
(Hardware Port: USB 10/100/1G/2.5G LAN, Device: en8)

(3) USB 2.5G
(Hardware Port: USB 10/100/1G/2.5G LAN, Device: en8)
`, "", nil
				}
				if args[0] == "-getinfo" {
					return "IPv6: " + svcModes[args[1]] + "\n", "", nil
				}
			case "ifconfig":
				return "	inet6 240e:b8f:6bf4:c801::10 prefixlen 64 autoconf secured\n", "", nil
			case "sudo":
				if len(args) >= 2 && args[0] == "tee" && args[1] == statePath {
					return "", "", os.WriteFile(statePath, []byte(stdin), 0o600)
				}
				if len(args) >= 3 && args[0] == "networksetup" {
					switch args[1] {
					case "-setv6off":
						svcModes[args[2]] = "Off"
					case "-setv6automatic":
						svcModes[args[2]] = "Automatic"
					case "-setv6LinkLocal":
						svcModes[args[2]] = "Link-local only"
					}
				}
				if len(args) >= 2 && args[0] == "rm" {
					_ = os.Remove(statePath)
				}
			}
			return "", "", nil
		},
	}

	dfm.disableInterfaceIPv6("en8")

	if svcModes["USB 10/100/1G/2.5G LAN"] != "Off" || svcModes["USB 2.5G"] != "Off" {
		t.Fatalf("expected both en8 services to be Off, got %+v", svcModes)
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "ifconfig en8 inet6 240e:b8f:6bf4:c801::10 delete") {
		t.Fatalf("expected stale global IPv6 address deletion, cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "dscacheutil -flushcache") {
		t.Fatalf("expected DNS cache flush, cmds:\n%s", joined)
	}

	if err := dfm.restoreInterfaceIPv6(); err != nil {
		t.Fatalf("restoreInterfaceIPv6 failed: %v", err)
	}
	if svcModes["USB 10/100/1G/2.5G LAN"] != "Automatic" || svcModes["USB 2.5G"] != "Link-local only" {
		t.Fatalf("restored modes mismatch: %+v", svcModes)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("expected state file %s to be deleted after restore", statePath)
	}
}
