package store

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func compactTempDir(configured string) (string, error) {
	dir := configured
	if dir == "" {
		// The pinned SQLite VFS calls GetTempPathW. Go can use GetTempPath2W,
		// which selects a different directory for LocalSystem services.
		var path [windows.MAX_PATH + 1]uint16
		n, err := windows.GetTempPath(uint32(len(path)), &path[0])
		if err != nil {
			return "", fmt.Errorf("select SQLite temporary directory with GetTempPathW: %w", err)
		}
		if n == 0 || n >= uint32(len(path)) {
			return "", fmt.Errorf("GetTempPathW returned an invalid SQLite temporary directory length %d", n)
		}
		dir = filepath.Clean(windows.UTF16ToString(path[:n]))
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("check SQLite temporary directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("SQLite temporary path %q is not a directory", dir)
	}
	return dir, nil
}
