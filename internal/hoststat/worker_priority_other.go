//go:build !linux && !darwin && !windows

package hoststat

func LowerWorkerPriority() {}
