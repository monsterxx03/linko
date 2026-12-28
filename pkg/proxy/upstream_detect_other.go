//go:build !darwin

package proxy

import "github.com/monsterxx03/linko/pkg/config"

// detectSystemProxy is a no-op on non-macOS platforms; Linux relies on
// environment variables or explicit --upstream flags.
func detectSystemProxy() (config.UpstreamConfig, bool) {
	return config.UpstreamConfig{}, false
}
