package nzb

import (
	"bytes"
	"fmt"
	"testing"
)

func BenchmarkSubsetMeta(b *testing.B) {
	for _, n := range []int{5500, 82000} {
		f := &File{Subject: fmt.Sprintf("\"Harbor.mkv\" yEnc (1/%d)", n), Groups: []string{"alt.binaries.test"}, Segments: make([]Segment, n)}
		for i := range f.Segments {
			f.Segments[i] = Segment{Number: i + 1, Bytes: 793456, MessageID: fmt.Sprintf("%032x@example.invalid", i)}
			if i%1000 == 0 {
				f.Segments[i].Alternates = []string{fmt.Sprintf("fill&%d@example.invalid", i)}
			}
		}
		doc := &NZB{Files: []*File{f}}
		keep := func(*File) bool { return true }
		data, ok := doc.SubsetMeta(keep, nil)
		if !ok {
			b.Fatal("empty subset")
		}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			var out []byte
			for b.Loop() {
				out, _ = doc.SubsetMeta(keep, nil)
			}
			if !bytes.Equal(data, out) {
				b.Fatal("inconsistent subset")
			}
		})
	}
}
