//go:build !linux && !darwin

package store

import (
	"errors"
	"os"
)

func cloneUpgradeSnapshot(_ *os.File, _ string) error {
	return errors.ErrUnsupported
}
