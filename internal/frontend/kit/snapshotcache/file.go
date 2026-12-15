package snapshotcache

import (
	"fmt"
	"os"
)

// SizeError reports a snapshot whose file length differs from its recorded length.
type SizeError struct {
	Expected int64
	Actual   int64
}

func (e *SizeError) Error() string {
	return fmt.Sprintf("snapshot length is %d bytes, expected %d", e.Actual, e.Expected)
}

// OpenChecked opens a snapshot and checks the opened handle. Missing files
// can be identified with errors.Is(err, os.ErrNotExist).
func OpenChecked(path string, expected int64) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && info.Size() != expected {
		err = &SizeError{Expected: expected, Actual: info.Size()}
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
