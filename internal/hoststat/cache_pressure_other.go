//go:build !darwin

package hoststat

func cacheMemoryPressure() bool { return false }
