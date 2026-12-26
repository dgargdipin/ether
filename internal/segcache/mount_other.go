//go:build !windows

package segcache

type systemMountPlatform struct{}

func (systemMountPlatform) unavailableDrive(string) bool         { return false }
func (systemMountPlatform) shareSignInFailed(string, error) bool { return false }
