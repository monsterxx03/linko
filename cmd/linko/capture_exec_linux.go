//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/monsterxx03/linko/pkg/proxy"
)

func targetScopeForPlatform(_ int) (targetGID int, targetCgroup string) {
	return 0, fmt.Sprintf("/linko_target_%d", os.Getpid())
}

// configureTargetProc configures the spawned child process on Linux to launch
// directly inside targetCgroup (matched by scoped nftables rules and inherited
// by all descendants) while dropping privileges back to the invoking user.
func configureTargetProc(cmd *exec.Cmd, invoker *invokingUser, _ int, targetCgroup string) (func(), error) {
	attr := &syscall.SysProcAttr{
		Setpgid: true,
	}
	if invoker != nil {
		attr.Credential = &syscall.Credential{
			Uid:    invoker.uid,
			Gid:    invoker.gid,
			Groups: invoker.groups,
		}
	}

	var cgFile *os.File
	if targetCgroup != "" {
		var err error
		cgFile, err = os.Open(proxy.TargetCgroupFullPath(targetCgroup))
		if err != nil {
			return nil, fmt.Errorf("open target cgroup %s: %w", targetCgroup, err)
		}
		attr.UseCgroupFD = true
		attr.CgroupFD = int(cgFile.Fd())
	}

	cmd.SysProcAttr = attr

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if cgFile != nil {
				_ = cgFile.Close()
			}
		})
	}
	return cleanup, nil
}
