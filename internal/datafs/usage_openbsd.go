package datafs

import "golang.org/x/sys/unix"

func usage(path string) (total, free int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.F_blocks) * int64(st.F_bsize), st.F_bavail * int64(st.F_bsize), nil
}
