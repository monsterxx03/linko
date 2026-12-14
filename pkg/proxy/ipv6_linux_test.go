//go:build linux

package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLinuxDefaultInterface(t *testing.T) {
	out := "default via fe80::1 dev eth0 proto ra metric 100 pref medium\n"
	if got := parseLinuxDefaultInterface(out); got != "eth0" {
		t.Fatalf("parseLinuxDefaultInterface = %q, want eth0", got)
	}
}

func TestLinuxFirewallManager_DisableAndRestoreIPv6(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "linux-ipv6.json")
	curDisableIPv6 := "0"

	lfm := &linuxFirewallManager{
		ipv6StatePath: statePath,
		readFile:      os.ReadFile,
		runCmd: func(stdin string, bin string, args ...string) (string, string, error) {
			switch bin {
			case "ip":
				return "default via fe80::1 dev eth0 proto ra metric 100\n", "", nil
			case "sysctl":
				if args[0] == "-n" {
					return curDisableIPv6 + "\n", "", nil
				}
			case "sudo":
				if args[0] == "tee" && args[1] == statePath {
					return "", "", os.WriteFile(statePath, []byte(stdin), 0o600)
				}
				if args[0] == "sysctl" && args[1] == "-w" {
					parts := strings.SplitN(args[2], "=", 2)
					if len(parts) == 2 {
						curDisableIPv6 = parts[1]
					}
				}
				if args[0] == "rm" {
					_ = os.Remove(statePath)
				}
			}
			return "", "", nil
		},
	}

	lfm.disableInterfaceIPv6()
	if curDisableIPv6 != "1" {
		t.Fatalf("disable_ipv6 = %q, want 1", curDisableIPv6)
	}

	if err := lfm.restoreInterfaceIPv6(); err != nil {
		t.Fatalf("restoreInterfaceIPv6 failed: %v", err)
	}
	if curDisableIPv6 != "0" {
		t.Fatalf("restored disable_ipv6 = %q, want 0", curDisableIPv6)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("expected state file %s to be deleted", statePath)
	}
}
