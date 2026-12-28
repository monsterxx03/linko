//go:build darwin

package main

import (
	"os/exec"
	"syscall"
)

func targetScopeForPlatform(mitmGID int) (targetGID int, targetCgroup string) {
	gid := 8002
	if mitmGID == gid {
		gid = mitmGID + 1
	}
	return gid, ""
}

// configureTargetProc configures the spawned child process on macOS so that:
//   - it starts its own process group (Setpgid) for clean teardown,
//   - its primary GID is targetGID (matched by scoped pf rules and inherited
//     by all descendant processes), and
//   - its UID and supplementary groups match the invoking non-root user so
//     credentials, home files, and permissions work normally.
//
// darwinMaxGroups matches macOS NGROUPS_MAX (16); passing more groups to
// setgroups(2) fails with EINVAL on Darwin.
const darwinMaxGroups = 16

func configureTargetProc(cmd *exec.Cmd, invoker *invokingUser, targetGID int, _ string) (func(), error) {
	cred := &syscall.Credential{
		Gid: uint32(targetGID),
	}
	if invoker != nil {
		cred.Uid = invoker.uid
		groups := invoker.groups
		if len(groups) > darwinMaxGroups {
			groups = groups[:darwinMaxGroups]
		}
		cred.Groups = groups
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: cred,
	}
	return func() {}, nil
}
