package scan

import (
	"os"

	"golang.org/x/sys/unix"
)

func storageFor(dir *os.File) storage {
	var st unix.Statvfs_t
	if err := unix.Fstatvfs(int(dir.Fd()), &st); err != nil {
		return storage{}
	}
	return bsdStorage(unix.ByteSliceToString(st.Fstypename[:]),
		unix.ByteSliceToString(st.Mntfromname[:]), st.Flag&unix.MNT_LOCAL == 0)
}
