package perfharness

import (
	"os"

	"golang.org/x/sys/windows"
)

func truncateSparseVideo(f *os.File, size int64) error {
	// Mark the file sparse before extending it so NTFS leaves a hole.
	var written uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &written, nil); err != nil {
		return &os.PathError{Op: "mark sparse", Path: f.Name(), Err: err}
	}
	return f.Truncate(size)
}
