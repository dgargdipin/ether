//go:build !windows

package store

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
	"modernc.org/libc"
)

// compactTempDir follows SQLite's Unix VFS directory search. A directory
// can pass the access check even when full, which the planner measures next.
func compactTempDir(configured string) (string, error) {
	// The Unix VFS reads the modernc libc environment. Its snapshot can
	// differ from Go's environment after a call to os.Setenv.
	tls := libc.NewTLS()
	defer tls.Close()
	var env [2]string
	for i, name := range []string{"SQLITE_TMPDIR", "TMPDIR"} {
		key, err := libc.CString(name)
		if err != nil {
			return "", err
		}
		env[i] = libc.GoString(libc.Xgetenv(tls, key))
		libc.Xfree(tls, key)
	}
	for _, dir := range []string{configured, env[0], env[1], "/var/tmp", "/usr/tmp", "/tmp", "."} {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() && unix.Access(dir, unix.W_OK|unix.X_OK) == nil {
			return dir, nil
		}
	}
	return "", errors.New("store: no writable SQLite temporary directory")
}
