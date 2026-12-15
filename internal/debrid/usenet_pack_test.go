package debrid

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

func packNZB(subjects ...string) []byte {
	var b strings.Builder
	b.WriteString(`<nzb><head><meta type="password">pw</meta></head>`)
	for i, s := range subjects {
		fmt.Fprintf(&b, `<file poster="p" date="1" subject="%s"><groups><group>a.b</group></groups><segments><segment bytes="100" number="1">id%d@x</segment></segments></file>`, s, i)
	}
	b.WriteString(`</nzb>`)
	return []byte(b.String())
}

func TestEpisodeNZBKeepsOnlyWantedEpisode(t *testing.T) {
	data := packNZB(
		`&quot;Ted.Lasso.S03E01.1080p.WEB-DL.x264.mkv&quot; yEnc (1/1)`,
		`&quot;Ted.Lasso.S03E02.1080p.WEB-DL.x264.mkv&quot; yEnc (1/1)`,
		`&quot;Ted.Lasso.S03E02.1080p.WEB-DL.x264.par2&quot; yEnc (1/1)`,
		`&quot;Ted.Lasso.S03E01.1080p.WEB-DL.x264.par2&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 3, Episode: 2})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := nzb.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Files) != 2 || !strings.Contains(doc.Files[0].Name, "S03E02") || !strings.Contains(doc.Files[1].Name, "S03E02") {
		t.Fatalf("files = %v", doc.Files)
	}
	if doc.Password() != "pw" {
		t.Fatalf("password lost: %q", doc.Password())
	}
}

func TestEpisodeNZBKeepsArchiveSet(t *testing.T) {
	data := packNZB(
		`&quot;ted.lasso.s03e01.part1.rar&quot; yEnc (1/1)`,
		`&quot;ted.lasso.s03e01.part2.rar&quot; yEnc (1/1)`,
		`&quot;ted.lasso.s03e02.part1.rar&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 3, Episode: 1})
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := nzb.Parse(out)
	if len(doc.Files) != 2 {
		t.Fatalf("want 2 volumes, got %d", len(doc.Files))
	}
}

func TestEpisodeNZBMissingEpisode(t *testing.T) {
	data := packNZB(`&quot;Ted.Lasso.S03E01.1080p.mkv&quot; yEnc (1/1)`)
	if _, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 3, Episode: 5}); err == nil {
		t.Fatal("expected error")
	}
}

type fakeNamer struct{ out []byte }

func (n fakeNamer) NameFiles(context.Context, string, []byte) ([]byte, error) { return n.out, nil }

func TestEpisodeNZBNamesObfuscatedPackFirst(t *testing.T) {
	big := func(subject string, id int) string {
		return fmt.Sprintf(`<file poster="p" date="1" subject="%s"><groups><group>a.b</group></groups><segments><segment bytes="2000000" number="1">id%d@x</segment></segments></file>`, subject, id)
	}
	obf := []byte("<nzb>" + big("&quot;q01X9k3Pq9LmZr7Tb2Wc8Hn4Jd&quot; yEnc (1/1)", 1) + big("&quot;q02X9k3Pq9LmZr7Tb2Wc8Hn4Jd&quot; yEnc (1/1)", 2) + "</nzb>")
	named := []byte("<nzb>" + big("&quot;Show.S01E01.mkv&quot; yEnc (1/1)", 1) + big("&quot;Show.S01E02.mkv&quot; yEnc (1/1)", 2) + "</nzb>")
	x := &Indexer{packNamer: fakeNamer{named}}
	out, err := x.episodeNZB(context.Background(), core.Release{ID: "r", Info: core.ReleaseInfo{FullSeason: true}, Target: &core.ReleaseTarget{Season: 1, Episode: 2}}, obf)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := nzb.Parse(out)
	if len(doc.Files) != 1 || doc.Files[0].Name != "Show.S01E02.mkv" {
		t.Fatalf("files = %+v", doc.Files)
	}
	// Without a namer the obfuscated pack cannot be narrowed.
	if _, err := (&Indexer{}).episodeNZB(context.Background(), core.Release{Info: core.ReleaseInfo{FullSeason: true}, Target: &core.ReleaseTarget{Season: 1, Episode: 2}}, obf); err == nil {
		t.Fatal("expected error")
	}
}

func TestEpisodeNZBKeepsPackPar2IndexButNoRecoveryVolumes(t *testing.T) {
	data := packNZB(
		`&quot;Show.S01E01.mkv&quot; yEnc (1/1)`,
		`&quot;Show.S01E02.mkv&quot; yEnc (1/1)`,
		`&quot;Show.S01.par2&quot; yEnc (1/1)`,
		`&quot;Show.S01.vol000+01.par2&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 1, Episode: 2})
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := nzb.Parse(out)
	var names []string
	for _, f := range doc.Files {
		names = append(names, f.Name)
	}
	if len(names) != 2 || names[0] != "Show.S01E02.mkv" || names[1] != "Show.S01.par2" {
		t.Fatalf("files = %v", names)
	}
}

func TestEpisodeNZBPrefersTheEpisodesOwnPar2Index(t *testing.T) {
	data := packNZB(
		`&quot;Show.S01E01.mkv&quot; yEnc (1/1)`,
		`&quot;Show.S01E01.par2&quot; yEnc (1/1)`,
		`&quot;Show.S01E01.vol000+01.par2&quot; yEnc (1/1)`,
		`&quot;Show.S01E02.par2&quot; yEnc (1/1)`,
		`&quot;Show.S01.par2&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 1, Episode: 1})
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := nzb.Parse(out)
	if len(doc.Files) != 2 || doc.Files[1].Name != "Show.S01E01.par2" {
		t.Fatalf("files = %+v", doc.Files)
	}
}

func TestEpisodeNZBKeepsOpaqueArchiveSetWithEpisodeHint(t *testing.T) {
	data := packNZB(
		`&quot;q9Zr7Tb2Wc8Hn4Jd.part001.rar&quot; yEnc (1/1)`,
		`&quot;q9Zr7Tb2Wc8Hn4Jd.part002.rar&quot; yEnc (1/1)`,
		`&quot;q9Zr7Tb2Wc8Hn4Jd.par2&quot; yEnc (1/1)`,
		`&quot;q9Zr7Tb2Wc8Hn4Jd.vol000+01.par2&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 3, Episode: 4, AbsoluteEpisode: 24})
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := nzb.Parse(out)
	if len(doc.Files) != 3 {
		t.Fatalf("want both volumes and the index, got %d files", len(doc.Files))
	}
	h, ok := doc.EpisodeHint()
	if !ok || h.Season != 3 || h.Episode != 4 || h.Absolute != 24 {
		t.Fatalf("hint = %+v %v", h, ok)
	}
	if doc.Password() != "pw" {
		t.Fatalf("password lost: %q", doc.Password())
	}
	// A different episode is a different document, so a separate release.
	other, _ := EpisodeNZB(data, &core.ReleaseTarget{Season: 3, Episode: 5})
	if string(other) == string(out) {
		t.Fatal("episode hints did not change the document")
	}
}

func TestEpisodeNZBNamedSetsNeverFallBackToOpaqueArchive(t *testing.T) {
	// Every set names its episode, so a missing episode stays missing.
	data := packNZB(
		`&quot;Show.S01E01.part1.rar&quot; yEnc (1/1)`,
		`&quot;Show.S01E02.part1.rar&quot; yEnc (1/1)`,
	)
	if _, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 1, Episode: 7}); err == nil {
		t.Fatal("expected error")
	}
}

func TestEpisodeNZBOpaqueArchiveOfAnotherSeasonIsNotKept(t *testing.T) {
	data := packNZB(
		`&quot;Show.S01.part001.rar&quot; yEnc (1/1)`,
		`&quot;Show.S02.part001.rar&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 1, Episode: 1})
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := nzb.Parse(out)
	if len(doc.Files) != 1 || !strings.Contains(doc.Files[0].Name, "S01") {
		t.Fatalf("want only the S01 set, got %d files", len(doc.Files))
	}
	if _, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 3, Episode: 1}); err == nil {
		t.Fatal("season 3 must not fall back to a named season's set")
	}
}

func TestEpisodeNZBOutputIsDeterministic(t *testing.T) {
	data := []byte(strings.Replace(string(packNZB(`&quot;q9Zr7Tb2Wc8Hn4Jd.part001.rar&quot; yEnc (1/1)`)),
		`<meta type="password">pw</meta>`, `<meta type="password">pw</meta><meta type="a">1</meta><meta type="b">2</meta><meta type="c">3</meta>`, 1))
	tgt := &core.ReleaseTarget{Season: 1, Episode: 2}
	first, err := EpisodeNZB(data, tgt)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		again, _ := EpisodeNZB(data, tgt)
		if string(again) != string(first) {
			t.Fatal("subset bytes differ between calls")
		}
	}
}

func TestChooseFileAndEpisodeNZBAcceptAliasNumberedFiles(t *testing.T) {
	tgt := &core.ReleaseTarget{
		Season:           1,
		Episode:          750,
		CanonicalSeason:  1,
		CanonicalEpisode: 750,
		AbsoluteEpisode:  750,
		Aliases:          []core.EpisodeNumber{{Season: 18, Episode: 4}},
		ShowYear:         1999,
	}
	got, err := ChooseFile([]File{
		{Path: "One Piece Season 18/One.Piece.S18E03.1080p.WEB-DL.mkv", Size: 900 << 20},
		{Path: "One Piece Season 18/One.Piece.S18E04.1080p.WEB-DL.mkv", Size: 920 << 20},
	}, tgt)
	if err != nil || !strings.Contains(got.Path, "S18E04") {
		t.Fatalf("ChooseFile alias = %+v, err=%v", got, err)
	}
	if !chosenFileMatchesTarget("One.Piece.S18E04.1080p.WEB-DL.mkv", tgt) {
		t.Fatal("chosenFileMatchesTarget rejected valid alias S18E04")
	}
	if chosenFileMatchesTarget("One.Piece.S18E05.1080p.WEB-DL.mkv", tgt) {
		t.Fatal("chosenFileMatchesTarget accepted wrong alias S18E05")
	}

	data := packNZB(
		`&quot;One.Piece.S18E03.1080p.WEB-DL.mkv&quot; yEnc (1/1)`,
		`&quot;One.Piece.S18E04.1080p.WEB-DL.mkv&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, tgt)
	if err != nil {
		t.Fatalf("EpisodeNZB alias failed: %v", err)
	}
	doc, err := nzb.Parse(out)
	if err != nil || len(doc.Files) != 1 || !strings.Contains(doc.Files[0].Name, "S18E04") {
		t.Fatalf("EpisodeNZB alias doc = %+v, err=%v", doc, err)
	}
}

// A plugin's explicit file choice narrows an NZB to that file (and its
// archive set), by document index or by name (#644).
func TestEpisodeNZBExactFileSelection(t *testing.T) {
	data := packNZB(
		`&quot;Collection/First.2020.mp4&quot; yEnc (1/1)`,
		`&quot;Second.2021.mp4&quot; yEnc (1/1)`,
		`&quot;Second.2021.par2&quot; yEnc (1/1)`,
		`&quot;Third.2022.part1.rar&quot; yEnc (1/1)`,
		`&quot;Third.2022.part2.rar&quot; yEnc (1/1)`,
	)
	names := func(out []byte) []string {
		doc, err := nzb.Parse(out)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range doc.Files {
			got = append(got, f.Name)
		}
		return got
	}

	out, err := EpisodeNZB(data, &core.ReleaseTarget{AllowNonVideo: true, ExactFile: "Second.2021.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(out); len(got) != 2 || got[0] != "Second.2021.mp4" || got[1] != "Second.2021.par2" {
		t.Fatalf("exact name kept %v", got)
	}

	idx := 3 // first RAR volume: the whole set is kept, plus the pack PAR2 index
	out, err = EpisodeNZB(data, &core.ReleaseTarget{AllowNonVideo: true, FileIndex: &idx})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(out); len(got) != 3 || got[0] != "Second.2021.par2" || got[1] != "Third.2022.part1.rar" || got[2] != "Third.2022.part2.rar" {
		t.Fatalf("fileIndex kept %v", got)
	}

	if _, err := EpisodeNZB(data, &core.ReleaseTarget{AllowNonVideo: true, ExactFile: "Missing.mp4"}); err == nil {
		t.Fatal("expected error for missing exact file")
	}
	bad := 9
	if _, err := EpisodeNZB(data, &core.ReleaseTarget{AllowNonVideo: true, FileIndex: &bad}); err == nil {
		t.Fatal("expected error for out-of-range fileIndex")
	}
	// Without AllowNonVideo the selectors stay video-target machinery and
	// do not narrow on their own.
	out, err = EpisodeNZB(data, &core.ReleaseTarget{ExactFile: "Second.2021.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(data) {
		t.Fatal("non-plugin target unexpectedly narrowed the NZB")
	}
}

func TestEpisodeNZBExactFileAcceptsSubjectAndLearnedNamesAfterRename(t *testing.T) {
	raw := packNZB(
		`Some Show Episode Title 4k.mp4 (1/2)`,
		`&quot;Other.Episode.mkv&quot; yEnc (1/1)`,
	)
	doc, err := nzb.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate learned name written into subject via Subset re-encoding.
	doc.Files[0].Name = "4k.mp4"
	reencoded, ok := doc.Subset(func(*nzb.File) bool { return true })
	if !ok {
		t.Fatal("Subset failed")
	}

	idx0 := 0
	// Accepts the original subject-derived name from release_files.
	if _, err := EpisodeNZB(reencoded, &core.ReleaseTarget{
		AllowNonVideo: true,
		FileIndex:     &idx0,
		ExactFile:     "Some Show Episode Title 4k.mp4",
	}); err != nil {
		t.Fatalf("expected subject-derived name match, got: %v", err)
	}
	// Accepts the learned name as well.
	if _, err := EpisodeNZB(reencoded, &core.ReleaseTarget{
		AllowNonVideo: true,
		FileIndex:     &idx0,
		ExactFile:     "4k.mp4",
	}); err != nil {
		t.Fatalf("expected learned name match, got: %v", err)
	}
	// Still rejects an unrelated file name, reporting both learned and subject names.
	_, err = EpisodeNZB(reencoded, &core.ReleaseTarget{
		AllowNonVideo: true,
		FileIndex:     &idx0,
		ExactFile:     "Unrelated.File.mp4",
	})
	if !errors.Is(err, core.ErrWrongContent) {
		t.Fatalf("err = %v, want ErrWrongContent", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "4k.mp4") || !strings.Contains(msg, "Some Show Episode Title 4k.mp4") {
		t.Fatalf("wrong-content error missing both names: %q", msg)
	}
}

type stubRawNZBIndexer struct{ data []byte }

func (s stubRawNZBIndexer) Name() string { return "stub" }
func (s stubRawNZBIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return nil, nil
}
func (s stubRawNZBIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return s.data, nil
}

func TestIndexerFetchNZBExactFileIndexNamesObfuscatedFile(t *testing.T) {
	obf := packNZB(`&quot;a1b2c3d4e5f6a1b2c3d4e5f6&quot; yEnc (1/1)`)
	namedDoc, err := nzb.Parse(obf)
	if err != nil {
		t.Fatal(err)
	}
	namedDoc.Files[0].Name = "01 - Hidden.flac"
	namedDoc.Files[0].Obfuscated = false
	namedXML, _ := namedDoc.Subset(func(*nzb.File) bool { return true })

	idx0 := 0
	x := &Indexer{inner: stubRawNZBIndexer{data: obf}, packNamer: fakeNamer{out: namedXML}}
	out, err := x.FetchNZB(context.Background(), core.Release{
		ID:       "rel-1",
		Protocol: core.ProtocolUsenet,
		Target: &core.ReleaseTarget{
			AllowNonVideo: true,
			FileIndex:     &idx0,
			ExactFile:     "01 - Hidden.flac",
		},
	})
	if err != nil {
		t.Fatalf("FetchNZB with FileIndex + PAR2-learned ExactFile failed: %v", err)
	}
	parsed, err := nzb.Parse(out)
	if err != nil || len(parsed.Files) != 1 || parsed.Files[0].Name != "01 - Hidden.flac" {
		t.Fatalf("parsed = %+v, err=%v", parsed, err)
	}
}

// sizedPackNZB builds an NZB from name/size pairs (the subject carries the name).
func sizedPackNZB(files map[string]int, order []string) []byte {
	var b strings.Builder
	b.WriteString(`<nzb>`)
	for i, name := range order {
		fmt.Fprintf(&b, `<file poster="p" date="1" subject="&quot;%s&quot; yEnc (1/1)"><groups><group>a.b</group></groups><segments><segment bytes="%d" number="1">id%d@x</segment></segments></file>`, name, files[name], i)
	}
	b.WriteString(`</nzb>`)
	return []byte(b.String())
}

func TestPackEpisodeNZBRangePackKeepsOnlyWantedEpisode(t *testing.T) {
	const base = "Hunter.x.Hunter.2011.S01E%d.1080p.BluRay.Opus.2.0.x264-CUMiSYUM"
	sizes := map[string]int{}
	var order []string
	for e := 59; e <= 70; e++ {
		name := fmt.Sprintf(base, e) + ".mkv"
		sizes[name] = 1_000_000
		if e == 64 {
			sizes[name] = 1_565_882
		}
		order = append(order, name)
	}
	par := "Hunter.x.Hunter.2011.S01E59-E70.1080p.BluRay.Opus.2.0.x264-CUMiSYUM.vol-01.par2"
	sizes[par] = 1000
	order = append(order, par)
	data := sizedPackNZB(sizes, order)

	rel := core.Release{
		Info:   core.ReleaseInfo{Episodes: []int{59, 60, 61, 62, 63, 64, 65, 66, 67, 68, 69, 70}},
		Target: &core.ReleaseTarget{Season: 1, Episode: 60},
	}
	out, err := PackEpisodeNZB(data, rel)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := nzb.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	var videos []string
	for _, f := range doc.Files {
		if f.Info.Kind == nzb.KindVideo {
			videos = append(videos, f.Name)
		}
	}
	if len(videos) != 1 || videos[0] != fmt.Sprintf(base, 60)+".mkv" {
		t.Fatalf("videos = %v", videos)
	}
}

func TestPackEpisodeNZBSinglePlayableUnitStaysWhole(t *testing.T) {
	rel := func(e int) core.Release {
		return core.Release{
			Info:   core.ReleaseInfo{Episodes: []int{1, 2}},
			Target: &core.ReleaseTarget{Season: 1, Episode: e},
		}
	}
	for name, data := range map[string][]byte{
		"named": packNZB(
			`&quot;Show.S01E01E02.1080p.mkv&quot; yEnc (1/1)`,
			`&quot;Show.S01E01E02.1080p.par2&quot; yEnc (1/1)`,
		),
		"obfuscated": packNZB(`&quot;••••••••&quot; yEnc (1/1)`),
	} {
		for _, e := range []int{1, 2} {
			out, err := PackEpisodeNZB(data, rel(e))
			if err != nil {
				t.Fatalf("%s E%d: %v", name, e, err)
			}
			if string(out) != string(data) {
				t.Fatalf("%s E%d: NZB was narrowed", name, e)
			}
		}
	}
}

func TestPackEpisodeNZBSeasonPackMissingEpisode(t *testing.T) {
	data := packNZB(`&quot;Ted.Lasso.S03E01.1080p.mkv&quot; yEnc (1/1)`)
	rel := core.Release{Info: core.ReleaseInfo{FullSeason: true}, Target: &core.ReleaseTarget{Season: 3, Episode: 5}}
	if _, err := PackEpisodeNZB(data, rel); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("err = %v, want ErrNotAvailable", err)
	}
}

func TestPackEpisodeNZBAllowNonVideoNotBypassed(t *testing.T) {
	data := packNZB(
		`&quot;01 - Track One.flac&quot; yEnc (1/1)`,
		`&quot;02 - Track Two.flac&quot; yEnc (1/1)`,
	)
	// A non-video release whose title happens to parse multiple episodes must
	// still run exactFileNZB/nonVideoNZB and carry MetaNonVideo.
	rel := core.Release{
		ID:       "rel-flac",
		Protocol: core.ProtocolUsenet,
		Info:     core.ReleaseInfo{Episodes: []int{1, 2}},
		Target: &core.ReleaseTarget{
			AllowNonVideo: true,
			ExactFile:     "02 - Track Two.flac",
			MIME:          "audio/flac",
		},
	}
	out, err := PackEpisodeNZB(data, rel)
	if err != nil {
		t.Fatalf("PackEpisodeNZB: %v", err)
	}
	doc, err := nzb.Parse(out)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(doc.Files) != 1 || doc.Files[0].Name != "02 - Track Two.flac" {
		t.Fatalf("files = %+v", doc.Files)
	}
	if h, ok := doc.NonVideoHint(); !ok || !h.ExplicitFile || h.ExactFile != "02 - Track Two.flac" {
		t.Fatalf("NonVideoHint = %+v %v", h, ok)
	}

	// Same via FetchNZB on Indexer.
	ix := &Indexer{inner: stubRawNZBIndexer{data: data}}
	fetched, err := ix.FetchNZB(context.Background(), rel)
	if err != nil {
		t.Fatalf("FetchNZB: %v", err)
	}
	fdoc, err := nzb.Parse(fetched)
	if err != nil {
		t.Fatalf("Parse fetched: %v", err)
	}
	if len(fdoc.Files) != 1 || fdoc.Files[0].Name != "02 - Track Two.flac" {
		t.Fatalf("fetched files = %+v", fdoc.Files)
	}
	if _, ok := fdoc.NonVideoHint(); !ok {
		t.Fatal("fetched NZB missing MetaNonVideo")
	}
}

func TestPackEpisodeNZBRejectsMultiObfuscatedAndEmptyRangePack(t *testing.T) {
	rel := core.Release{
		Info:   core.ReleaseInfo{Episodes: []int{1, 2}},
		Target: &core.ReleaseTarget{Season: 1, Episode: 2},
	}
	multiObf := packNZB(
		`&quot;q01X9k3Pq9LmZr7Tb2Wc8Hn4Jd&quot; yEnc (1/1)`,
		`&quot;q02X9k3Pq9LmZr7Tb2Wc8Hn4Jd&quot; yEnc (1/1)`,
	)
	if _, err := PackEpisodeNZB(multiObf, rel); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("multi-obfuscated range pack err = %v, want ErrNotAvailable", err)
	}
	empty := packNZB(`&quot;Show.S01E01-E02.par2&quot; yEnc (1/1)`)
	if _, err := PackEpisodeNZB(empty, rel); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("par2-only range pack err = %v, want ErrNotAvailable", err)
	}
}

func TestPackEpisodeNZBRejectsSingleMismatchedEpisodeFile(t *testing.T) {
	data := packNZB(`&quot;Show.S01E01.1080p.mkv&quot; yEnc (1/1)`)
	rel := core.Release{
		Info:   core.ReleaseInfo{Episodes: []int{1, 2}},
		Target: &core.ReleaseTarget{Season: 1, Episode: 2},
	}
	if _, err := PackEpisodeNZB(data, rel); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("single mismatched file err = %v, want ErrNotAvailable", err)
	}
}

func TestPackEpisodeNZBSingleArchiveSetGetsSingleOKHint(t *testing.T) {
	data := packNZB(
		`&quot;Show.S01E59-E70.part01.rar&quot; yEnc (1/1)`,
		`&quot;Show.S01E59-E70.part02.rar&quot; yEnc (1/1)`,
	)
	rel := core.Release{
		Info:   core.ReleaseInfo{Episodes: []int{59, 60, 61, 62, 63, 64, 65, 66, 67, 68, 69, 70}},
		Target: &core.ReleaseTarget{Season: 1, Episode: 60},
	}
	out, err := PackEpisodeNZB(data, rel)
	if err != nil {
		t.Fatalf("PackEpisodeNZB: %v", err)
	}
	doc, err := nzb.Parse(out)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(doc.Files) != 2 {
		t.Fatalf("want 2 archive volumes, got %d", len(doc.Files))
	}
	h, ok := doc.EpisodeHint()
	if !ok || h.Season != 1 || h.Episode != 60 || !h.SingleOK {
		t.Fatalf("EpisodeHint = %+v %v, want S1E60 SingleOK=true", h, ok)
	}

	// A single archive set naming only E01 must be rejected for E02.
	wrong := packNZB(`&quot;Show.S01E01.part01.rar&quot; yEnc (1/1)`)
	if _, err := PackEpisodeNZB(wrong, core.Release{
		Info:   core.ReleaseInfo{Episodes: []int{1, 2}},
		Target: &core.ReleaseTarget{Season: 1, Episode: 2},
	}); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("wrong single archive err = %v, want ErrNotAvailable", err)
	}
}

func TestEpisodeNZBMultiEpisodeArchiveSubsetGetsSingleOKHint(t *testing.T) {
	data := packNZB(
		`&quot;Show.S01E59-E64.part01.rar&quot; yEnc (1/1)`,
		`&quot;Show.S01E65-E70.part01.rar&quot; yEnc (1/1)`,
	)
	out, err := EpisodeNZB(data, &core.ReleaseTarget{Season: 1, Episode: 60})
	if err != nil {
		t.Fatalf("EpisodeNZB: %v", err)
	}
	doc, err := nzb.Parse(out)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(doc.Files) != 1 || doc.Files[0].Name != "Show.S01E59-E64.part01.rar" {
		t.Fatalf("files = %+v", doc.Files)
	}
	h, ok := doc.EpisodeHint()
	if !ok || h.Season != 1 || h.Episode != 60 || !h.SingleOK {
		t.Fatalf("EpisodeHint = %+v %v, want S1E60 SingleOK=true", h, ok)
	}
}
