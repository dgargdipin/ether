package segcache

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

type systemMountPlatform struct{}

func (systemMountPlatform) unavailableDrive(dir string) bool {
	volume := filepath.VolumeName(dir)
	volume = strings.TrimPrefix(strings.ReplaceAll(volume, "/", `\`), `\\?\`)
	if len(volume) != 2 || volume[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	return err == nil && windows.GetDriveType(root) != windows.DRIVE_FIXED
}

func (systemMountPlatform) shareSignInFailed(dir string, err error) bool {
	volume := strings.ToUpper(strings.ReplaceAll(filepath.VolumeName(dir), "/", `\`))
	if !strings.HasPrefix(volume, `\\`) ||
		(strings.HasPrefix(volume, `\\?\`) && !strings.HasPrefix(volume, `\\?\UNC\`)) ||
		strings.HasPrefix(volume, `\\.\`) {
		return false
	}
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_NETWORK_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_LOGON_FAILURE) ||
		errors.Is(err, windows.ERROR_LOGON_TYPE_NOT_GRANTED) ||
		errors.Is(err, windows.ERROR_INVALID_PASSWORD) ||
		errors.Is(err, windows.ERROR_SESSION_CREDENTIAL_CONFLICT)
}
