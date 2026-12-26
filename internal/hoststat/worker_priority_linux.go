package hoststat

import "syscall"

// LowerWorkerPriority lowers CPU and I/O priority for a locked, disposable OS thread.
func LowerWorkerPriority() {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, syscall.Gettid(), 10)
	_, _, _ = syscall.Syscall(syscall.SYS_IOPRIO_SET, 1, uintptr(syscall.Gettid()), 3<<13)
}
