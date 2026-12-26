package stream

import (
	"testing"
	"time"
)

// After a play the buffered segments go back once nothing read them for a
// while. A paused play has its source open and keeps them however long the
// pause is, and other releases read meanwhile do not hold on to them.
func TestHotBufferIsGivenBackAfterPlayback(t *testing.T) {
	f := newFakeFetcher()
	e := newTestEngine(t, f, nil, Options{})
	film := mkvBytes(41, 50_000)
	paused := openSource(t, e, "film", post(t, f, 1000, postFile{name: "film.mkv", data: film}))
	other := openSource(t, e, "other", post(t, f, 1000, postFile{name: "other.mkv", data: mkvBytes(42, 50_000)}))
	read := func(from interface {
		ReadAt([]byte, int64) (int, error)
	}, at int64) []byte {
		t.Helper()
		buf := make([]byte, 4000)
		if _, err := from.ReadAt(buf, at); err != nil {
			t.Fatal(err)
		}
		return buf
	}
	read(paused, 10_000)
	filmDigest, otherDigest := paused.(*source).rel.digest, other.(*source).rel.digest
	held := func(digest string) (n int) {
		e.hot.mu.Lock()
		defer e.hot.mu.Unlock()
		for key := range e.hot.items {
			if key.rel == digest {
				n++
			}
		}
		return n
	}
	buffered := held(filmDigest)
	if buffered == 0 {
		t.Fatal("reading buffered nothing")
	}

	// Paused: older than any limit, but still open.
	e.dropUnreadSegments(time.Now().Add(time.Hour))
	// Read-ahead may still add to it.
	if n := held(filmDigest); n < buffered {
		t.Fatalf("a paused play kept %d of %d buffered segments", n, buffered)
	}

	_ = paused.Close()
	e.wg.Wait()
	// Just stopped: the next episode or a second start finds them.
	e.dropUnreadSegments(time.Now().Add(-hotIdle))
	if n := held(filmDigest); n < buffered {
		t.Fatalf("a play just stopped kept %d of %d buffered segments", n, buffered)
	}
	// Some clocks stand still for longer than all these reads take.
	stopped := time.Now()
	for last := stopped; !stopped.After(last); stopped = time.Now() {
		time.Sleep(time.Millisecond)
	}
	read(other, 10_000)
	_ = other.Close()
	e.wg.Wait()
	// The film was last read before the other release was.
	e.dropUnreadSegments(stopped)
	if n := held(filmDigest); n != 0 {
		t.Fatalf("%d segments of the ended play stay because another release was read", n)
	}
	if held(otherDigest) == 0 {
		t.Fatal("segments read since then went too")
	}
	e.dropUnreadSegments(time.Now().Add(time.Hour))
	if used := e.hot.usage(); used != 0 {
		t.Fatalf("%d bytes stay with nothing playing", used)
	}

	// Playing it again reads the same bytes.
	again := openSource(t, e, "film", post(t, f, 1000, postFile{name: "film.mkv", data: film}))
	defer again.Close()
	if got := read(again, 10_000); string(got) != string(film[10_000:14_000]) {
		t.Fatal("the film reads other bytes after its buffer went")
	}
}
