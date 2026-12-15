//go:build windows

package mediaproc

import (
	"os/exec"
	"syscall"

	"github.com/braedonsaunders/ether/internal/encguard"
	"golang.org/x/sys/windows"
)

func Prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
}

// Closing a kill-on-close job terminates the encoder and its descendants.
func Own(cmd *exec.Cmd) (func(), error) { return encguard.Own(cmd.Process) }
func Stop(cmd *exec.Cmd)                { _ = cmd.Process.Kill() }
