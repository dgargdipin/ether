//go:build !darwin && !linux

package overlays

func posterBurstPeakRSS() uint64 { return 0 }
