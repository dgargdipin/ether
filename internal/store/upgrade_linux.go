package store

import "syscall"

func upgradeThreadID() uintptr { return uintptr(syscall.Gettid()) }
func lowerUpgradePriority() {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, syscall.Gettid(), 10)
	_, _, _ = syscall.Syscall(syscall.SYS_IOPRIO_SET, 1, upgradeThreadID(), 3<<13)
}
