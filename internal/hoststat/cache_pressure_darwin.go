//go:build darwin

package hoststat

import "golang.org/x/sys/unix"

func cacheMemoryPressure() bool {
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	return err == nil && level > 1
}
