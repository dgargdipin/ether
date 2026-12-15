package plugins

import (
	"os"

	"golang.org/x/sys/windows"
)

func extendSparseFixture(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	// NTFS allocates the extension unless the file is marked sparse first.
	var written uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &written, nil); err != nil {
		return err
	}
	return f.Truncate(size)
}
