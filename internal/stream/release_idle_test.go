package stream

import (
	"bytes"
	"testing"
	"time"
)

// A parsed release holds every article of its NZB. It goes once no source
// has had it open for a while, and a play that comes back later reads the
// same bytes from disk without asking a provider again.
func TestParsedReleaseGoesAfterItsLastPlay(t *testing.T) {
	f := newFakeFetcher()
	e := newTestEngine(t, f, &memSegmentCache{}, Options{})
	film := mkvBytes(41, 60_000)
	doc := post(t, f, 1000, postFile{name: "film.mkv", data: film})
	ms := openSource(t, e, "film", doc)
	buf := make([]byte, len(film))
	if _, err := ms.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	parsed := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		if len(e.releases) != e.relLRU.Len() {
			t.Fatalf("%d releases, %d in use order", len(e.releases), e.relLRU.Len())
		}
		return len(e.releases)
	}
	// Paused for longer than any limit.
	e.dropUnusedReleases(time.Now().Add(time.Hour))
	if parsed() != 1 {
		t.Fatal("an open play lost its release")
	}
	_ = ms.Close()
	e.wg.Wait() // cache writes hold the release as well
	e.dropUnusedReleases(time.Now().Add(-releaseIdle))
	if parsed() != 1 {
		t.Fatal("a play just stopped lost its release")
	}
	e.dropUnusedReleases(time.Now().Add(time.Second))
	if n := parsed(); n != 0 {
		t.Fatalf("%d parsed releases stay with nothing playing", n)
	}
	if used := e.hot.usage(); used != 0 {
		t.Fatalf("%d buffered bytes stay without their release", used)
	}

	f.mu.Lock()
	f.failAll = true
	f.mu.Unlock()
	again := openSource(t, e, "film", doc)
	defer again.Close()
	clear(buf)
	if _, err := again.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, film) {
		t.Fatalf("the film reads other bytes after its release went: %v", err)
	}
}
