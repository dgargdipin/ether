//go:build !cgo && goexperiment.simd && (amd64 || arm64) && linux

package usenet

import (
	"bytes"
	"syscall"
	"testing"
)

// indexLineDot works on slices that end where an unreadable page begins. The
// vector loads are bounded by len(s); the tail goes through bytes.IndexByte as
// before, which is safe at a page end.
func TestIndexLineDotAtPageEnd(t *testing.T) {
	page := syscall.Getpagesize()
	mem, err := syscall.Mmap(-1, 0, 2*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Skipf("mmap: %v", err)
	}
	defer syscall.Munmap(mem)
	if err := syscall.Mprotect(mem[page:], syscall.PROT_NONE); err != nil {
		t.Skipf("mprotect: %v", err)
	}
	for size := 0; size <= 300; size++ {
		s := mem[page-size : page]
		copy(s, bytes.Repeat([]byte("ab\r\n.."), size/6+1))
		if got, want := indexLineDot(s), indexLineDotNaive(s); got != want {
			t.Fatalf("size %d: got %d, want %d", size, got, want)
		}
		for i := range s {
			s[i] = 'x'
		}
		if size > 0 {
			s[size-1] = '\n'
		}
		if got := indexLineDot(s); got != -1 {
			t.Fatalf("size %d: got %d", size, got)
		}
		if size >= 2 {
			s[size-2], s[size-1] = '\n', '.'
			if got := indexLineDot(s); got != size-1 {
				t.Fatalf("size %d: last pair: got %d", size, got)
			}
		}
	}
}
