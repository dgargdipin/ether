//go:build unix

package logfile

import (
	"os"
	"syscall"
)

func crashFileID(_ *os.File, st os.FileInfo) (uint64, uint64) {
	if stat, ok := st.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), uint64(stat.Ino)
	}
	return 0, 0
}
