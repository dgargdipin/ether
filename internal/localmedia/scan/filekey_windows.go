//go:build windows

package scan

import (
	"os"

	"golang.org/x/sys/windows"
)

// fileKeyOf uses volume serial + file index from
// GetFileInformationByHandle — the stable identity that survives renames
// on NTFS and ReFS.
func fileKeyOf(path string, _ os.FileInfo) FileKey {
	p, err := windows.UTF16PtrFromString(windowsLongPath(path))
	if err != nil {
		return FileKey{}
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return FileKey{}
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return FileKey{}
	}
	idx := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	if idx == ^uint64(0) {
		// ReFS 128-bit file IDs that do not fit in 64 bits report
		// INVALID_FILE_ID (all 1s); clear the index so fallback pairing runs.
		idx = 0
	}
	return FileKey{
		Volume: uint64(info.VolumeSerialNumber),
		Index:  idx,
	}
}

func deviceClassFor(string) DeviceClass { return ClassUnknown }
