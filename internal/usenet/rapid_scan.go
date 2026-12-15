//go:build !cgo && goexperiment.simd && (amd64 || arm64) && !(windows && arm64)

package usenet

import "bytes"

// indexLineDotByDots is indexLineDot with one IndexByte per '.' in s.
func indexLineDotByDots(s []byte) int {
	for off := 1; off < len(s); {
		i := bytes.IndexByte(s[off:], '.')
		if i < 0 {
			break
		}
		if off += i; s[off-1] == '\n' {
			return off
		}
		off++
	}
	return -1
}

// bulkFrame returns how much of chunk, buffered wire bytes ending on a line
// boundary, may go upstream. last is the byte before chunk. It stops after
// the NNTP terminator (terminated) or before an LF-only one, which is left to
// the line path; malformed reports an LF-only terminator with nothing in
// front of it.
func bulkFrame(chunk []byte, last byte) (n int, terminated, malformed bool) {
	p := -1
	if last == '\n' && chunk[0] == '.' {
		p = 0
	}
	for off := 0; ; off = p + 1 {
		if off > 0 || p < 0 {
			i := indexLineDot(chunk[off:])
			if i < 0 {
				return len(chunk), false, false
			}
			p = off + i
		}
		// chunk[p] starts a line; chunk ends in '\n', so p+1 is in range.
		if len(chunk)-p >= 3 && chunk[p+1] == '\r' && chunk[p+2] == '\n' {
			return p + 3, true, false
		}
		if chunk[p+1] == '\n' { // LF-only terminator: not the CRLF framing upstream needs
			if p == 0 {
				return 0, false, true
			}
			return p, false, false
		}
	}
}
