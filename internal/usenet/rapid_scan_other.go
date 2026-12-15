//go:build !cgo && goexperiment.simd && arm64 && !windows

package usenet

// indexLineDot returns the index of the first '.' in s that directly follows
// a '\n' in s, or -1.
func indexLineDot(s []byte) int { return indexLineDotByDots(s) }
