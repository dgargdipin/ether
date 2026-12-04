package stream

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/nzb"
)

// Listing a multi-volume RAR album parses every volume's headers. The first
// open of a member afterwards must reuse them instead of fetching and parsing
// all volumes again (before: 13 fetches for 10 volumes on open, as many as the
// listing; after: only order probing).
func TestOpenAfterListingReusesHeaders(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	e := newTestEngine(t, a.f, nil, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	a.f.resetCounts()
	members, err := e.ListArchiveMembers(ctx, a.raw)
	if err != nil || len(members) == 0 {
		t.Fatalf("list: %v, %v", members, err)
	}
	listing := a.f.totalCalls()
	a.f.resetCounts()

	src := openSource(t, e, "kind:rel:file:aaa", a.hinted(t, a.raw, 3))
	opening := a.f.totalCalls()
	t.Logf("fetches: listing %d, open after listing %d, volumes %d", listing, opening, a.vols)
	if src.Name() != a.names[3] {
		t.Fatalf("opened %q, want %q", src.Name(), a.names[3])
	}
	if got := readAll(t, src, 16*1024); !bytes.Equal(got, a.tracks[3]) {
		t.Fatal("member bytes differ from fixture")
	}
	// Order probing reads the first, second and last volume heads; nothing
	// else may be fetched for an archive the listing just read.
	if opening > 4 {
		t.Fatalf("open after listing made %d article fetches (listing %d, %d volumes), want at most 4", opening, listing, a.vols)
	}
}

// Headers kept by a listing belong to the listed volume set only.
func TestOpenAfterListingKeyedByVolumeSet(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	e := newTestEngine(t, a.f, nil, Options{})
	if m, err := e.ListArchiveMembers(context.Background(), a.raw); err != nil || len(m) == 0 {
		t.Fatalf("list: %v, %v", m, err)
	}
	other := postReuseAlbumData(t, a.f, "other")
	src := openSource(t, e, "kind:y:file:1", annotateNonVideoNZB(t, other.raw, nzb.NonVideoHint{Member: other.names[0], MIME: "audio/flac"}))
	if got := readAll(t, src, 16*1024); !bytes.Equal(got, other.tracks[0]) {
		t.Fatal("a different volume set served the listed set's bytes")
	}
}

func TestListingKeepsRepostScansLocal(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	const volume = "album.part01.rar"
	raw := withRepost(t, a.f, a.raw, volume, 1, samePart)
	a.f.mu.Lock()
	delete(a.f.articles, postID(volume, 1))
	a.f.mu.Unlock()

	e := newTestEngine(t, a.f, nil, Options{})
	if members, err := e.ListArchiveMembers(t.Context(), raw); err != nil || len(members) == 0 {
		t.Fatalf("list from repost: %v, %v", members, err)
	}
	e.archiveScanMu.Lock()
	got := len(e.archiveScan)
	e.archiveScanMu.Unlock()
	if got != 0 {
		t.Fatalf("listing with a repost stored %d shared scans", got)
	}
}
