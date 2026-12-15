//go:build unix

package perfharness

import (
	"runtime"
	"syscall"
)

// peakRSS is the process's peak resident set size so far, in bytes,
// from getrusage. Generation streams, so after the first scan this is
// the scan's peak unless generation peaked higher, which the report's
// heap numbers would contradict.
func peakRSS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss // bytes on macOS
	}
	return ru.Maxrss * 1024 // KiB on Linux
}
