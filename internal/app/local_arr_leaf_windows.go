package app

import (
	"path/filepath"
	"syscall"
)

// Match EvalSymlinks' filename spelling on Windows, including short names.
func localArrLeafName(path string) string {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return filepath.Base(path)
	}
	var data syscall.Win32finddata
	handle, err := syscall.FindFirstFile(name, &data)
	if err != nil {
		return filepath.Base(path)
	}
	_ = syscall.FindClose(handle)
	return syscall.UTF16ToString(data.FileName[:])
}
