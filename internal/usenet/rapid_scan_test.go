//go:build !cgo && goexperiment.simd && (amd64 || arm64) && !(windows && arm64)

package usenet

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/yenc"
	"github.com/mnightingale/rapidyenc"
)

// bulkFrameByDots is the scan readBulk used before bulkFrame: one IndexByte
// per '.' in the chunk. It is the reference for the tests below.
func bulkFrameByDots(chunk []byte, last byte) (n int, terminated, malformed bool) {
	prev := last
	for off := 0; ; {
		i := bytes.IndexByte(chunk[off:], '.')
		if i < 0 {
			break
		}
		p := off + i
		if p > 0 {
			prev = chunk[p-1]
		}
		off = p + 1
		if prev != '\n' {
			continue
		}
		if len(chunk)-p >= 3 && chunk[p+1] == '\r' && chunk[p+2] == '\n' {
			return p + 3, true, false
		}
		if chunk[p+1] == '\n' {
			if p == 0 {
				return 0, false, true
			}
			return p, false, false
		}
	}
	return len(chunk), false, false
}

func indexLineDotNaive(s []byte) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '.' && s[i-1] == '\n' {
			return i
		}
	}
	return -1
}

func TestIndexLineDot(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for _, impl := range []struct {
		name string
		f    func([]byte) int
	}{{"native", indexLineDot}, {"dots", indexLineDotByDots}} {
		// Every position of a single pair, and of a decoy before it, in
		// buffers around the vector and word widths, at every alignment.
		for size := 0; size <= 200; size++ {
			for at := 0; at+1 < size; at++ {
				backing := bytes.Repeat([]byte{'x'}, size+9)
				s := backing[size%8 : size%8+size]
				s[at], s[at+1] = '\n', '.'
				if got := impl.f(s); got != at+1 {
					t.Fatalf("%s: size %d pair at %d: got %d", impl.name, size, at, got)
				}
				if at >= 2 {
					s[at-2], s[at-1] = '.', '\n' // ".\n\n.": only the last two are a pair
					if got := impl.f(s); got != at+1 {
						t.Fatalf("%s: size %d decoy before %d: got %d", impl.name, size, at, got)
					}
				}
			}
			s := bytes.Repeat([]byte{'\n'}, size)
			if got := impl.f(s); got != -1 {
				t.Fatalf("%s: %d newlines: got %d", impl.name, size, got)
			}
			s = bytes.Repeat([]byte{'.'}, size)
			if got := impl.f(s); got != -1 {
				t.Fatalf("%s: %d dots: got %d", impl.name, size, got)
			}
		}
		for i := 0; i < 200000; i++ {
			s := make([]byte, rng.Intn(300))
			for j := range s {
				s[j] = "..\n\n\r=ab\x00\xff"[rng.Intn(10)]
				if rng.Intn(4) > 0 {
					s[j] = byte(rng.Intn(256))
				}
			}
			if got, want := impl.f(s), indexLineDotNaive(s); got != want {
				t.Fatalf("%s: %q: got %d, want %d", impl.name, s, got, want)
			}
		}
	}
}

// bulkFrame must cut every chunk exactly where the per-dot scan did.
func TestBulkFrameMatchesDotScan(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	check := func(chunk []byte, last byte) {
		t.Helper()
		n, term, bad := bulkFrame(chunk, last)
		wn, wterm, wbad := bulkFrameByDots(chunk, last)
		if n != wn || term != wterm || bad != wbad {
			t.Fatalf("chunk %q last %q: got (%d,%v,%v), want (%d,%v,%v)", chunk, last, n, term, bad, wn, wterm, wbad)
		}
	}
	pieces := []string{".\r\n", ".\n", "..", ".", "\r\n", "\n", "\r", "=yend size=1\r\n", "abc", "\r\n.\r\n", "\n.\n", "\n..\r\n", "222 0 <x>\r\n"}
	for i := 0; i < 300000; i++ {
		var chunk []byte
		for n := rng.Intn(12); n >= 0; n-- {
			switch rng.Intn(3) {
			case 0:
				chunk = append(chunk, pieces[rng.Intn(len(pieces))]...)
			case 1:
				for k := rng.Intn(140); k > 0; k-- {
					chunk = append(chunk, byte(rng.Intn(256)))
				}
			default:
				for k := rng.Intn(6); k > 0; k-- {
					chunk = append(chunk, ".\r\n="[rng.Intn(4)])
				}
			}
		}
		chunk = append(chunk, '\n') // readBulk only passes whole lines
		check(chunk, "\n\n\n.\ra"[rng.Intn(6)])
	}
	// A terminator at every offset of a realistic article body, with a
	// pipelined reply behind it.
	article, err := yenc.EncodeBytes(randData(3, 20000), yenc.EncodeOptions{Name: "a.bin", LineLength: 128})
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(article, []byte("\n"))
	for cut := 1; cut <= len(lines); cut++ {
		for _, term := range []string{".\r\n", ".\n", "..dot stuffed\r\n.\r\n"} {
			chunk := append(bytes.Join(lines[:cut], nil), term...)
			chunk = append(chunk, "222 0 <next@x>\r\n=ybegin line=128 size=1 name=n\r\n.\r\n"...)
			check(chunk, '\n')
		}
	}
}

func BenchmarkBulkScan(b *testing.B) {
	wire, _ := benchmarkBodyFixture(b, 768<<10, 128)
	const chunk = 32 << 10
	scans := []struct {
		name string
		f    func([]byte, byte) (int, bool, bool)
	}{
		{"dots", bulkFrameByDots},
		{"frame", bulkFrame},
		{"bytesIndex", func(c []byte, last byte) (int, bool, bool) {
			if i := bytes.Index(c, []byte("\n.")); i >= 0 {
				return i, false, false
			}
			return len(c), false, false
		}},
	}
	for _, s := range scans {
		b.Run(fmt.Sprintf("scan=%s", s.name), func(b *testing.B) {
			b.SetBytes(int64(len(wire)))
			for i := 0; i < b.N; i++ {
				for off := 0; off < len(wire); {
					c := wire[off:min(off+chunk, len(wire))]
					c = c[:bytes.LastIndexByte(c, '\n')+1]
					n, _, _ := s.f(c, '\n')
					if s.name == "bytesIndex" {
						// Stops at every line-start dot; step over it.
						for n < len(c) {
							m, _, _ := s.f(c[n:], '\n')
							n += m
							if m == 0 {
								n++
							}
						}
					}
					off += len(c)
				}
			}
		})
	}
}

// Bytes past len(s), even within its capacity, never affect the result: a
// '\n' as the last byte of s followed by a '.' outside it is not a match.
func TestIndexLineDotStopsAtSliceEnd(t *testing.T) {
	for _, impl := range []struct {
		name string
		f    func([]byte) int
	}{{"native", indexLineDot}, {"dots", indexLineDotByDots}} {
		for size := 0; size <= 200; size++ {
			backing := bytes.Repeat([]byte("\n."), (size+130)/2+1)
			for i := 0; i < size; i++ {
				backing[i] = 'x'
			}
			if size > 0 {
				backing[size-1] = '\n'
			}
			backing[size] = '.'
			for _, s := range [][]byte{backing[:size], backing[:size:size]} {
				if got := impl.f(s); got != -1 {
					t.Fatalf("%s: size %d: got %d past the end", impl.name, size, got)
				}
			}
		}
	}
}

// bulkFrame on hand-picked chunks; last is the byte before the chunk.
func TestBulkFrameCases(t *testing.T) {
	for _, tc := range []struct {
		chunk                 string
		last                  byte
		n                     int
		terminated, malformed bool
	}{
		{".\r\n", '\n', 3, true, false},           // terminator at position 0
		{".\r\n", 'x', 3, false, false},           // dot at 0 that does not start a line
		{".\n", '\n', 0, false, true},             // LF-only terminator with nothing before it
		{"..stuffed\r\n", '\n', 11, false, false}, // dot-stuffed line at position 0
		{"abc\r\n..stuffed\r\n.\r\n223 0\r\n", '\n', 19, true, false},
		{"abc\n..stuffed\n.\n223 0\n", '\n', 14, false, false}, // bare LF lines: stop before the terminator
		{"abc\r\n.x\r\n", '\n', 9, false, false},               // dot line that is neither
		{"abc\r\n.\r\n", '\r', 8, true, false},
		{"\r\n.\r\n", '.', 5, true, false},
		{"=yend size=1\r\n.\r\n=ybegin\r\n.\r\n", '\n', 17, true, false},
	} {
		n, term, bad := bulkFrame([]byte(tc.chunk), tc.last)
		if n != tc.n || term != tc.terminated || bad != tc.malformed {
			t.Errorf("%q last %q: got (%d,%v,%v), want (%d,%v,%v)", tc.chunk, tc.last, n, term, bad, tc.n, tc.terminated, tc.malformed)
		}
		wn, wterm, wbad := bulkFrameByDots([]byte(tc.chunk), tc.last)
		if n != wn || term != wterm || bad != wbad {
			t.Errorf("%q last %q: differs from the per-dot scan (%d,%v,%v)", tc.chunk, tc.last, wn, wterm, wbad)
		}
	}
}

type chunkReader struct {
	r *bytes.Reader
	n int
}

func (c *chunkReader) Read(p []byte) (int, error) { return c.r.Read(p[:min(len(p), c.n)]) }

// Whole articles whose terminator lands at every offset of a 64-byte vector
// step decode, and leave the next pipelined reply in place.
func TestRapidTerminatorAtEveryVectorOffset(t *testing.T) {
	if rapidyenc.DecodeKernel() == "generic" {
		t.Skip("requires the SIMD decoder")
	}
	const next = "223 next\r\n"
	for _, tc := range []struct {
		name string
		data []byte
		dots bool
	}{
		{"random", randData(5, 20000), false},
		{"dot-stuffed lines", bytes.Repeat([]byte{4}, 20000), true}, // 4+42 = '.'
	} {
		for pad := 0; pad < 130; pad++ {
			opt := yenc.EncodeOptions{Name: strings.Repeat("n", pad+1), LineLength: 128}
			article, err := yenc.EncodeBytes(tc.data, opt)
			if err != nil {
				t.Fatal(err)
			}
			if tc.dots {
				// The encoder escapes a leading dot; stuff it the NNTP way instead.
				article = bytes.ReplaceAll(article, []byte("\n=n"), []byte("\n.."))
			}
			wire := append(article, ".\r\n"+next...)
			for _, chunk := range []int{0, 1000, 4093} {
				var r io.Reader = bytes.NewReader(wire)
				if chunk > 0 {
					r = &chunkReader{bytes.NewReader(wire), chunk}
				}
				c := &Conn{r: bufio.NewReaderSize(r, 128<<10)}
				br := &BodyReader{c: c, end: func(err error) error { return err }}
				p, err := decodeBody(br, nil)
				if err != nil {
					t.Fatalf("%s pad %d chunk %d: %v", tc.name, pad, chunk, err)
				}
				if !bytes.Equal(p.Data, tc.data) || !p.Trailer.HasCRC {
					t.Fatalf("%s pad %d chunk %d: wrong payload or trailer", tc.name, pad, chunk)
				}
				if err := br.Close(); err != nil {
					t.Fatal(err)
				}
				if got, err := c.r.ReadString('\n'); err != nil || got != next {
					t.Fatalf("%s pad %d chunk %d: next reply %q: %v", tc.name, pad, chunk, got, err)
				}
			}
		}
	}
}
