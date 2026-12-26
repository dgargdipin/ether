//go:build windows

package datafs

import (
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func usage(path string) (total, free int64, err error) {
	// This Win32 call does not get the long-path handling of Go's file APIs.
	// Make the path absolute before adding a prefix that disables Win32 path
	// normalization. Keep the directory itself for mounted volumes and quotas.
	path, err = syscall.FullPath(path)
	if err != nil {
		return 0, 0, err
	}
	const longPathThreshold = windows.MAX_PATH - 12
	unc := false
	switch {
	case strings.HasPrefix(path, `\\?\`):
		unc = len(path) >= 8 && strings.EqualFold(path[4:8], `UNC\`)
	case strings.HasPrefix(path, `\\.\`), strings.HasPrefix(path, `\??\`):
		// Keep device paths as supplied.
	case strings.HasPrefix(path, `\\`):
		unc = true
		if len(path) >= longPathThreshold {
			path = `\\?\UNC\` + path[2:]
		}
	case len(path) >= longPathThreshold:
		path = `\\?\` + path
	}
	if unc && !strings.HasSuffix(path, `\`) {
		path += `\`
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var freeAvail, totalBytes uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeAvail, &totalBytes, nil); err != nil {
		return 0, 0, err
	}
	return int64(totalBytes), int64(freeAvail), nil
}
