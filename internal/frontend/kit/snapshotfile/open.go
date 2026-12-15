// Package snapshotfile checks immutable cache files before they are served.
package snapshotfile

import (
	"fmt"
	"io"
	"os"
)

// Open checks the length on the opened descriptor. Missing files match
// os.ErrNotExist and short files match io.ErrUnexpectedEOF.
func Open(path string, size int64) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		switch {
		case info.Size() < size:
			err = fmt.Errorf("%s: %w", path, io.ErrUnexpectedEOF)
		case info.Size() != size || !info.Mode().IsRegular():
			err = fmt.Errorf("%s: invalid snapshot file", path)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
