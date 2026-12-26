package app

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// cloneFileNative makes dst a reflink of src (XFS, btrfs). dst must not
// exist. It fails without leaving dst behind where the file system cannot
// share blocks, as on ext4.
func cloneFileNative(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cloneErr := unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	if err := errors.Join(cloneErr, out.Close()); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}
