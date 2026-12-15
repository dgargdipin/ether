//go:build !unix

package perfharness

// peakRSS is unavailable off Unix; the heap numbers still gate.
func peakRSS() int64 { return 0 }
