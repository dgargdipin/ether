//go:build !windows

package mediaproc

import (
	"os/exec"
	"syscall"
)

func Prepare(cmd *exec.Cmd) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	cmd.SysProcAttr = attr
}
func Own(*exec.Cmd) (func(), error) { return func() {}, nil }
func Stop(cmd *exec.Cmd)            { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
