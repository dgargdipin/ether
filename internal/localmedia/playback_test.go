package localmedia_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func newDiskSvc(t *testing.T) (*localmedia.Service, localmedia.Root, string) {
	t.Helper()
	dir := t.TempDir()
	db := store.OpenTest(t)
	svc, err := localmedia.New(db, localmedia.Options{
		Now:   func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
		Yield: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(context.Background(), 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	return svc, root, dir
}

func writeRel(t *testing.T, dir, rel, data string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func addFile(t *testing.T, svc *localmedia.Service, rootID int64, rel string, size int64, kind localmedia.Kind) {
	t.Helper()
	err := svc.ApplyChanges(context.Background(), rootID, []localmedia.Change{{Op: localmedia.OpAdded,
		Entry: localmedia.Entry{RelPath: rel, Size: size, ModTime: time.Unix(10, 0), Kind: kind}}})
	if err != nil {
		t.Fatal(err)
	}
}

func fileByRel(t *testing.T, svc *localmedia.Service, rootID int64, rel string) localmedia.File {
	t.Helper()
	dir := ""
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		dir = rel[:i]
	}
	files, err := svc.ListFilesInDir(context.Background(), rootID, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.RelPath == rel {
			return f
		}
	}
	t.Fatalf("no file %q in %q (%v)", rel, dir, files)
	return localmedia.File{}
}

func matchMovie(t *testing.T, svc *localmedia.Service, rootID int64, rel string, p localmedia.Proposal) {
	t.Helper()
	p.RelPath = rel
	if p.Kind == "" {
		p.Kind = "movie"
	}
	if p.Source == "" {
		p.Source = "arr"
	}
	p.Candidates = []localmedia.Candidate{{TMDB: 603, Title: "The Matrix", Year: 1999, Kind: "movie"}}
	if err := svc.ApplyProposals(context.Background(), rootID, []localmedia.Proposal{p}); err != nil {
		t.Fatal(err)
	}
}

func TestProbeStoredOverridesReleaseAndNeedsProbeLifecycle(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)
	rel := "The Matrix (1999)/The.Matrix.1999.1080p.mkv"
	writeRel(t, dir, rel, strings.Repeat("x", 100))
	addFile(t, svc, root.ID, rel, 100, localmedia.KindVideo)
	// Arr-identified files are never background probe candidates, so match
	// this one from an NFO to exercise the probe lifecycle.
	matchMovie(t, svc, root.ID, rel, localmedia.Proposal{Source: "nfo", Confidence: 1})
	f := fileByRel(t, svc, root.ID, rel)

	need, err := svc.FilesNeedingProbe(ctx, root.ID, 10)
	if err != nil || len(need) != 1 {
		t.Fatalf("needing probe = %v %v", need, err)
	}
	p := localmedia.NewProbe(core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, ColorTransfer: "smpte2084"},
		{Type: "audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Language: "eng", ChannelLayout: "5.1"},
	}})
	raw, _ := p.Marshal()
	if err := svc.SetProbe(ctx, f.ID, raw); err != nil {
		t.Fatal(err)
	}
	if need, _ := svc.FilesNeedingProbe(ctx, root.ID, 10); len(need) != 0 {
		t.Fatalf("probed file listed again: %v", need)
	}
	rels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0)
	if err != nil || len(rels) != 1 {
		t.Fatalf("releases = %v %v", rels, err)
	}
	if rels[0].Info.Height != 2160 || rels[0].Info.VideoCodec != "hevc" || !rels[0].Info.Atmos || !rels[0].Info.HDR10 {
		t.Fatalf("release facts from name, not probe: %+v", rels[0].Info)
	}

	// Changed bytes clear the probe; unchanged bytes keep it.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpModified,
		Entry: localmedia.Entry{RelPath: rel, Size: 100, ModTime: time.Unix(10, 0), Kind: localmedia.KindVideo}}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := svc.FileProbe(ctx, f.ID); !ok {
		t.Fatal("unchanged file lost its probe")
	}
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpModified,
		Entry: localmedia.Entry{RelPath: rel, Size: 200, ModTime: time.Unix(20, 0), Kind: localmedia.KindVideo}}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := svc.FileProbe(ctx, f.ID); ok {
		t.Fatal("changed file kept the old probe")
	}
}

func TestStackedPartsPlayAsOneAndSidecarsOffer(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)
	cd1 := "Movie/Movie.cd1.mkv"
	cd2 := "Movie/Movie.cd2.mkv"
	writeRel(t, dir, cd1, "0123456789")
	writeRel(t, dir, cd2, "ABCDEFGHIJ")
	writeRel(t, dir, "Movie/Movie.eng.forced.srt", "1\n00:00:00,000 --> 00:00:01,000\nHi\n")
	addFile(t, svc, root.ID, cd1, 10, localmedia.KindVideo)
	addFile(t, svc, root.ID, cd2, 10, localmedia.KindVideo)
	addFile(t, svc, root.ID, "Movie/Movie.eng.forced.srt", 30, localmedia.KindSubtitle)
	matchMovie(t, svc, root.ID, cd1, localmedia.Proposal{
		Parts: []string{cd1, cd2},
		Sidecars: []localmedia.Sidecar{
			{RelPath: "Movie/Movie.eng.forced.srt", Language: "en", Forced: true},
			{RelPath: "Movie/Movie.eng.sup", Language: "en"}, // image-based: not offered
		},
	})
	f := fileByRel(t, svc, root.ID, cd1)

	src, err := svc.OpenSource(ctx, f.ID, "rel-1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	if src.Size() != 20 {
		t.Fatalf("stacked size = %d", src.Size())
	}
	buf := make([]byte, 6)
	n, err := src.ReadAt(buf, 8) // spans the part boundary
	if err != nil || n != 6 || string(buf) != "89ABCD" {
		t.Fatalf("boundary read = %d %q %v", n, buf, err)
	}

	streams, err := svc.SidecarStreams(ctx, f.ID)
	if err != nil || len(streams) != 1 {
		t.Fatalf("sidecar streams = %v %v", streams, err)
	}
	st := streams[0]
	if !st.External || !st.Forced || st.Language != "en" || !strings.HasPrefix(st.ExternalURL, "ether-subtitle:localfile-") {
		t.Fatalf("sidecar stream = %+v", st)
	}
	data, codec, err := svc.OpenSidecar(ctx, f.ID, 0)
	if err != nil || codec != "srt" || !strings.Contains(string(data), "Hi") {
		t.Fatalf("open sidecar = %q %q %v", data, codec, err)
	}

	rels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0)
	if err != nil || len(rels) != 1 || rels[0].Size != 20 {
		t.Fatalf("stacked release = %+v %v", rels, err)
	}
}

func TestDiscFolderFeatureAndStrmNeverOpenedByImport(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)

	// BDMV folder without playlists: largest stream is the feature.
	writeRel(t, dir, "Disc/BDMV/STREAM/00001.m2ts", "small")
	writeRel(t, dir, "Disc/BDMV/STREAM/00002.m2ts", "the-feature-bytes")
	writeRel(t, dir, "Show/VIDEO_TS/VTS_01_0.VOB", "menu")
	writeRel(t, dir, "Show/VIDEO_TS/VTS_01_1.VOB", "vob1")
	writeRel(t, dir, "Show/VIDEO_TS/VTS_01_2.VOB", "vob2")

	files, name, err := localmedia.DiscFeatureFiles(filepath.Join(dir, "Disc"))
	if err != nil || len(files) != 1 || !strings.HasSuffix(files[0], "00002.m2ts") || !strings.HasSuffix(name, ".m2ts") {
		t.Fatalf("bluray feature = %v %q %v", files, name, err)
	}
	files, _, err = localmedia.DiscFeatureFiles(filepath.Join(dir, "Show"))
	if err != nil || len(files) != 2 {
		t.Fatalf("dvd feature = %v %v", files, err)
	}

	// A matched disc folder opens through OpenSource and is offered
	// even with stored size 0.
	addFile(t, svc, root.ID, "Disc", 0, localmedia.KindDisc)
	matchMovie(t, svc, root.ID, "Disc", localmedia.Proposal{})
	f := fileByRel(t, svc, root.ID, "Disc")
	src, err := svc.OpenSource(ctx, f.ID, "rel-2")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	buf := make([]byte, 4)
	if n, err := src.ReadAt(buf, 0); err != nil || string(buf[:n]) != "the-" {
		t.Fatalf("disc read = %q %v", buf, err)
	}
	if !svc.HasLocalFile(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0) {
		t.Fatal("disc folder hidden from presence check")
	}

	// .strm: never probed, never opened as media by import paths.
	writeRel(t, dir, "Linked/movie.strm", "https://example.invalid/movie.mkv\n")
	addFile(t, svc, root.ID, "Linked/movie.strm", 35, localmedia.KindStrm)
	sf := fileByRel(t, svc, root.ID, "Linked/movie.strm")
	if _, err := svc.OpenSource(ctx, sf.ID, "rel-3"); err == nil {
		t.Fatal("strm opened as a media source")
	}
	need, err := svc.FilesNeedingProbe(ctx, root.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, nf := range need {
		if nf.Kind == localmedia.KindStrm {
			t.Fatal("strm listed for probing")
		}
	}
}

func TestNoteFileUnreadableFailsOverToStreaming(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)
	rel := "Movie/movie.mkv"
	writeRel(t, dir, rel, "bytes")
	addFile(t, svc, root.ID, rel, 5, localmedia.KindVideo)
	matchMovie(t, svc, root.ID, rel, localmedia.Proposal{})
	f := fileByRel(t, svc, root.ID, rel)
	id := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	if rels, _ := svc.LocalReleases(ctx, id, -1, 0); len(rels) != 1 {
		t.Fatal("local release not offered before failure")
	}

	// Move the entire directory away to simulate a detached mount.
	detached := filepath.Join(t.TempDir(), "detached")
	if err := os.Rename(dir, detached); err != nil {
		t.Fatal(err)
	}
	if err := svc.NoteFileUnreadable(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	if rels, _ := svc.LocalReleases(ctx, id, -1, 0); len(rels) != 0 || svc.HasLocalFile(ctx, id, -1, 0) {
		t.Fatalf("offline root still offered: %v", rels)
	}
	if got := fileByRel(t, svc, root.ID, rel); got.MatchState != localmedia.StateMatched {
		t.Fatalf("offline changed the file row: %+v", got)
	}
	if _, err := svc.OpenSource(ctx, f.ID, "rel-4"); !errors.Is(err, localmedia.ErrRootOffline) {
		t.Fatalf("open on offline root = %v", err)
	}
}

func TestRunnerProbesInScanJobAndLazilyOnly(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)
	rel := "Show/Show.S01E01.mkv"
	writeRel(t, dir, rel, "episode-bytes")
	addFile(t, svc, root.ID, rel, 13, localmedia.KindVideo)
	f := fileByRel(t, svc, root.ID, rel)

	probed := map[string]int{}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		ProbeFile: func(_ context.Context, abs string) (localmedia.Probe, error) {
			probed[abs]++
			return localmedia.NewProbe(core.MediaInfo{Container: "mkv", Duration: time.Minute,
				Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}}}), nil
		},
	})
	if err := runner.EnsureProbed(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	if len(probed) != 1 {
		t.Fatalf("probed = %v", probed)
	}
	if _, ok, _ := svc.FileProbe(ctx, f.ID); !ok {
		t.Fatal("probe not stored")
	}
	// Second call: already probed, never re-probed.
	if err := runner.EnsureProbed(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	if len(probed) != 1 || probed[resolved] != 1 {
		t.Fatalf("re-probed unchanged file: %v", probed)
	}
}

func TestOpenSTRMAndRemoveRootCleansImportedMatches(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)

	// Matched .strm opens via OpenSTRM / OpenSTRMGUID, never via OpenFile / OpenSource.
	rel := "Linked/movie.strm"
	writeRel(t, dir, rel, "https://media.example.test/movie.mkv\n")
	addFile(t, svc, root.ID, rel, 36, localmedia.KindStrm)
	matchMovie(t, svc, root.ID, rel, localmedia.Proposal{})
	sf := fileByRel(t, svc, root.ID, rel)
	guid := sf.ReleaseGUID()

	if _, err := svc.OpenFile(ctx, sf.ID); err == nil {
		t.Fatal("OpenFile opened a .strm file")
	}
	if _, err := svc.OpenSource(ctx, sf.ID, "rel-strm"); err == nil {
		t.Fatal("OpenSource opened a .strm file")
	}
	f, err := svc.OpenSTRMGUID(ctx, guid)
	if err != nil {
		t.Fatalf("OpenSTRMGUID failed: %v", err)
	}
	raw, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || strings.TrimSpace(string(raw)) != "https://media.example.test/movie.mkv" {
		t.Fatalf("OpenSTRMGUID read = %q, %v", string(raw), err)
	}

	// Restricted viewer without library 7 cannot open the .strm file.
	restricted := core.WithCatalogViewer(ctx, &core.User{ID: 9, AllowedLibraries: []core.LibraryID{99}})
	if _, err := svc.OpenSTRMGUID(restricted, guid); err == nil {
		t.Fatal("restricted viewer opened .strm outside allowed libraries")
	}

	// A symlink escaping the root must be rejected by OpenSTRM (os.OpenRoot containment).
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("https://evil.example/secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapePath := filepath.Join(dir, "Linked", "escape.strm")
	if err := os.Symlink(outside, escapePath); err == nil {
		addFile(t, svc, root.ID, "Linked/escape.strm", 28, localmedia.KindStrm)
		matchMovie(t, svc, root.ID, "Linked/escape.strm", localmedia.Proposal{})
		ef := fileByRel(t, svc, root.ID, "Linked/escape.strm")
		if _, err := svc.OpenSTRM(ctx, ef.ID); err == nil {
			t.Fatal("OpenSTRM followed a symlink escaping the root")
		}
	}

	// RemoveRoot must clean up local_imported_matches rows for the removed root.
	if err := svc.ImportMatch(ctx, localmedia.ImportedMatch{RootID: root.ID, Dir: "Linked", TMDB: 603, Kind: "movie"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RemoveRoot(ctx, root.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.ImportedMatches(ctx, root.ID); err != nil || len(got) != 0 {
		t.Fatalf("imported matches leaked after RemoveRoot: %+v %v", got, err)
	}
}

func TestLocalSourcesReadAtContext(t *testing.T) {
	ctx := context.Background()
	svc, root, dir := newDiskSvc(t)

	// Single-file local source implements core.ContextReaderAt and exposes a
	// stable SourceRevision even though os.OpenRoot produces a relative File.Name().
	singleRel := "Solo/Solo.2024.1080p.mkv"
	writeRel(t, dir, singleRel, "hello-local-offload")
	addFile(t, svc, root.ID, singleRel, 19, localmedia.KindVideo)
	matchMovie(t, svc, root.ID, singleRel, localmedia.Proposal{})
	sf := fileByRel(t, svc, root.ID, singleRel)
	singleSrc, err := svc.OpenSourceGUID(ctx, sf.ReleaseGUID(), localmedia.ReleaseIDFor(sf.ReleaseGUID()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = singleSrc.Close() }()

	singleCR, ok := singleSrc.(core.ContextReaderAt)
	if !ok {
		t.Fatalf("single local source %T does not implement core.ContextReaderAt", singleSrc)
	}
	buf := make([]byte, 5)
	if n, err := singleCR.ReadAtContext(ctx, buf, 6); err != nil || n != 5 || string(buf) != "local" {
		t.Fatalf("single ReadAtContext = (%d, %q, %v), want (5, %q, nil)", n, buf, err, "local")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if n, err := singleCR.ReadAtContext(canceled, buf, 0); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("single canceled ReadAtContext = (%d, %v), want (0, context.Canceled)", n, err)
	}
	rev := core.SourceRevision(&core.PlaySession{Key: core.MovieKey(603), Source: singleSrc})
	if rev == "" {
		t.Fatal("single local source returned empty SourceRevision")
	}

	// Multi-file stacked source implements core.ContextReaderAt across part boundaries.
	cd1 := "Stacked/Movie.cd1.mkv"
	cd2 := "Stacked/Movie.cd2.mkv"
	writeRel(t, dir, cd1, "0123456789")
	writeRel(t, dir, cd2, "ABCDEFGHIJ")
	addFile(t, svc, root.ID, cd1, 10, localmedia.KindVideo)
	addFile(t, svc, root.ID, cd2, 10, localmedia.KindVideo)
	matchMovie(t, svc, root.ID, cd1, localmedia.Proposal{Parts: []string{cd1, cd2}})
	mf := fileByRel(t, svc, root.ID, cd1)
	multiSrc, err := svc.OpenSource(ctx, mf.ID, "rel-stacked")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = multiSrc.Close() }()

	multiCR, ok := multiSrc.(core.ContextReaderAt)
	if !ok {
		t.Fatalf("multi local source %T does not implement core.ContextReaderAt", multiSrc)
	}
	span := make([]byte, 6)
	if n, err := multiCR.ReadAtContext(ctx, span, 8); err != nil || n != 6 || string(span) != "89ABCD" {
		t.Fatalf("multi ReadAtContext = (%d, %q, %v), want (6, %q, nil)", n, span, err, "89ABCD")
	}
	if n, err := multiCR.ReadAtContext(canceled, span, 8); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("multi canceled ReadAtContext = (%d, %v), want (0, context.Canceled)", n, err)
	}
	// Canceled reads must not mark the local root offline.
	if health, err := svc.Health(ctx, 0); err != nil || len(health) != 1 || !health[0].Online {
		t.Fatalf("canceled ReadAtContext marked root offline: %+v %v", health, err)
	}
}

func TestFailedFileOpenPreservesReadableSibling(t *testing.T) {
	ctx := t.Context()
	svc, root, dir := newDiskSvc(t)
	const failed, playable = "failed.mkv", "playable.mkv"
	for i, name := range []string{failed, playable} {
		id := int64(603 + i)
		writeRel(t, dir, name, "identical")
		addFile(t, svc, root.ID, name, 9, localmedia.KindVideo)
		err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
			RelPath: name, Kind: "movie", Source: "arr", Confidence: 1,
			Candidates: []localmedia.Candidate{{TMDB: id, Kind: "movie"}},
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	broken := fileByRel(t, svc, root.ID, failed)
	// A vanished indexed file exercises the same open-failure path as a
	// permission denial and also works when the test runs with root access.
	if err := os.Remove(filepath.Join(dir, failed)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.OpenSource(ctx, broken.ID, "failed"); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("broken file open = %v", err)
	}

	ctx = reqmemo.With(ctx)
	id := localmedia.IdentityFromIDs(core.IDs{TMDB: 604}, "movie")
	releases, err := svc.LocalReleases(ctx, id, -1, 0)
	if err != nil || len(releases) != 1 || !svc.HasLocalFile(ctx, id, -1, 0) {
		t.Fatalf("readable sibling missing after open failure: %v, %v", releases, err)
	}
	sibling := releases[0]
	src, err := svc.OpenSourceGUID(ctx, sibling.GUID, sibling.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	data := make([]byte, 9)
	if _, err := src.ReadAt(data, 0); err != nil || string(data) != "identical" {
		t.Fatalf("readable sibling read = %q, %v", data, err)
	}

	// A separately confirmed root outage still stops subsequent offers.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: strconv.FormatInt(root.ID, 10), Reason: "drive offline"}); err != nil {
		t.Fatal(err)
	}
	if svc.HasLocalFile(ctx, id, -1, 0) {
		t.Fatal("offline root still advertises sibling")
	}
}
