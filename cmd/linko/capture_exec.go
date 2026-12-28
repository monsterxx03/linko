package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type invokingUser struct {
	uid      uint32
	gid      uint32
	username string
	homeDir  string
	groups   []uint32
}

// resolveInvokingUser inspects SUDO_UID / SUDO_GID / SUDO_USER so a child CLI
// launched under `sudo linko capture -- <cmd>` runs with the invoking user's
// normal identity, home directory, credentials, and file permissions.
func resolveInvokingUser() *invokingUser {
	uidStr := strings.TrimSpace(os.Getenv("SUDO_UID"))
	if uidStr == "" {
		return nil
	}
	uidVal, err := strconv.ParseUint(uidStr, 10, 32)
	if err != nil || uidVal == 0 {
		return nil
	}

	u := &invokingUser{
		uid:      uint32(uidVal),
		username: strings.TrimSpace(os.Getenv("SUDO_USER")),
	}
	if gidStr := strings.TrimSpace(os.Getenv("SUDO_GID")); gidStr != "" {
		if gidVal, err := strconv.ParseUint(gidStr, 10, 32); err == nil {
			u.gid = uint32(gidVal)
		}
	}

	var sysUser *user.User
	if u.username != "" {
		sysUser, _ = user.Lookup(u.username)
	}
	if sysUser == nil {
		sysUser, _ = user.LookupId(uidStr)
	}
	if sysUser != nil {
		if u.username == "" {
			u.username = sysUser.Username
		}
		u.homeDir = sysUser.HomeDir
		if u.gid == 0 {
			if gidVal, err := strconv.ParseUint(sysUser.Gid, 10, 32); err == nil {
				u.gid = uint32(gidVal)
			}
		}
		if groupIDs, err := sysUser.GroupIds(); err == nil {
			seen := make(map[uint32]bool, len(groupIDs)+1)
			// Keep the user's primary GID first so platform group-count caps
			// (e.g. macOS NGROUPS_MAX=16) never drop it.
			if u.gid != 0 {
				seen[u.gid] = true
				u.groups = append(u.groups, u.gid)
			}
			for _, g := range groupIDs {
				if gv, err := strconv.ParseUint(g, 10, 32); err == nil {
					id := uint32(gv)
					if !seen[id] {
						seen[id] = true
						u.groups = append(u.groups, id)
					}
				}
			}
		}
	}

	if u.homeDir == "" {
		u.homeDir = os.Getenv("HOME")
	}
	return u
}

// resolveUserCertDir resolves the linko certs directory, preferring the
// invoking user's home directory when running under sudo (where HOME may be
// reset to /root on Linux).
func resolveUserCertDir(invoker *invokingUser) string {
	if invoker != nil && invoker.homeDir != "" {
		candidate := filepath.Join(invoker.homeDir, ".config", "linko", "certs")
		if _, err := os.Stat(filepath.Join(candidate, "ca.crt")); err == nil {
			return candidate
		}
		// Even if ca.crt doesn't exist yet, prefer the invoking user's config dir
		// if current HOME is /root.
		if home, err := os.UserHomeDir(); err != nil || home == "/root" {
			return candidate
		}
	}
	return ""
}

// buildCombinedCABundle writes a world-readable (0644) temporary PEM bundle
// containing the OS root CAs plus linko's CA certificate, and a world-readable
// copy of linko's CA certificate alone (for NODE_EXTRA_CA_CERTS).
// The caller must call cleanup when the child command exits.
func buildCombinedCABundle(caCertPath string) (bundlePath string, caCopyPath string, cleanup func(), err error) {
	caPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		return "", "", func() {}, fmt.Errorf("read CA cert %s: %w", caCertPath, err)
	}

	var combined bytes.Buffer
	for _, sysBundle := range systemCABundleCandidates() {
		if data, rErr := os.ReadFile(sysBundle); rErr == nil && len(data) > 0 {
			combined.Write(data)
			if !bytes.HasSuffix(data, []byte("\n")) {
				combined.WriteByte('\n')
			}
			break
		}
	}
	combined.Write(caPEM)
	if !bytes.HasSuffix(caPEM, []byte("\n")) {
		combined.WriteByte('\n')
	}

	// Write into /tmp (world-traversable) rather than os.TempDir(), because
	// under sudo $TMPDIR may be a 0700 root-only directory that the dropped-
	// privilege child cannot open.
	bundleFile, err := os.CreateTemp("/tmp", "linko-ca-bundle-*.pem")
	if err != nil {
		return "", "", func() {}, fmt.Errorf("create temp CA bundle: %w", err)
	}
	bundlePath = bundleFile.Name()
	if _, err := bundleFile.Write(combined.Bytes()); err != nil {
		_ = bundleFile.Close()
		_ = os.Remove(bundlePath)
		return "", "", func() {}, fmt.Errorf("write temp CA bundle: %w", err)
	}
	if err := bundleFile.Close(); err != nil {
		_ = os.Remove(bundlePath)
		return "", "", func() {}, err
	}
	_ = os.Chmod(bundlePath, 0644)

	caFile, err := os.CreateTemp("/tmp", "linko-ca-*.pem")
	if err != nil {
		_ = os.Remove(bundlePath)
		return "", "", func() {}, fmt.Errorf("create temp CA copy: %w", err)
	}
	caCopyPath = caFile.Name()
	if _, err := caFile.Write(caPEM); err != nil {
		_ = caFile.Close()
		_ = os.Remove(bundlePath)
		_ = os.Remove(caCopyPath)
		return "", "", func() {}, fmt.Errorf("write temp CA copy: %w", err)
	}
	if err := caFile.Close(); err != nil {
		_ = os.Remove(bundlePath)
		_ = os.Remove(caCopyPath)
		return "", "", func() {}, err
	}
	_ = os.Chmod(caCopyPath, 0644)

	cleanup = func() {
		_ = os.Remove(bundlePath)
		_ = os.Remove(caCopyPath)
	}
	return bundlePath, caCopyPath, cleanup, nil
}

func systemCABundleCandidates() []string {
	return []string{
		"/etc/ssl/cert.pem",                  // macOS, Alpine, OpenBSD
		"/etc/ssl/certs/ca-certificates.crt", // Debian/Ubuntu/Gentoo
		"/etc/pki/tls/certs/ca-bundle.crt",   // RHEL/CentOS/Fedora
		"/etc/ssl/ca-bundle.pem",             // openSUSE
	}
}

// buildTargetEnv constructs the environment for the spawned CLI command:
// strips SUDO_* vars, restores invoking user HOME/USER/PATH entries, redirects
// HTTP/HTTPS/ALL proxy env vars to linko's explicit proxy, and configures CA
// trust env vars so common runtimes trust linko's MITM certificate.
func buildTargetEnv(baseEnv []string, invoker *invokingUser, proxyURL, caBundlePath, caCertPath string) []string {
	envMap := make(map[string]string, len(baseEnv)+16)
	order := make([]string, 0, len(baseEnv)+16)

	set := func(k, v string) {
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = v
	}

	for _, kv := range baseEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "SUDO_") {
			continue
		}
		set(k, v)
	}

	if invoker != nil {
		if invoker.homeDir != "" {
			set("HOME", invoker.homeDir)
		}
		if invoker.username != "" {
			set("USER", invoker.username)
			set("LOGNAME", invoker.username)
		}
		// Ensure common user/homebrew bin directories remain on PATH even when
		// sudo sanitizes PATH via secure_path.
		pathVal := envMap["PATH"]
		extraDirs := []string{
			filepath.Join(invoker.homeDir, ".local", "bin"),
			filepath.Join(invoker.homeDir, "bin"),
			"/opt/homebrew/bin",
			"/usr/local/bin",
		}
		existing := make(map[string]bool)
		for p := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
			existing[p] = true
		}
		var prepend []string
		for _, dir := range extraDirs {
			if dir == "" || existing[dir] {
				continue
			}
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				prepend = append(prepend, dir)
				existing[dir] = true
			}
		}
		if len(prepend) > 0 {
			if pathVal != "" {
				set("PATH", strings.Join(prepend, string(os.PathListSeparator))+string(os.PathListSeparator)+pathVal)
			} else {
				set("PATH", strings.Join(prepend, string(os.PathListSeparator)))
			}
		}
	}

	if proxyURL != "" {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			set(k, proxyURL)
		}
		if envMap["NO_PROXY"] == "" && envMap["no_proxy"] == "" {
			set("NO_PROXY", "localhost,127.0.0.1,::1")
			set("no_proxy", "localhost,127.0.0.1,::1")
		}
	}

	if caBundlePath != "" {
		for _, k := range []string{
			"SSL_CERT_FILE",
			"REQUESTS_CA_BUNDLE",
			"CURL_CA_BUNDLE",
			"GIT_SSL_CAINFO",
			"AWS_CA_BUNDLE",
			"DENO_CERT",
		} {
			set(k, caBundlePath)
		}
	}
	if caCertPath != "" {
		set("NODE_EXTRA_CA_CERTS", caCertPath)
	}

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

// resolveTargetBinary locates bin using the prepared target PATH (so binaries
// installed in ~/.local/bin or /opt/homebrew/bin are found under sudo).
func resolveTargetBinary(bin string, targetEnv []string) (string, error) {
	if strings.ContainsRune(bin, os.PathSeparator) {
		return bin, nil
	}
	var pathVal string
	for _, kv := range targetEnv {
		if after, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = after
			break
		}
	}
	for dir := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, bin)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand, nil
		}
	}
	return exec.LookPath(bin)
}

type targetCommandResult struct {
	Argv     []string
	ExitCode int
	TimedOut bool
	Duration time.Duration
	Stdout   string
	Stderr   string
}

// runTargetCommand launches argv as a scoped child process, waits for it to
// finish (or kills its entire process group on timeout/cancellation), and
// returns its exit status and captured output (when captureOutput is true).
func runTargetCommand(
	ctx context.Context,
	argv []string,
	invoker *invokingUser,
	targetGID int,
	targetCgroup string,
	ready ServerReadyInfo,
	timeout time.Duration,
	captureOutput bool,
) (*targetCommandResult, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty target command")
	}

	var caBundlePath, caCopyPath string
	caCleanup := func() {}
	if ready.CACertPath != "" {
		var err error
		caBundlePath, caCopyPath, caCleanup, err = buildCombinedCABundle(ready.CACertPath)
		if err != nil {
			return nil, err
		}
	}
	defer caCleanup()

	targetEnv := buildTargetEnv(os.Environ(), invoker, ready.ExplicitProxyURL, caBundlePath, caCopyPath)
	binPath, err := resolveTargetBinary(argv[0], targetEnv)
	if err != nil {
		return nil, fmt.Errorf("command not found %q: %w", argv[0], err)
	}

	cmd := exec.Command(binPath, argv[1:]...)
	cmd.Env = targetEnv

	var stdoutBuf, stderrBuf bytes.Buffer
	if captureOutput {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
	} else {
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}

	procCleanup, err := configureTargetProc(cmd, invoker, targetGID, targetCgroup)
	if err != nil {
		return nil, err
	}
	defer procCleanup()

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start %q: %w", argv[0], err)
	}

	// Release any start-only resources (like cgroup dir FD) now that the child
	// has been created.
	procCleanup()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	var waitErr error
	timedOut := false

	select {
	case waitErr = <-waitCh:
	case <-timeoutCh:
		timedOut = true
		waitErr = terminateAndWait(cmd.Process.Pid, waitCh)
	case <-ctx.Done():
		waitErr = terminateAndWait(cmd.Process.Pid, waitCh)
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	return &targetCommandResult{
		Argv:     append([]string(nil), argv...),
		ExitCode: exitCode,
		TimedOut: timedOut,
		Duration: time.Since(start),
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
	}, nil
}

// terminateAndWait sends SIGTERM to the target process group, waits up to 2s
// for clean exit, and escalates to SIGKILL only if it is still running.
func terminateAndWait(pid int, waitCh <-chan error) error {
	if pid <= 0 {
		return <-waitCh
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	killTimer := time.NewTimer(2 * time.Second)
	defer killTimer.Stop()
	select {
	case err := <-waitCh:
		return err
	case <-killTimer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return <-waitCh
	}
}

func chownToInvoker(path string, invoker *invokingUser) {
	if invoker == nil || path == "" {
		return
	}
	_ = os.Chown(path, int(invoker.uid), int(invoker.gid))
}
