//go:build !windows

package datafs

import (
	"fmt"
	"os"
	"syscall"
)

// SameVolume reports whether two existing paths draw from the same filesystem.
func SameVolume(a, b string) bool {
	same, _ := SameVolumeChecked(a, b)
	return same
}

// SameVolumeChecked requires filesystem identities for both existing paths.
func SameVolumeChecked(a, b string) (bool, error) {
	left, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	right, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	x, xok := left.Sys().(*syscall.Stat_t)
	y, yok := right.Sys().(*syscall.Stat_t)
	if !xok || !yok {
		return false, fmt.Errorf("filesystem identity unavailable for %q and %q", a, b)
	}
	return x.Dev == y.Dev, nil
}
