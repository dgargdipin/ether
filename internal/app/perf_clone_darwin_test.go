package app

import "golang.org/x/sys/unix"

// cloneFileNative makes dst an APFS clone of src. dst must not exist.
func cloneFileNative(src, dst string) error {
	return unix.Clonefile(src, dst, 0)
}
