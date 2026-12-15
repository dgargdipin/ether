//go:build !windows

package plugins

import "os"

func extendSparseFixture(path string, size int64) error {
	return os.Truncate(path, size)
}
