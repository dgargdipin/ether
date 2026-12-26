package store

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func cloneUpgradeSnapshot(src *os.File, tmp string) error {
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())), dst.Close())
}
