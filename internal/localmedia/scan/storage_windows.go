package scan

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	volumeNameGUID = 1
	fileNameOpened = 8
)

var wnetGetConnection = windows.NewLazySystemDLL("mpr.dll").NewProc("WNetGetConnectionW")

func storageFor(dir *os.File) storage {
	h := windows.Handle(dir.Fd())
	resolved := windowsPathOnHandle(h, fileNameOpened)
	if resolved == "" {
		resolved = dir.Name()
	}
	drive, share := windowsMountPath(resolved)
	if share != "" {
		return storage{id: storageID("smb", share), network: true, volatile: true}
	}
	s := storage{}
	if drive != "" {
		root, _ := windows.UTF16PtrFromString(drive + `\`)
		s.network = windows.GetDriveType(root) == windows.DRIVE_REMOTE
		s.volatile = s.network
	}
	if s.network {
		if share := windowsShare(drive); share != "" {
			s.id = storageID("smb", share)
			return s
		}
	}
	if guidPath := windowsPathOnHandle(h, volumeNameGUID|fileNameOpened); guidPath != "" {
		guid, _, ok := strings.Cut(strings.TrimPrefix(guidPath, `\\?\`), `\`)
		if ok && strings.HasPrefix(guid, "Volume{") {
			return storage{id: storageID("guid", strings.ToLower(guid))}
		}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err == nil && info.VolumeSerialNumber != 0 {
		s.id = storageID("serial", strconv.FormatUint(uint64(info.VolumeSerialNumber), 10))
	}
	return s
}

func windowsMountPath(path string) (drive, share string) {
	if strings.HasPrefix(strings.ToLower(path), `\\?\unc\`) {
		path = `\\` + path[len(`\\?\UNC\`):]
	} else {
		path = strings.TrimPrefix(path, `\\?\`)
	}
	volume := filepath.VolumeName(path)
	switch {
	case len(volume) == 2 && volume[1] == ':':
		return volume, ""
	case strings.HasPrefix(volume, `\\`) && !strings.HasPrefix(volume, `\\.\`):
		return "", strings.ToLower(volume)
	default:
		return "", ""
	}
}

func windowsPathOnHandle(h windows.Handle, flags uint32) string {
	var buf [512]uint16
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), flags)
	if err != nil {
		return ""
	}
	if n < uint32(len(buf)) {
		return windows.UTF16ToString(buf[:n])
	}
	long := make([]uint16, n)
	n, err = windows.GetFinalPathNameByHandle(h, &long[0], uint32(len(long)), flags)
	if err != nil || n >= uint32(len(long)) {
		return ""
	}
	return windows.UTF16ToString(long[:n])
}

func windowsShare(drive string) string {
	local, err := windows.UTF16PtrFromString(drive)
	if err != nil || wnetGetConnection.Find() != nil {
		return ""
	}
	var remote [32768]uint16
	length := uint32(len(remote))
	code, _, _ := wnetGetConnection.Call(uintptr(unsafe.Pointer(local)),
		uintptr(unsafe.Pointer(&remote[0])), uintptr(unsafe.Pointer(&length)))
	runtime.KeepAlive(local)
	if code != 0 {
		return ""
	}
	return strings.ToLower(windows.UTF16ToString(remote[:]))
}
