package releaseparse

import (
	"strconv"
	"sync/atomic"
	"testing"
)

var parseFreshNames atomic.Uint64

// BenchmarkParseFreshName parses a name not seen before, as the first
// search for a title does.
func BenchmarkParseFreshName(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		n := strconv.FormatUint(parseFreshNames.Add(1), 10)
		_ = Parse("Night.Harbor.S02E05.The.Lighthouse.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP" + n)
	}
}
