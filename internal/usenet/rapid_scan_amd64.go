//go:build !cgo && goexperiment.simd && amd64

package usenet

import (
	"math/bits"
	"simd/archsimd"
)

var scanAVX2 = archsimd.X86.AVX2()

// indexLineDot returns the index of the first '.' in s that directly follows
// a '\n' in s, or -1. It compares 64 positions per step against their
// successors.
func indexLineDot(s []byte) int {
	i := 0
	if scanAVX2 {
		lf, dot := archsimd.BroadcastUint8x32('\n'), archsimd.BroadcastUint8x32('.')
		for ; i+65 <= len(s); i += 64 {
			w := s[i : i+65 : i+65]
			a := archsimd.LoadUint8x32(w[0:32]).Equal(lf).And(archsimd.LoadUint8x32(w[1:33]).Equal(dot))
			b := archsimd.LoadUint8x32(w[32:64]).Equal(lf).And(archsimd.LoadUint8x32(w[33:65]).Equal(dot))
			if a.Or(b).ToBits() != 0 {
				return i + bits.TrailingZeros64(uint64(a.ToBits())|uint64(b.ToBits())<<32) + 1
			}
		}
	}
	if j := indexLineDotByDots(s[i:]); j >= 0 {
		return i + j
	}
	return -1
}
