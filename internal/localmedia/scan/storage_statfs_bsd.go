//go:build darwin || freebsd || dragonfly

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
	name := unix.ByteSliceToString(st.Fstypename[:])
	source := unix.ByteSliceToString(st.Mntfromname[:])
	s := bsdStorage(name, source, st.Flags&unix.MNT_LOCAL == 0)
	if !s.volatile {
		if uuid := bsdVolumeUUID(st.Mntonname[:]); uuid != "" {
			s.id = storageID("uuid", uuid)
		}
	}
	return s
}
