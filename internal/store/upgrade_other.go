//go:build !linux && !windows && !darwin

package store

func upgradeThreadID() uintptr { return 0 }
func lowerUpgradePriority()    {}
