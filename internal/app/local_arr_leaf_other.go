//go:build !windows

package app

import "path/filepath"

func localArrLeafName(path string) string {
	return filepath.Base(path)
}
