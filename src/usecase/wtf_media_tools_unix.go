//go:build !windows

package usecase

import (
	"os/exec"
	"syscall"
)

// killWithChildren starts cmd in a process group of its own and, when its
// context ends, kills the group.
func killWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
