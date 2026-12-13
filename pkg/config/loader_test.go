package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigLoader_LifecycleAndValidation(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sub", "linko.yaml")

	// 1. LoadConfig creates default config when missing.
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig create default failed: %v", err)
	}
	if cfg.Server.ListenAddr == "" || len(cfg.DNS.DomesticDNS) == 0 || len(cfg.DNS.ForeignDNS) == 0 {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected default config file to be written: %v", err)
	}

	// 2. GenerateConfig fails if file already exists, succeeds for new path.
	if err := GenerateConfig(cfgPath); err == nil {
		t.Fatal("expected GenerateConfig to fail when file already exists")
	}
	cfg2Path := filepath.Join(tmp, "generated.yaml")
	if err := GenerateConfig(cfg2Path); err != nil {
		t.Fatalf("GenerateConfig failed: %v", err)
	}

	// 3. Reload customized YAML.
	cfg.Server.ListenAddr = "127.0.0.1:19890"
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	reloaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig reload failed: %v", err)
	}
	if reloaded.Server.ListenAddr != "127.0.0.1:19890" {
		t.Fatalf("reloaded ListenAddr = %q, want 127.0.0.1:19890", reloaded.Server.ListenAddr)
	}

	// 4. Invalid config rejected.
	badPath := filepath.Join(tmp, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("server:\n  listen_addr: \"\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badPath); err == nil {
		t.Fatal("expected LoadConfig to reject empty server listen_addr")
	}

	// 5. EnsureDirectories creates cert directories.
	cfg.MITM.CACertPath = filepath.Join(tmp, "certs", "ca.crt")
	cfg.MITM.CAKeyPath = filepath.Join(tmp, "certs", "ca.key")
	cfg.MITM.CertCacheDir = filepath.Join(tmp, "certs", "sites")
	if err := EnsureDirectories(cfg); err != nil {
		t.Fatalf("EnsureDirectories failed: %v", err)
	}
	if info, err := os.Stat(cfg.MITM.CertCacheDir); err != nil || !info.IsDir() {
		t.Fatalf("expected cert cache dir to exist: %v", err)
	}
}
