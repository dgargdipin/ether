package plex

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"weak"
)

// gzipTestBodies returns response-shaped bodies: generated MediaContainers
// of several sizes.
func gzipTestBodies(tb testing.TB) [][]byte {
	tb.Helper()
	var bodies [][]byte
	for _, items := range []int{3, 12, 24, 60, 200} {
		var b strings.Builder
		fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<MediaContainer size="%d" allowSync="1" librarySectionID="1">`+"\n", items)
		for i := range items {
			fmt.Fprintf(&b, `<Video ratingKey="%d" key="/library/metadata/%d" guid="plex://movie/5d77%08x" type="movie" title="Title number %d"`+
				` summary="A summary of film %d, with a few sentences of plot that differ from one film to the next by %d."`+
				` year="%d" thumb="/library/metadata/%d/thumb/17%07d" duration="%d" addedAt="17%08d" updatedAt="17%08d">`+
				`<Media id="%d" duration="%d" bitrate="%d" width="1920" height="1080" videoCodec="h264" audioCodec="eac3" container="mkv">`+
				`<Part id="%d" key="/library/parts/%d/file.mkv" size="%d" container="mkv"/></Media><Genre tag="Drama"/></Video>`+"\n",
				1000+i, 1000+i, i*7919, i, i, i*31, 1970+i%50, 1000+i, i*13, 5400000+i*1000, i*977, i*991, 2000+i, 5400000+i*1000, 8000+i, 3000+i, 3000+i, int64(4)<<30+int64(i)*123457)
		}
		b.WriteString("</MediaContainer>\n")
		bodies = append(bodies, []byte(b.String()))
	}
	return bodies
}

// TestWriteGzipMatchesNewWriter checks that a reused writer sends exactly
// the bytes a new writer at the default level would, in any order of reuse.
func TestWriteGzipMatchesNewWriter(t *testing.T) {
	bodies := gzipTestBodies(t)
	order := append(append([][]byte{}, bodies...), bodies[len(bodies)-1], bodies[0], bodies[len(bodies)/2])
	for i, body := range order {
		var want bytes.Buffer
		zw := gzip.NewWriter(&want)
		_, _ = zw.Write(body)
		_ = zw.Close()
		var got bytes.Buffer
		if err := writeGzip(&got, body); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("body %d (%d bytes): reused writer output differs", i, len(body))
		}
		zr, err := gzip.NewReader(&got)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := io.ReadAll(zr)
		if err != nil || !bytes.Equal(plain, body) {
			t.Fatalf("body %d does not round-trip: %v", i, err)
		}
	}
	if gzipBody([]byte("short")) != nil {
		t.Fatal("short body compressed")
	}
}

func freshGzip(body []byte) []byte {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write(body)
	_ = zw.Close()
	return b.Bytes()
}

// failAfter accepts limit bytes, then fails every write.
type failAfter struct {
	limit, n int
}

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n+len(p) > f.limit {
		k := max(0, f.limit-f.n)
		f.n += k
		return k, errors.New("write: connection reset by peer")
	}
	f.n += len(p)
	return len(p), nil
}

// One writer, reused after a response whose destination failed (in the
// body, or only at the gzip trailer), sends a correct stream to the next
// destination and keeps nothing of the failed one.
func TestPooledGzipResetsAfterFailedWrite(t *testing.T) {
	bodies := gzipTestBodies(t)
	first, next := bodies[len(bodies)-1], bodies[1]
	stream := len(freshGzip(first))
	for _, c := range []struct {
		name  string
		limit int
	}{{"body", 11}, {"trailer", stream - 4}} { // 11: past the 10-byte header
		t.Run(c.name, func(t *testing.T) {
			p := newPooledGzip()
			dst := &failAfter{limit: c.limit}
			if err := p.write(dst, first); err == nil {
				t.Fatal("a failed destination reported no error")
			}
			if p.sink.w != nil {
				t.Fatal("the writer kept the failed destination")
			}
			var got bytes.Buffer
			if err := p.write(&got, next); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), freshGzip(next)) {
				t.Fatal("the reused writer's next stream differs from a new writer's")
			}
		})
	}
}

// selfErrWriter fails every write with itself as the error, so a writer
// that keeps its error keeps the destination. The padding keeps it off
// the zero-size and tiny-allocator paths so weak.Make observes collection.
type selfErrWriter struct{ _ [256]byte }

func (w *selfErrWriter) Write([]byte) (int, error) { return 0, w }
func (w *selfErrWriter) Error() string             { return "destination failed" }

// A writer whose destination failed is not pooled, so the destination is
// not kept alive by the pool.
func TestWriteGzipDoesNotKeepFailedDestination(t *testing.T) {
	body := gzipTestBodies(t)[2]
	gone := func() weak.Pointer[selfErrWriter] {
		dst := &selfErrWriter{}
		if err := writeGzip(dst, body); err == nil {
			t.Fatal("a failed destination reported no error")
		}
		return weak.Make(dst)
	}()
	runtime.GC() // a pooled writer would survive this one in the pool's victim cache
	if gone.Value() != nil {
		t.Fatal("the failed destination is still reachable after a GC")
	}
}

// Concurrent responses each get a whole, correct stream (run with -race).
func TestWriteGzipConcurrent(t *testing.T) {
	bodies := gzipTestBodies(t)
	want := make([][]byte, len(bodies))
	for i, b := range bodies {
		want[i] = freshGzip(b)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 40 {
				k := (g + i) % len(bodies)
				var got bytes.Buffer
				if err := writeGzip(&got, bodies[k]); err != nil {
					t.Error(err)
					return
				}
				if !bytes.Equal(got.Bytes(), want[k]) {
					t.Errorf("goroutine %d, body %d: output differs from a new writer's", g, k)
					return
				}
			}
		})
	}
	wg.Wait()
}

type blockingGzipWriter struct {
	once    sync.Once
	started func()
	release <-chan struct{}
	buf     bytes.Buffer
}

func (b *blockingGzipWriter) Write(p []byte) (int, error) {
	b.once.Do(func() {
		b.started()
		<-b.release
	})
	return b.buf.Write(p)
}

// Burst responses above maxPooledGzipWriters still write valid streams,
// and their writers are dropped instead of accumulated in the pool.
func TestWriteGzipBurstDoesNotPoolOverflow(t *testing.T) {
	body := gzipTestBodies(t)[1]
	want := freshGzip(body)

	var pool gzipWriterPool
	limit := int(maxPooledGzipWriters())
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }

	var started, done sync.WaitGroup
	defer func() {
		releaseAll()
		done.Wait()
	}()

	started.Add(limit)
	writers := make([]*blockingGzipWriter, limit)
	for i := range limit {
		bw := &blockingGzipWriter{started: started.Done, release: release}
		writers[i] = bw
		done.Go(func() {
			if _, err := pool.write(bw, body); err != nil {
				t.Errorf("blocked writer %d: %v", i, err)
			}
		})
	}
	started.Wait()

	var overflow bytes.Buffer
	recycled, err := pool.write(&overflow, body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(overflow.Bytes(), want) {
		t.Fatal("overflow stream differs from a new writer's")
	}
	if recycled {
		t.Fatal("overflow writer above burst limit was returned to pool")
	}

	releaseAll()
	done.Wait()
	for i, bw := range writers {
		if !bytes.Equal(bw.buf.Bytes(), want) {
			t.Fatalf("blocked writer %d stream differs from a new writer's", i)
		}
	}
	if got := pool.inFlight.Load(); got != 0 {
		t.Fatalf("%d gzip writers in flight after burst completed, want 0", got)
	}
}

type gzipCountWriter struct{ n int64 }

func (c *gzipCountWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// BenchmarkGzipResponse compares a new writer per body (before) with the
// pooled default-level writer (writeGzip).
func BenchmarkGzipResponse(b *testing.B) {
	bodies := gzipTestBodies(b)
	var in int64
	for _, body := range bodies {
		in += int64(len(body))
	}
	run := func(b *testing.B, compress func(w io.Writer, body []byte)) {
		var out gzipCountWriter
		b.SetBytes(in)
		b.ReportAllocs()
		for b.Loop() {
			for _, body := range bodies {
				compress(&out, body)
			}
		}
		b.ReportMetric(float64(out.n)/float64(in)/float64(b.N), "out/in")
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(bodies)), "ns/body")
	}
	b.Run("new-default", func(b *testing.B) {
		run(b, func(w io.Writer, body []byte) {
			zw := gzip.NewWriter(w)
			_, _ = zw.Write(body)
			_ = zw.Close()
		})
	})
	b.Run("pooled-default", func(b *testing.B) {
		run(b, func(w io.Writer, body []byte) { _ = writeGzip(w, body) })
	})
}
