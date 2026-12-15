//go:build !windows

package encguard

import (
	"os"
	"syscall"
)

// BackgroundNice gives a live output about three times the CPU share of an
// on-demand encode when both compete (CFS weights 1024 vs 335).
const BackgroundNice = 5

// lowerEncoderPriority lowers the calling thread; on Linux nice is per
// thread, and a fork inherits it. Lowering is always permitted.
func lowerEncoderPriority() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, BackgroundNice) }

func lowerPreviewPriority() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 19) }

// encoderAttr puts the encoder in its own process group (stop kills the
// group) and, on Linux, ties its life to this guardian's locked thread.
func encoderAttr() *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{Setpgid: true}
	armParentDeath(attr)
	return attr
}

// Own has nothing to set up on Unix: the process group is the ownership.
func Own(*os.Process) (func(), error) { return func() {}, nil }

// Stop kills the encoder's process group.
func Stop(p *os.Process) { _ = syscall.Kill(-p.Pid, syscall.SIGKILL) }
