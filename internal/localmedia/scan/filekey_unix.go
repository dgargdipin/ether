//go:build unix

package scan

import (
	"os"
	"syscall"
)

func fileKeyOf(_ string, info os.FileInfo) FileKey {
	if info == nil {
		return FileKey{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileKey{}
	}
	return FileKey{Volume: uint64(st.Dev), Index: uint64(st.Ino)}
}

func deviceClassFor(path string) DeviceClass { return rotationalClass(path) }
