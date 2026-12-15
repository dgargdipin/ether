package transcode

import (
	"os"
	"syscall"
)

func outputFileIdentity(_ *os.File, st os.FileInfo) ([4]uint64, bool) {
	file, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return [4]uint64{}, false
	}
	return [4]uint64{uint64(file.Dev), file.Ino, uint64(file.Ctimespec.Nano()), uint64(file.Birthtimespec.Nano())}, true
}
