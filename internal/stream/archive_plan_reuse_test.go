package stream

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive"
	at "github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/nzb"
)

type reuseAlbum struct {
	f      *fakeFetcher
	raw    []byte
	names  []string
	tracks [][]byte
	vols   int
}

// postReuseAlbum posts a multi-volume RAR5 album: several members spanning
// volumes, multi-article volumes and a shorter last volume.
func postReuseAlbum(t *testing.T, base string, pass string) *reuseAlbum {
	t.Helper()
	a := &reuseAlbum{f: newFakeFetcher()}
	sizes := []int{70_000, 33_000, 91_000, 52_000, 120_000}
	var rf []at.RARFile
	for i, n := range sizes {
		name := fmt.Sprintf("%02d-track-%d.flac", i+1, i+1)
		data := flacBytes(uint64(700+i), n)
		a.names = append(a.names, name)
		a.tracks = append(a.tracks, data)
		rf = append(rf, at.RARFile{Name: name, Data: data})
	}
	vols, err := at.BuildRAR(rf, at.RAROptions{Version: 5, VolumeSize: 40_000})
	if err != nil {
		t.Fatalf("BuildRAR: %v", err)
	}
	if len(vols) < 6 {
		t.Fatalf("fixture has %d volumes, want at least six", len(vols))
	}
	a.vols = len(vols)
	var files []postFile
	for i, v := range vols {
		files = append(files, postFile{name: fmt.Sprintf("%s.part%02d.rar", base, i+1), data: v})
	}
	a.raw = post(t, a.f, 8*1024, files...)
	return a
}

func (a *reuseAlbum) hinted(t *testing.T, raw []byte, i int) []byte {
	return annotateNonVideoNZB(t, raw, nzb.NonVideoHint{Member: a.names[i], MIME: "audio/flac"})
}

// A second member of the same archive opens from a different NZB (the member
// hint rewrites it) and a different release ID, so neither the plan nor the
// segment caches carry over. It must not read every volume's headers again.
func TestArchivePlanReusedAcrossMembers(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	e := newTestEngine(t, a.f, nil, Options{})

	srcA := openSource(t, e, "kind:rel:file:aaa", a.hinted(t, a.raw, 3))
	if srcA.Name() != a.names[3] {
		t.Fatalf("opened %q, want %q", srcA.Name(), a.names[3])
	}
	firstOpen := a.f.totalCalls()
	a.f.resetCounts()

	srcB := openSource(t, e, "kind:rel:file:bbb", a.hinted(t, a.raw, 1))
	secondOpen := a.f.totalCalls()
	if srcB.Name() != a.names[1] {
		t.Fatalf("opened %q, want %q", srcB.Name(), a.names[1])
	}
	t.Logf("fetches: first open %d, second open %d, volumes %d", firstOpen, secondOpen, a.vols)
	// Order probing reads the first, second and last volume heads; nothing
	// else may be fetched for a member of an archive that was just scanned.
	if secondOpen > 4 {
		t.Fatalf("second member open made %d article fetches (first open %d, %d volumes), want at most 4", secondOpen, firstOpen, a.vols)
	}
}

// Each member must map to its own bytes after a reused scan, including a
// member that spans many volumes and a repeated open of the same member.
func TestArchivePlanReuseMapsEachMember(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	e := newTestEngine(t, a.f, nil, Options{})
	for _, i := range []int{3, 0, 4, 2, 1, 3} {
		src := openSource(t, e, fmt.Sprintf("kind:rel:file:%d-%d", i, a.f.totalCalls()), a.hinted(t, a.raw, i))
		if src.Name() != a.names[i] {
			t.Fatalf("member %d: opened %q, want %q", i, src.Name(), a.names[i])
		}
		if src.Size() != int64(len(a.tracks[i])) {
			t.Fatalf("member %d: size %d, want %d", i, src.Size(), len(a.tracks[i]))
		}
		if got := readAll(t, src, 16*1024); !bytes.Equal(got, a.tracks[i]) {
			t.Fatalf("member %d: bytes differ from fixture", i)
		}
	}
}

// A different volume set (other message IDs) never shares a cached scan, even
// when the member names are identical.
func TestArchivePlanReuseKeyedByVolumeSet(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	e := newTestEngine(t, a.f, nil, Options{})
	openSource(t, e, "kind:x:file:1", a.hinted(t, a.raw, 0))

	// Same member names, different content, posted under other message IDs.
	other := postReuseAlbumData(t, a.f, "other")
	src := openSource(t, e, "kind:y:file:1", annotateNonVideoNZB(t, other.raw, nzb.NonVideoHint{Member: other.names[0], MIME: "audio/flac"}))
	if got := readAll(t, src, 16*1024); !bytes.Equal(got, other.tracks[0]) {
		t.Fatal("a different volume set served the first set's bytes")
	}
}

func postReuseAlbumData(t *testing.T, f *fakeFetcher, base string) *reuseAlbum {
	t.Helper()
	a := &reuseAlbum{f: f}
	var rf []at.RARFile
	// Change the first member's extents while retaining the same volume count.
	for i, n := range []int{71_000, 32_000, 91_000, 52_000, 120_000} {
		name := fmt.Sprintf("%02d-track-%d.flac", i+1, i+1)
		data := flacBytes(uint64(900+i), n)
		a.names = append(a.names, name)
		a.tracks = append(a.tracks, data)
		rf = append(rf, at.RARFile{Name: name, Data: data})
	}
	vols, err := at.BuildRAR(rf, at.RAROptions{Version: 5, VolumeSize: 40_000})
	if err != nil {
		t.Fatal(err)
	}
	var files []postFile
	for i, v := range vols {
		files = append(files, postFile{name: fmt.Sprintf("%s.part%02d.rar", base, i+1), data: v})
	}
	a.raw = post(t, f, 8*1024, files...)
	return a
}

func TestArchiveScanKeyDependsOnPasswordAndVolumes(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	b := postReuseAlbum(t, "other", "")
	files := func(raw []byte) []*postedFile {
		doc, err := nzb.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return newRelease(nil, "x", doc).files
	}
	fa, fb := files(a.raw), files(b.raw)
	k := archiveScanKey(fa, "")
	if k == "" || k != archiveScanKey(files(a.raw), "") {
		t.Fatal("same volumes must give the same key")
	}
	if k == archiveScanKey(fa, "secret") {
		t.Fatal("password must be part of the key")
	}
	if k == archiveScanKey(fb, "") {
		t.Fatal("different posted volumes must not share a key")
	}
	if k == archiveScanKey(fa[:len(fa)-1], "") {
		t.Fatal("a shorter volume set must not share a key")
	}
}

func TestArchiveScanKeyRejectsReposts(t *testing.T) {
	a := postReuseAlbum(t, "album", "")
	doc, err := nzb.Parse(a.raw)
	if err != nil {
		t.Fatal(err)
	}
	doc.Files[0].Segments[0].Alternates = []string{"alternate@example.test"}
	if key := archiveScanKey(newRelease(nil, "x", doc).files, ""); key != "" {
		t.Fatal("an alternate may have supplied header bytes absent from the primary posting")
	}
}

func TestArchiveScanRejectsOversizedNames(t *testing.T) {
	v := &archive.RARVolume{Files: []archive.RARFile{{Name: strings.Repeat("a", 1<<20), StoredName: "a"}}}
	if cacheableRARScan([]*archive.RARVolume{v}) {
		t.Fatal("scan retained more than 1 MiB of member names")
	}
}
