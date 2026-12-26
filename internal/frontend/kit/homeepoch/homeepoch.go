// Package homeepoch counts completions of deferred work that a home page can
// report as pending. core.HomeWorkEpoch and core.HomeWorkSettled are the
// public API; request memos read it here to stamp when their reads began.
package homeepoch

import "sync/atomic"

var epoch atomic.Uint64

// Current identifies the deferred work finished so far.
func Current() uint64 { return epoch.Load() }

// Settled records that deferred work has finished.
func Settled() { epoch.Add(1) }
