package debrid

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// zipMemberRig serves a stored ZIP member that starts off bytes into its
// archive, behind a proxy that serves at most clip bytes of any range.
// slow records a slow start for the host.
func zipMemberRig(t *testing.T, off, size, clip int64, slow bool) (*engineRig, *[]string, *sync.Mutex) {
	t.Helper()
	r := newEngineRig(t, int(off+size), -1)
	p, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	p.Size = size
	p.Zip = &ZipMember{OuterSize: off + size, DataOffset: off, CompSize: size}
	r.pl = p.Encode()
	if slow {
		r.eng.spans.record(urlHost(p.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	}
	var mu sync.Mutex
	var ranges []string
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		rng := req.Header.Get("Range")
		var start, end int64
		fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if end-start+1 > clip {
			req = req.Clone(req.Context())
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+clip-1))
		}
		return transport.RoundTrip(req)
	})
	r.eng.hc = &client
	return r, &ranges, &mu
}

// A seek span into a ZIP member at a nonzero archive offset falls back
// within what the host served, whether the clip is below or above the
// seek's ordinary first request (3 MiB here).
func TestSeekSpanClipInZipMember(t *testing.T) {
	const off, size, seek = 32 << 20, 64 << 20, 4 << 20
	for _, clip := range []int64{2 << 20, 6 << 20} {
		t.Run(fmt.Sprintf("clip %d MiB", clip>>20), func(t *testing.T) {
			r, ranges, mu := zipMemberRig(t, off, size, clip, true)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			buf := make([]byte, 3<<20)
			if _, err := src.(core.ConcurrentRangeReaderAt).ReadAtConcurrentContext(ctx, buf, seek); err != nil {
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("read: %v (ranges %v)", err, *ranges)
			}
			if !bytes.Equal(buf, r.media.data[off+seek:off+seek+len(buf)]) {
				t.Fatal("content differs")
			}
		})
	}
}

// Read-ahead in a ZIP member at a nonzero archive offset, on a host that
// serves 6 MiB: the long request falls back within what was served.
func TestReadAheadSpanClipInZipMember(t *testing.T) {
	const off, size, clip = 32 << 20, 96 << 20, 6 << 20
	// No sample at first, as after a cold start; the slow start is
	// recorded once the opening runs end.
	r, ranges, mu := zipMemberRig(t, off, size, clip, false)
	p, _ := DecodePayload(r.pl)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(core.ConcurrentRangeReaderAt)
	f := src.(*httpSource).f
	buf := make([]byte, 1<<20)
	for at := int64(0); at < 32<<20; at += int64(len(buf)) {
		if at == 1<<20 {
			waitFor(t, "the opening runs", func() bool {
				f.bmu.Lock()
				defer f.bmu.Unlock()
				return f.runCount == 0
			})
			r.eng.spans.record(urlHost(p.URL), r.eng.now(), 1200*time.Millisecond, 100*time.Millisecond, 8<<20)
		}
		if _, err := rc.ReadAtConcurrentContext(ctx, buf, at); err != nil {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("read at %d: %v (ranges %v)", at, err, *ranges)
		}
		if !bytes.Equal(buf, r.media.data[off+at:off+at+int64(len(buf))]) {
			t.Fatalf("content differs at %d", at)
		}
	}
}
