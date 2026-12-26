//go:build !windows

package livestat

import (
	"io/fs"
	"os"
)

// A stat by path is current on every other system this runs on.
func stat(path string) (fs.FileInfo, error) { return os.Stat(path) }
