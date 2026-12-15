//go:build !linux && !windows && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package scan

import (
	"os"

	"github.com/braedonsaunders/ether/internal/datafs"
)

func storageFor(dir *os.File) storage {
	info, _ := datafs.Inspect(dir.Name())
	return storage{network: info.Class == datafs.Network, volatile: info.Class == datafs.Network}
}
