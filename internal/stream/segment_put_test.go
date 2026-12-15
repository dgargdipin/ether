package stream

import (
	"bytes"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func putTestSegment(rng *rand.Rand, size int) *segData {
	data := make([]byte, size)
	rng.Read(data)
	s := &segData{data: data, begin: rng.Int63n(1 << 40), fileSize: rng.Int63n(1 << 41), total: rng.Intn(5000)}
	if rng.Intn(3) > 0 {
		s.name = fmt.Sprintf("file-%d.mkv", rng.Intn(1000))
	}
	s.rangeExact, s.repairedSpan, s.untrustedMeta = rng.Intn(2) == 0, rng.Intn(4) == 0, rng.Intn(4) == 0
	return s
}

// A cache write must store exactly the bytes encodeSegment produces, whatever
// earlier writes left behind and however many run at once.
func TestPutSegmentMatchesEncodeSegment(t *testing.T) {
	for _, kind := range []string{"memory", "disk"} {
		t.Run(kind, func(t *testing.T) {
			var cache core.SegmentCache = &memSegmentCache{}
			if kind == "disk" {
				c, err := segcache.Open(t.TempDir(), 1<<30, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				cache = c
			}
			e := &Engine{cache: cache}
			var wg sync.WaitGroup
			for worker := 0; worker < 8; worker++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					rng := rand.New(rand.NewSource(int64(worker)))
					for i := 0; i < 60; i++ {
						size := []int{0, 1, 500, 70000, 800000, 100}[rng.Intn(6)]
						if i == 7 {
							size = maxArticleBytesForPutTest
						}
						s := putTestSegment(rng, size)
						slot := worker*1000 + i
						if err := e.putSegment("rel", slot, s); err != nil {
							t.Errorf("put %d: %v", slot, err)
							return
						}
						got, ok := cache.Get("rel", slot)
						if !ok || !bytes.Equal(got, encodeSegment(s)) {
							t.Errorf("slot %d: stored bytes differ from encodeSegment (found=%v)", slot, ok)
							return
						}
						d, ok := decodeSegment(got)
						if !ok || !bytes.Equal(d.data, s.data) || d.begin != s.begin || d.name != s.name || d.rangeExact != s.rangeExact || d.repairedSpan != s.repairedSpan || d.untrustedMeta != s.untrustedMeta {
							t.Errorf("slot %d: round trip differs", slot)
							return
						}
					}
				}()
			}
			wg.Wait()
		})
	}
}

// Larger than the 2 MiB articles the engine normally sees.
const maxArticleBytesForPutTest = 3 << 20

type discardSegmentCache struct{ memSegmentCache }

func (*discardSegmentCache) Put(string, int, []byte) error { return nil }

func (*discardSegmentCache) PutParts(string, int, []byte, []byte) error { return nil }

// BenchmarkSegmentPut measures persisting one decoded article: shape "joined"
// is encodeSegment plus Put, "parts" is Engine.putSegment. The disk cache lives
// under TMPDIR; "none" discards the bytes to isolate the encode.
func BenchmarkSegmentPut(b *testing.B) {
	const size = 768 << 10
	rng := rand.New(rand.NewSource(1))
	segs := make([]*segData, 16)
	for i := range segs {
		segs[i] = putTestSegment(rng, size)
		segs[i].repairedSpan = false
	}
	for _, kind := range []string{"none", "disk"} {
		for _, shape := range []string{"joined", "parts"} {
			b.Run(fmt.Sprintf("cache=%s/shape=%s", kind, shape), func(b *testing.B) {
				var cache core.SegmentCache = &discardSegmentCache{}
				if kind == "disk" {
					c, err := segcache.Open(b.TempDir(), 1<<30, slog.New(slog.DiscardHandler))
					if err != nil {
						b.Fatal(err)
					}
					defer c.Close()
					cache = c
				}
				e := &Engine{cache: cache}
				b.SetBytes(size)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					s := segs[i%len(segs)]
					var err error
					if shape == "joined" {
						err = cache.Put("rel", i%64, encodeSegment(s))
					} else {
						err = e.putSegment("rel", i%64, s)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
