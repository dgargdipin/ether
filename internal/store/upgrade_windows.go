package store

import "golang.org/x/sys/windows"

func upgradeThreadID() uintptr { return uintptr(windows.GetCurrentThreadId()) }
func lowerUpgradePriority() {
	const threadModeBackgroundBegin = 0x10000
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadPriority")
	_, _, _ = proc.Call(uintptr(windows.CurrentThread()), threadModeBackgroundBegin)
}
