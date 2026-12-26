package store

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func cloneUpgradeSnapshot(src *os.File, tmp string) error {
	// clonefile preserves source permissions. Use the owner-only file
	// copy if we cannot create a private snapshot in a single operation.
	st, err := src.Stat()
	if err != nil {
		return err
	}
	if st.Mode().Perm() != 0o600 {
		return fs.ErrPermission
	}
	return unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, tmp, unix.CLONE_NOOWNERCOPY)
}
