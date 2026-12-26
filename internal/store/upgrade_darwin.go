package store

import "golang.org/x/sys/unix"

func upgradeThreadID() uintptr {
	id, _, _ := unix.RawSyscall(unix.SYS_THREAD_SELFID, 0, 0, 0) //nolint:staticcheck // pthread_threadid_np needs cgo; the scan pause map needs the kernel thread id.
	return id
}
func lowerUpgradePriority() { _ = unix.Setpriority(unix.PRIO_DARWIN_THREAD, 0, unix.PRIO_DARWIN_BG) }
