//go:build !windows

package perfharness

import "os"

func truncateSparseVideo(f *os.File, size int64) error {
	return f.Truncate(size)
}
