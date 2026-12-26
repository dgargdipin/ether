package hoststat

import "syscall"

// LowerWorkerPriority applies Darwin’s thread-scoped background policy.
func LowerWorkerPriority() { _ = syscall.Setpriority(3, 0, 0x1000) }
