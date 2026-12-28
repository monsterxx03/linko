package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildTargetEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"SUDO_USER=alice",
		"SUDO_UID=501",
		"SUDO_GID=20",
		"HOME=/root",
		"USER=root",
		"HTTPS_PROXY=http://127.0.0.1:7890",
	}
	invoker := &invokingUser{
		uid:      501,
		gid:      20,
		username: "alice",
		homeDir:  "/Users/alice",
	}

	env := buildTargetEnv(base, invoker, "http://127.0.0.1:54321", "/tmp/bundle.pem", "/tmp/ca.pem")
	got := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			got[k] = v
		}
	}

	for _, stripped := range []string{"SUDO_USER", "SUDO_UID", "SUDO_GID"} {
		if _, exists := got[stripped]; exists {
			t.Errorf("expected %s to be stripped from target env", stripped)
		}
	}
	if got["HOME"] != "/Users/alice" || got["USER"] != "alice" || got["LOGNAME"] != "alice" {
		t.Errorf("user identity env mismatch: HOME=%q USER=%q LOGNAME=%q", got["HOME"], got["USER"], got["LOGNAME"])
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if got[k] != "http://127.0.0.1:54321" {
			t.Errorf("%s = %q, want http://127.0.0.1:54321", k, got[k])
		}
	}
	if got["SSL_CERT_FILE"] != "/tmp/bundle.pem" || got["CURL_CA_BUNDLE"] != "/tmp/bundle.pem" || got["REQUESTS_CA_BUNDLE"] != "/tmp/bundle.pem" {
		t.Errorf("CA bundle env vars mismatch: %+v", got)
	}
	if got["NODE_EXTRA_CA_CERTS"] != "/tmp/ca.pem" {
		t.Errorf("NODE_EXTRA_CA_CERTS = %q, want /tmp/ca.pem", got["NODE_EXTRA_CA_CERTS"])
	}
	if !strings.Contains(got["NO_PROXY"], "localhost") {
		t.Errorf("NO_PROXY = %q, expected localhost", got["NO_PROXY"])
	}
}

func TestBuildCombinedCABundle(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	const fakeCA = "-----BEGIN CERTIFICATE-----\nTESTCA\n-----END CERTIFICATE-----\n"
	if err := os.WriteFile(caPath, []byte(fakeCA), 0600); err != nil {
		t.Fatal(err)
	}

	bundlePath, caCopyPath, cleanup, err := buildCombinedCABundle(caPath)
	if err != nil {
		t.Fatalf("buildCombinedCABundle failed: %v", err)
	}

	data, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatalf("read bundle failed: %v", err)
	}
	if !strings.Contains(string(data), "TESTCA") {
		t.Fatalf("combined bundle missing linko CA")
	}

	copyData, err := os.ReadFile(caCopyPath)
	if err != nil {
		t.Fatalf("read ca copy failed: %v", err)
	}
	if string(copyData) != fakeCA {
		t.Fatalf("ca copy mismatch: %q", string(copyData))
	}

	cleanup()
	if _, err := os.Stat(bundlePath); !os.IsNotExist(err) {
		t.Errorf("expected bundlePath to be removed on cleanup")
	}
	if _, err := os.Stat(caCopyPath); !os.IsNotExist(err) {
		t.Errorf("expected caCopyPath to be removed on cleanup")
	}
}

func TestCaptureSummaryJSON_WithCommand(t *testing.T) {
	sum := captureSummary{
		File:       "out.linko.jsonl",
		Masked:     true,
		DurationMs: 420,
		Upstream:   "http://127.0.0.1:7890",
		Requests:   2,
		Command: &captureCommandSummary{
			Argv:       []string{"agy", "--no-server", "usage"},
			ExitCode:   0,
			DurationMs: 380,
			Stdout:     "ok\n",
			Stderr:     "",
		},
	}

	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	cmdObj, ok := decoded["command"].(map[string]any)
	if !ok {
		t.Fatalf("expected command object in JSON: %s", string(raw))
	}
	if cmdObj["stdout"] != "ok\n" || cmdObj["stderr"] != "" {
		t.Fatalf("unexpected stdout/stderr fields: %+v", cmdObj)
	}
}
