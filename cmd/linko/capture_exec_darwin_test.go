//go:build darwin

package main

import (
	"os/exec"
	"testing"
)

func TestConfigureTargetProc_CapsDarwinGroups(t *testing.T) {
	groups := make([]uint32, 20)
	for i := range groups {
		groups[i] = uint32(20 + i)
	}
	invoker := &invokingUser{
		uid:    501,
		gid:    20,
		groups: groups,
	}
	cmd := exec.Command("/usr/bin/true")
	cleanup, err := configureTargetProc(cmd, invoker, 8002, "")
	if err != nil {
		t.Fatalf("configureTargetProc failed: %v", err)
	}
	defer cleanup()

	cred := cmd.SysProcAttr.Credential
	if cred.Uid != 501 || cred.Gid != 8002 {
		t.Fatalf("unexpected uid/gid: %+v", cred)
	}
	if len(cred.Groups) != darwinMaxGroups {
		t.Fatalf("len(cred.Groups) = %d, want %d", len(cred.Groups), darwinMaxGroups)
	}
	if cred.Groups[0] != 20 {
		t.Fatalf("primary group not preserved first: %v", cred.Groups)
	}
}
