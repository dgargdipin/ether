package scan

import (
	"os"

	"golang.org/x/sys/unix"
)

func storageFor(dir *os.File) storage {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &st); err != nil {
		return storage{}
	}
	return bsdStorage(unix.ByteSliceToString(st.F_fstypename[:]),
		unix.ByteSliceToString(st.F_mntfromname[:]), st.F_flags&unix.MNT_LOCAL == 0)
}
