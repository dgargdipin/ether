package segcache

import (
	"errors"
	"os"
)

var (
	errMappedDrive   = errors.New(`Ether runs as a Windows service and can't see mapped drives. Use the network path, such as \\nas\share\folder.`)
	errShareSignIn   = errors.New("The Ether service account can't sign in to this share. It needs an account the NAS accepts.")
	errMissingFolder = errors.New("This folder doesn't exist on this server or in its container. Mount the share there first.")
	errNotFolder     = errors.New("Choose a folder for the cache.")
	errOpenFolder    = errors.New("Ether can't open this folder. Check the path and make sure the folder is available.")
	errWriteFolder   = errors.New("Ether can't write to this folder. Check its write permissions.")
)

// mountPlatform checks the drive and recognizes platform-specific sign-in errors.
type mountPlatform interface {
	unavailableDrive(string) bool
	shareSignInFailed(string, error) bool
}

func mountPathError(platform mountPlatform, dir string, err error, writing bool) error {
	switch {
	case platform.unavailableDrive(dir):
		return errMappedDrive
	case err == nil:
		return nil
	case platform.shareSignInFailed(dir, err):
		return errShareSignIn
	case errors.Is(err, os.ErrNotExist):
		return errMissingFolder
	case writing:
		return errWriteFolder
	default:
		return errOpenFolder
	}
}

// ValidateLocalMount allows a new folder and checks it using Ether's own account.
func ValidateLocalMount(dir string) error {
	if dir == "" {
		return errNotFolder
	}
	platform := systemMountPlatform{}
	if err := mountPathError(platform, dir, nil, false); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err == nil && !info.IsDir() {
		return errNotFolder
	}
	if errors.Is(err, os.ErrNotExist) {
		err = os.MkdirAll(dir, 0755)
	}
	if err != nil {
		return mountPathError(platform, dir, err, true)
	}
	return checkMountWrite(dir)
}

func checkSharedFolder(dir string) error {
	platform := systemMountPlatform{}
	if err := mountPathError(platform, dir, nil, false); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return mountPathError(platform, dir, err, false)
	}
	if !info.IsDir() {
		return errNotFolder
	}
	return nil
}

func checkMountWrite(dir string) error {
	f, err := os.CreateTemp(dir, ".ether-write-check-*")
	if err == nil {
		if err := errors.Join(f.Close(), os.Remove(f.Name())); err != nil {
			return errWriteFolder
		}
		return nil
	}
	platform := systemMountPlatform{}
	if platform.shareSignInFailed(dir, err) {
		// A share can allow reads and deny writes. Check whether Ether can
		// open the folder before reporting a sign-in problem.
		read, openErr := os.Open(dir)
		if openErr == nil {
			_ = read.Close()
			return errWriteFolder
		}
		return mountPathError(platform, dir, openErr, false)
	}
	return mountPathError(platform, dir, err, true)
}
