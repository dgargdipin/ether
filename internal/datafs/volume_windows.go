package datafs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// SameVolume reports whether two existing paths draw from the same filesystem.
func SameVolume(a, b string) bool {
	left, err := volumeRoot(a)
	if err != nil {
		return false
	}
	right, err := volumeRoot(b)
	return err == nil && strings.EqualFold(left, right)
}

// SameVolumeChecked requires canonical volume identities for both existing paths.
func SameVolumeChecked(a, b string) (bool, error) {
	left, err := volumeGUIDPath(a)
	if err != nil {
		return false, err
	}
	right, err := volumeGUIDPath(b)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(filepath.VolumeName(left), filepath.VolumeName(right)), nil
}

func volumeGUIDPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	const volumeNameGUID = 1
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buf[0], uint32(len(buf)), volumeNameGUID)
		if err != nil {
			return "", fmt.Errorf("get volume GUID for %q: %w", path, err)
		}
		if n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			continue
		}
		final := windows.UTF16ToString(buf[:n])
		if !strings.HasPrefix(strings.ToLower(filepath.VolumeName(final)), `\\?\volume{`) {
			return "", fmt.Errorf("volume GUID unavailable for %q", path)
		}
		return final, nil
	}
}

func volumeRoot(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var root [windows.MAX_PATH]uint16
	if err := windows.GetVolumePathName(ptr, &root[0], uint32(len(root))); err != nil {
		return "", err
	}
	var name [windows.MAX_PATH]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(&root[0], &name[0], uint32(len(name))); err == nil {
		return windows.UTF16ToString(name[:]), nil
	}
	return windows.UTF16ToString(root[:]), nil
}
