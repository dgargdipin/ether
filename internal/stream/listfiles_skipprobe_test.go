package stream

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/par2/par2test"
)

func TestListFilesWithSkipProbeReadableNames(t *testing.T) {
	f := newFakeFetcher()
	track := randBytes(401, 250_000)
	idx := par2Index(16_384, par2test.File{Name: "01 - Opening.flac", Data: track})
	doc := post(t, f, 100_000,
		postFile{name: "01 - Opening.flac", data: track},
		postFile{name: "album.par2", data: idx},
	)
	e := newTestEngine(t, f, nil, Options{})

	files, st, err := e.ListFilesWith(context.Background(), "rel-skip", doc, true)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ProbeSkipped || st.ProbeDuration != 0 {
		t.Fatalf("stats = %+v, want probe skipped", st)
	}
	if files[0].Path != "01 - Opening.flac" || !files[0].SizeApproximate {
		t.Fatalf("file = %+v, want readable name with approximate size", files[0])
	}
	if n := f.calls(postID("01 - Opening.flac", 1)) + f.calls(postID("album.par2", 1)); n != 0 {
		t.Fatalf("article fetches with probe skipped = %d, want 0", n)
	}

	// A full listing afterwards still runs the probe and gets exact sizes.
	files, st, err = e.ListFilesWith(context.Background(), "rel-skip", doc, false)
	if err != nil {
		t.Fatal(err)
	}
	// Probe time can round to zero on coarse clocks (Windows); the article
	// fetch check below proves the probe ran.
	if st.ProbeDuration < 0 {
		t.Fatalf("full listing stats = %+v, want a non-negative probe time", st)
	}
	if st.ProbeSkipped || files[0].SizeApproximate || files[0].Size != int64(len(track)) {
		t.Fatalf("full listing after skip = %+v stats %+v, want exact %d", files[0], st, len(track))
	}
	if f.calls(postID("album.par2", 1)) == 0 {
		t.Fatal("full listing after a probe-less one did not probe")
	}
}

func TestListFilesWithSkipProbeStillProbesObfuscatedNames(t *testing.T) {
	f := newFakeFetcher()
	track := randBytes(402, 140_777)
	idx := par2Index(16_384, par2test.File{Name: "01 - Hidden.flac", Data: track})
	doc := post(t, f, 100_000,
		postFile{name: obfName(9), data: track},
		postFile{name: "album.par2", data: idx},
	)
	e := newTestEngine(t, f, nil, Options{})
	files, st, err := e.ListFilesWith(context.Background(), "rel-skip-obf", doc, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.ProbeSkipped {
		t.Fatalf("stats = %+v, probe must run for obfuscated names", st)
	}
	// Probe time can round to zero on coarse clocks (Windows); the exact
	// size below proves the probe ran.
	if st.ProbeDuration < 0 {
		t.Fatalf("stats = %+v, want a non-negative probe time", st)
	}
	if files[0].Path != "01 - Hidden.flac" || files[0].SizeApproximate || files[0].Size != int64(len(track)) {
		t.Fatalf("obfuscated file = %+v, want identified with exact size", files[0])
	}
}

func TestListFilesUnchangedByDefault(t *testing.T) {
	f := newFakeFetcher()
	track := randBytes(403, 250_000)
	idx := par2Index(16_384, par2test.File{Name: "01 - Opening.flac", Data: track})
	doc := post(t, f, 100_000,
		postFile{name: "01 - Opening.flac", data: track},
		postFile{name: "album.par2", data: idx},
	)
	e := newTestEngine(t, f, nil, Options{})
	files, err := e.ListFiles(context.Background(), "rel-default", doc)
	if err != nil {
		t.Fatal(err)
	}
	if files[0].SizeApproximate || files[0].Size != int64(len(track)) {
		t.Fatalf("file = %+v, want exact %d", files[0], len(track))
	}
}
