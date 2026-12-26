package resolver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// primeSearchCache runs one resolve so the search results are cached, the
// state a detail page's PreResolve creates before Variants is asked.
func primeSearchCache(t *testing.T, svc *Service, caps core.ClientCaps) {
	t.Helper()
	if _, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: caps}); err != nil {
		t.Fatalf("prime resolve: %v", err)
	}
}

func variantReleases() []core.Release {
	return []core.Release{
		rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-GRP", 50000),
		rel("uhd2", "The.Signal.1999.2160p.WEB-DL.DV.HDR.H.265-GRP", 20000), // same tier as uhd
		rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000),
		rel("hdhevc", "The.Signal.1999.1080p.BluRay.x265.DTS-HD.MA.5.1-GRP", 12000),
		rel("dc", "The.Signal.1999.Directors.Cut.1080p.BluRay.x264-GRP", 9000),
		rel("sd720", "The.Signal.1999.720p.BluRay.x264-GRP", 4000),
	}
}

func TestVariantsCacheOnlyNoIndexerCalls(t *testing.T) {
	idx := &fakeIndexer{releases: variantReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()

	// Nothing cached yet: no variants, and no indexer search spent.
	vs, err := svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil || len(vs) != 0 {
		t.Fatalf("uncached variants = %+v err=%v", vs, err)
	}
	if idx.searches.Load() != 0 {
		t.Fatalf("Variants spent indexer budget: searches=%d", idx.searches.Load())
	}

	primeSearchCache(t, svc, appleTVCaps())
	before := idx.searches.Load()
	vs, err = svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if idx.searches.Load() != before {
		t.Fatalf("Variants searched again: %d -> %d", before, idx.searches.Load())
	}
	if len(vs) == 0 {
		t.Fatal("expected variants from cache")
	}
}

func TestVariantsTiersEditionsAndLabels(t *testing.T) {
	idx := &fakeIndexer{releases: variantReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()
	primeSearchCache(t, svc, appleTVCaps())

	vs, err := svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) > 4 {
		t.Fatalf("too many variants: %d", len(vs))
	}
	// Auto first, and it is the release normal resolution picks.
	if !vs[0].Auto || vs[0].Release.ID != "uhd" || vs[0].Label != "Auto · 4K Dolby Vision Remux · TrueHD 7.1" {
		t.Fatalf("auto variant %+v", vs[0])
	}
	// No duplicate releases; a (cut, tier) repeats only as one of Auto's
	// same-quality alternatives (ETHE-5 C), which come right after Auto.
	seenKey := map[string]bool{}
	seenRel := map[string]bool{}
	for _, v := range vs {
		if seenRel[v.Release.ID] {
			t.Errorf("duplicate release %q", v.Release.ID)
		}
		seenRel[v.Release.ID] = true
		k := variantKey(v.Release.Info)
		if seenKey[k] && k != variantKey(vs[0].Release.Info) {
			t.Errorf("duplicate variant key %q", k)
		}
		seenKey[k] = true
		if v.ID != v.Release.ID || v.Label == "" {
			t.Errorf("variant id/label %+v", v)
		}
	}
	// The Director's Cut is offered as its own version.
	var dc *core.ReleaseVariant
	for i := range vs {
		if vs[i].Edition == "Director's Cut" {
			dc = &vs[i]
		}
	}
	if dc == nil || dc.Release.ID != "dc" {
		t.Fatalf("director's cut variant missing: %+v", vs)
	}
	if !strings.HasPrefix(dc.Label, "Director's Cut") {
		t.Errorf("edition label %q", dc.Label)
	}
	// Estimated info is filled in.
	info := vs[0].Info
	if !info.Estimated || info.Video() == nil || info.Video().Height != 2160 || !info.Video().DolbyVision || info.BitrateKbps <= 0 {
		t.Errorf("auto info %+v", info)
	}
	// The same-tier 4K WEB-DL is Auto's alternative, second in the list.
	if len(vs) < 2 || vs[1].Release.ID != "uhd2" || vs[1].Auto {
		t.Errorf("same-tier alternative not second: %+v", vs)
	}
}

func TestVariantsHonorOwnerSourcePolicy(t *testing.T) {
	idx := &fakeIndexer{releases: variantReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()
	primeSearchCache(t, svc, appleTVCaps())

	// The owner profile limits the web client to HD sources.
	vs, err := svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) == 0 || vs[0].Release.ID != "hd" || !vs[0].Auto {
		t.Fatalf("web variants %+v", vs)
	}
	for _, v := range vs {
		if v.Release.Info.Height > 1080 || v.Release.Info.DolbyVision {
			t.Errorf("variant exceeds the source profile: %+v", v.Release.Info)
		}
	}
	// The 4K-capable client does get a 4K version.
	vs, err = svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil {
		t.Fatal(err)
	}
	has4K := false
	for _, v := range vs {
		if v.Release.Info.Height >= 2160 {
			has4K = true
		}
	}
	if !has4K {
		t.Errorf("no 4K variant for Apple TV: %+v", vs)
	}
}

func TestVariantsEpisode(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{
		rel("ep4k", "Boundary.Bay.S01E01.2160p.WEB-DL.DV.HEVC-GRP", 8000),
		rel("ephd", "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-GRP", 3000),
		rel("ep720", "Boundary.Bay.S01E01.720p.HDTV.x264-GRP", 1500),
	}}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()
	title := &core.Title{
		Key: core.EpisodeKey(1396, 1, 1), Type: core.TypeEpisode,
		ShowTitle: "Boundary Bay", Season: 1, Episode: 1, Runtime: 49 * time.Minute,
		ShowIDs: core.IDs{TVDB: 81189},
	}
	if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()}); err != nil {
		t.Fatal(err)
	}
	vs, err := svc.Variants(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()}, 4)
	if err != nil || len(vs) < 2 {
		t.Fatalf("episode variants %+v err=%v", vs, err)
	}
	if !vs[0].Auto {
		t.Errorf("episode auto not first: %+v", vs[0])
	}
}

func TestVariantsMaxAndBadReleasesExcluded(t *testing.T) {
	idx := &fakeIndexer{releases: variantReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()
	primeSearchCache(t, svc, appleTVCaps())

	vs, err := svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 2)
	if err != nil || len(vs) != 2 {
		t.Fatalf("max=2 variants %+v err=%v", vs, err)
	}
	if err := svc.MarkBad(ctx, "uhd", "broken"); err != nil {
		t.Fatal(err)
	}
	vs, err = svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if v.Release.ID == "uhd" {
			t.Errorf("marked-bad release offered as variant")
		}
	}
	if len(vs) == 0 || !vs[0].Auto {
		t.Fatalf("auto missing after MarkBad: %+v", vs)
	}
}

func TestResolvePreferWinsOverRanking(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()

	// Normal ranking picks uhd; the explicit pick must win.
	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: "sd720"})
	if err != nil || res.Release.ID != "sd720" {
		t.Fatalf("prefer res=%+v err=%v", res, err)
	}
	if len(res.Alternates) == 0 {
		t.Error("alternates kept empty on preferred resolve")
	}
	// A 4K pick on the 1080p remote profile stays inside the ceiling unless
	// the owner opted in. With no device rule, remote Apple TV selects
	// 1080p; the client can play HEVC, so the only gate is height.
	noRules := testCfg()
	noRules.Quality.Rules = nil
	remoteSvc := New(idx, fakeHealth{}, nil, noRules, Options{})
	defer remoteSvc.Close()
	remote := appleTVCaps()
	remote.Remote = true
	res, err = remoteSvc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: remote, Prefer: "uhd"})
	if err != nil || res.Release.ID != "hd" {
		t.Fatalf("prefer above profile height res=%+v err=%v", res, err)
	}
	cfg := testCfg()
	cfg.Quality.Rules = nil
	cfg.Resolver.OfferHigherVersions = true
	opted := New(idx, fakeHealth{}, nil, cfg, Options{})
	defer opted.Close()
	res, err = opted.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: remote, Prefer: "uhd"})
	if err != nil || res.Release.ID != "uhd" {
		t.Fatalf("opted-in prefer res=%+v err=%v", res, err)
	}
}

func TestResolvePreferFallsBackWhenUnhealthyOrMissing(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, fakeHealth{unhealthy: map[string]bool{"sd720": true}}, nil, testCfg(), Options{})
	ctx := context.Background()

	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: "sd720"})
	if err != nil || res.Release.ID != "uhd" {
		t.Fatalf("unhealthy prefer res=%+v err=%v", res, err)
	}
	res, err = svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: "no-such-release"})
	if err != nil || res.Release.ID != "uhd" {
		t.Fatalf("missing prefer res=%+v err=%v", res, err)
	}
}

func TestResolvePreferAlternatesPreferSameEdition(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{
		rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-GRP", 50000),
		rel("dc1080web", "The.Signal.1999.Directors.Cut.1080p.WEB-DL.x264-GRP", 5000),
		rel("dc", "The.Signal.1999.Directors.Cut.1080p.BluRay.x264-GRP", 9000),
		rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000),
	}}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: "dc"})
	if err != nil || res.Release.ID != "dc" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(res.Alternates) == 0 || res.Alternates[0].ID != "dc1080web" {
		t.Fatalf("alternates should fail over within the cut first: %+v", res.Alternates)
	}
}

func TestEstimateVariantInfoDoesNotInvent1080pEAC3(t *testing.T) {
	info := estimateVariantInfo(matrixTitle(), rel("x", "Abzurdah 2015", 8000), nil)
	if info.Video() != nil {
		t.Fatalf("unparsed release advertised a picture: %+v", info.Video())
	}
	for _, st := range info.Streams {
		if st.Type == "audio" {
			t.Fatalf("unparsed release advertised audio %+v", st)
		}
	}
}

func TestEstimateVariantInfo(t *testing.T) {
	title := matrixTitle()
	r := rel("x", "ignored", 8000)
	r.Info.Height = 1080
	r.Info.VideoCodec = "h264"
	r.Info.AudioCodec = "eac3"
	r.Info.Channels = "5.1"
	info := estimateVariantInfo(title, r, nil)
	if info.Video() == nil || info.Video().Width != 1920 || info.Video().Height != 1080 {
		t.Fatalf("video %+v", info.Video())
	}
	// 8000 MiB over 136 min ≈ 8235 kbps total.
	if info.BitrateKbps < 7500 || info.BitrateKbps > 9000 {
		t.Errorf("bitrate %d", info.BitrateKbps)
	}
	if info.Duration != title.Runtime || info.Size != r.Size || !info.Estimated || info.Container != "mkv" {
		t.Errorf("info %+v", info)
	}
	audio := info.Streams[1]
	if audio.Channels != 6 || audio.Codec != "eac3" {
		t.Errorf("audio %+v", audio)
	}
}

// A DUAL release of an English film, as a Brazilian viewer sees it: the
// Play Version estimate lists both the release's languages (the original
// English and the Brazilian Portuguese dub) and defaults to the track
// playback picks for that viewer, not the title's original language.
func TestEstimateVariantInfoListsDeclaredLanguages(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Language: "en", Runtime: 100 * time.Minute}
	audio := func(info core.MediaInfo) (langs []string, def string) {
		for _, st := range info.Streams {
			if st.Type != "audio" {
				continue
			}
			name := releaseparse.LanguageBase(releaseparse.LanguageName(st.Language))
			langs = append(langs, name)
			if st.Default {
				def = name
			}
		}
		return langs, def
	}
	// A bare DUAL names two tracks but not the dub: the original plus one
	// unlabelled track, never a guessed language, whoever is watching.
	dual := withParsed(rel("x", "O.Peso.da.Liberdade.2026.1080p.AMZN.WEB-DL.DUAL.DDP5.1.H.264-BiOMA", 8000))
	if !slices.Contains(dual.Info.Languages, releaseparse.LanguageDual) {
		t.Fatalf("test release should parse as DUAL: %v", dual.Info.Languages)
	}
	if langs, def := audio(estimateVariantInfo(title, dual, []string{"pt-BR"})); !slices.Equal(langs, []string{"english", ""}) || def != "english" {
		t.Fatalf("bare DUAL = %v default %q, want [english \"\"] default english", langs, def)
	}
	// A name that states the dub lists it, selected for a viewer who wants it.
	for _, name := range []string{
		"O.Peso.da.Liberdade.2026.1080p.WEB-DL.DUAL.PT-BR.DDP5.1-C76",
		"O.Peso.da.Liberdade.2026.1080p.WEB-DL.NACIONAL.DUAL.DDP5.1-C76",
	} {
		named := withParsed(rel("y", name, 8000))
		langs, def := audio(estimateVariantInfo(title, named, []string{"pt-BR"}))
		if !slices.Contains(langs, "portuguese") || !slices.Contains(langs, "english") || def != "portuguese" {
			t.Fatalf("%s = %v default %q, want portuguese+english, portuguese default", name, langs, def)
		}
		if _, def := audio(estimateVariantInfo(title, named, []string{"en"})); def != "english" {
			t.Fatalf("%s: english viewer default %q, want english", name, def)
		}
	}
}

func TestEstimateVariantInfoPrefersExactFrenchRegion(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Language: "fr-CA"}
	release := withParsed(rel("french-dubs", "Movie.2026.1080p.WEB-DL.VFF-VFQ.DDP5.1-GRP", 8000))
	for _, tc := range []struct {
		wanted []string
		want   string
	}{
		{[]string{"fr-CA", "fr-FR"}, "fr-CA"},
		{[]string{"fr-FR", "fr-CA"}, "fr-FR"},
		{[]string{"fr"}, "fr-FR"},
		{nil, "fr-CA"},
	} {
		var languages []string
		var selected string
		for _, stream := range estimateVariantInfo(title, release, tc.wanted).Streams {
			if stream.Type == "audio" {
				languages = append(languages, stream.Language)
				if stream.Default {
					selected = stream.Language
				}
			}
		}
		if !slices.Equal(languages, []string{"fr-FR", "fr-CA"}) || selected != tc.want {
			t.Errorf("wanted %v: audio = %v, default = %q, want both French regions with default %q", tc.wanted, languages, selected, tc.want)
		}
	}
}

// The indexer a release came from carries a language (a pt-BR tracker's
// releases are pt-BR). A bare DUAL names no dub, so that source language is
// the evidence that fills the unlabelled slot — only when it differs from
// the title's original language, and never a guess from the viewer. An
// explicit language in the name always wins.
func TestEstimateAudioLanguagesFromSourceLanguage(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Language: "en", Runtime: 100 * time.Minute}
	audio := func(info core.MediaInfo) (langs []string, def string) {
		for _, st := range info.Streams {
			if st.Type != "audio" {
				continue
			}
			name := releaseparse.LanguageBase(releaseparse.LanguageName(st.Language))
			if st.Language != "" && name == "" {
				name = st.Language
			}
			langs = append(langs, name)
			if st.Default {
				def = name
			}
		}
		return langs, def
	}
	cases := []struct {
		name       string
		release    string
		sourceLang string
		wanted     []string
		wantLangs  []string
		wantDef    string
	}{
		{
			// A bare DUAL from a Brazilian tracker, on an English film: the
			// dub is the tracker's pt-BR, and a pt-BR viewer hears it.
			name:       "bare DUAL from a pt-BR source, pt-BR viewer",
			release:    "O.Peso.da.Liberdade.2026.1080p.AMZN.WEB-DL.DUAL.DDP5.1.H.264-C76",
			sourceLang: "pt-BR",
			wanted:     []string{"pt-BR"},
			wantLangs:  []string{"english", "portuguese"},
			wantDef:    "portuguese",
		},
		{
			// The same release from an English source names no useful dub:
			// the slot stays unlabelled rather than guessed.
			name:       "bare DUAL from an English source",
			release:    "O.Peso.da.Liberdade.2026.1080p.AMZN.WEB-DL.DUAL.DDP5.1.H.264-C76",
			sourceLang: "en",
			wanted:     []string{"pt-BR"},
			wantLangs:  []string{"english", ""},
			wantDef:    "english",
		},
		{
			// No source language at all keeps the old, unlabelled behaviour.
			name:       "bare DUAL with no source language",
			release:    "O.Peso.da.Liberdade.2026.1080p.AMZN.WEB-DL.DUAL.DDP5.1.H.264-C76",
			sourceLang: "",
			wanted:     []string{"pt-BR"},
			wantLangs:  []string{"english", ""},
			wantDef:    "english",
		},
		{
			name:       "source language when the release has no language tag",
			release:    "Some.Film.2026.1080p.WEB-DL.DDP5.1-GRP",
			sourceLang: "fr",
			wantLangs:  []string{"french"},
			wantDef:    "french",
		},
		{
			// An explicit language in the name beats the source language.
			name:       "explicit ITA wins over an English source",
			release:    "Some.Film.2026.1080p.WEB-DL.ITA.ENG.DDP5.1-GRP",
			sourceLang: "en",
			wanted:     []string{"en"},
			wantLangs:  []string{"english", "italian"},
			wantDef:    "english",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := withParsed(rel("x", tc.release, 8000))
			r.SourceLanguage = tc.sourceLang
			langs, def := audio(estimateVariantInfo(title, r, tc.wanted))
			if !slices.Equal(langs, tc.wantLangs) || def != tc.wantDef {
				t.Fatalf("langs = %v default %q, want %v default %q", langs, def, tc.wantLangs, tc.wantDef)
			}
		})
	}
}

func TestVariantsDoNotWaitForInFlightPlaybackPreparation(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases(), delay: time.Hour}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolved := make(chan struct{})
	defer func() {
		cancel()
		select {
		case <-resolved:
		case <-time.After(5 * time.Second):
			t.Error("cancelled preparation did not end")
		}
	}()
	go func() {
		defer close(resolved)
		_, _ = svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for idx.searches.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("playback preparation never started")
		}
		time.Sleep(time.Millisecond)
	}
	vs, err := svc.Variants(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil || len(vs) != 0 {
		t.Fatalf("cold version picker: %+v %v", vs, err)
	}
	if idx.searches.Load() != 1 {
		t.Fatal("rendering started another indexer search")
	}
}

// ETHE-5 C: Auto first, then up to two same-cut/resolution/HDR alternatives
// in rank order, then today's tiers, with a label that tells the releases
// apart. Names are real scene-style episode releases.
func TestPickVariantsSameQualityAlternatives(t *testing.T) {
	ep := &core.Title{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, Runtime: 45 * time.Minute}
	mk := func(id, name string, sizeMB int64) candidate {
		return candidate{rel: withParsed(rel(id, name, sizeMB))}
	}
	pool := []candidate{
		mk("auto", "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb", 2300),
		mk("dupe", "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb", 2300), // same file from another source
		mk("flux", "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-FLUX", 2400),
		mk("edith", "Show.S01E01.1080p.WEB-DL.AAC2.0.H.264-EDITH", 1600),
		mk("third", "Show.S01E01.1080p.WEB-DL.AAC2.0.H.264-KiNGS", 1500), // over the cap of two
		mk("hevc4k", "Show.S01E01.2160p.WEB-DL.DV.HDR.H.265-GRP", 9000),
		mk("hd720", "Show.S01E01.720p.WEB-DL.H.264-GRP", 900),
	}
	caps := core.ClientCaps{MaxHeight: 2160}
	profile := core.QualityProfile{MaxHeight: 2160, AllowHDR: true, AllowDolbyVision: true}
	out := pickVariants(ep, caps, profile, pool[0].rel, pool, pool, 2, maxVariants, true, nil)
	var ids []string
	for _, v := range out {
		ids = append(ids, v.ID)
	}
	want := []string{"auto", "flux", "edith", "hevc4k", "hd720"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("versions %v, want %v", ids, want)
	}
	if !out[0].Auto || out[1].Auto || out[2].Auto {
		t.Errorf("only the first version is Auto: %+v", out)
	}
	if got := out[1].Label; got != "1080p WEB-DL · DD+ 5.1 · 2.3 GB" {
		// 2400 MB is 2.34 GB, which rounds to 2.3
		t.Errorf("alternative label %q", got)
	}
	if got := out[2].Label; got != "1080p WEB-DL · AAC 2.0 · 1.6 GB" {
		t.Errorf("alternative label %q", got)
	}
	// A smaller cap never drops a tier to make room for an alternative.
	small := pickVariants(ep, caps, profile, pool[0].rel, pool, pool, 2, 4, true, nil)
	var got []string
	for _, v := range small {
		got = append(got, v.ID)
	}
	if strings.Join(got, ",") != "auto,flux,hevc4k,hd720" {
		t.Errorf("max=4 versions %v", got)
	}
	// A pool where only Auto and its copy exist yields no alternatives.
	if out := pickVariants(ep, caps, profile, pool[0].rel, pool[:2], pool[:2], 2, maxVariants, true, nil); len(out) != 1 {
		t.Errorf("duplicate offered as alternative: %+v", out)
	}
}

// ETHE-5 C: alternatives come from the strict profile pool, so a 4K release
// on a 1080p profile is never an alternative, and rendering stays cache-only.
func TestVariantsAlternativesFromStrictPoolCacheOnly(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{
		rel("a", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP", 8000),
		rel("b", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 7000),
		rel("c", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H.264-EDITH", 6000),
		rel("d", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H.264-KiNGS", 5000),
		rel("uhd", "The.Signal.1999.2160p.WEB-DL.DV.HDR.H.265-GRP", 20000),
	}}
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 2
	svc := New(idx, fakeHealth{}, nil, cfg, Options{})
	primeSearchCache(t, svc, webCaps())
	before := idx.searches.Load()
	vs, err := svc.Variants(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, core.MaxVariants)
	if err != nil {
		t.Fatal(err)
	}
	if idx.searches.Load() != before {
		t.Fatalf("Variants spent indexer budget")
	}
	if len(vs) < 3 || !vs[0].Auto {
		t.Fatalf("versions %+v", vs)
	}
	alts := 0
	for _, v := range vs[1:] {
		if v.Release.Info.Height == 2160 {
			t.Errorf("4K release offered on a 1080p profile: %+v", v)
		}
		if variantKey(v.Release.Info) == variantKey(vs[0].Release.Info) {
			alts++
		}
	}
	if alts != 2 {
		t.Errorf("%d alternatives, want 2: %+v", alts, vs)
	}
}

// The owner chooses how many same-quality alternatives are listed (0-4);
// the picker never exceeds core.MaxVariants.
func TestVariantsAlternativeCountSetting(t *testing.T) {
	releases := []core.Release{
		rel("a", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP", 8000),
		rel("b", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 7000),
		rel("c", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H.264-EDITH", 6000),
		rel("d", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H.264-KiNGS", 5000),
		rel("e", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H.264-NTb", 4000),
		rel("f", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H.264-NOGRP", 3000),
	}
	for _, tc := range []struct{ setting, want int }{{0, 0}, {1, 1}, {3, 3}, {9, 5}, {-2, 0}} {
		cfg := testCfg()
		cfg.Resolver.SameQualityAlternatives = tc.setting
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
		primeSearchCache(t, svc, webCaps())
		vs, err := svc.Variants(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, core.MaxVariants)
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		for _, v := range vs[1:] {
			if variantKey(v.Release.Info) == variantKey(vs[0].Release.Info) {
				got++
			}
		}
		if got != tc.want || len(vs) > core.MaxVariants {
			t.Errorf("setting %d: %d alternatives (want %d) in %d versions", tc.setting, got, tc.want, len(vs))
		}
		svc.Close()
	}
}

// Every version names its source and group, so viewers can tell which
// release they would play (#188); Auto carries no size.
func TestVariantLabelsDescribeSourceWithoutGroup(t *testing.T) {
	flux := withParsed(rel("x", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 2300))
	for kind, want := range map[string]string{
		"auto":   "Auto · 1080p WEB-DL · DD+ 5.1",
		"tier":   "1080p WEB-DL",
		"4k":     "1080p WEB-DL",
		"compat": "1080p WEB-DL (High Compatibility)",
		"alt":    "1080p WEB-DL · DD+ 5.1 · 2.2 GB",
	} {
		if got := variantLabel(flux, kind); got != want {
			t.Errorf("%s label %q, want %q", kind, got, want)
		}
	}
	dc := withParsed(rel("dc", "The.Signal.1999.Directors.Cut.1080p.BluRay.x264-AMIABLE", 9000))
	if got := variantLabel(dc, "edition"); got != "Director's Cut — 1080p Blu-ray" {
		t.Errorf("edition label %q", got)
	}
	nogroup := withParsed(rel("n", "The Signal 1999 1080p WEB-DL", 2000))
	nogroup.Info.Group = ""
	if got := variantLabel(nogroup, "auto"); got != "Auto · 1080p WEB-DL" {
		t.Errorf("label without group or audio %q", got)
	}
}

// After a play, Auto is named after the release that actually played when
// that is not one of the explicit versions (Auto resolved past its first
// candidate); an explicit version keeps Auto's own name.
func TestAutoLabelFollowsPlayedRelease(t *testing.T) {
	idx := &fakeIndexer{releases: append(variantReleases(),
		rel("played", "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.DTS-HD.MA.5.1-FraMeSToR", 52000))}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	ctx := context.Background()
	primeSearchCache(t, svc, appleTVCaps())
	base, err := svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, 4)
	if err != nil || len(base) < 2 {
		t.Fatalf("variants %v %v", base, err)
	}
	played := ""
	inList := map[string]bool{}
	for _, v := range base {
		inList[v.Release.ID] = true
	}
	for _, id := range []string{"played", "uhd", "uhd2"} {
		if !inList[id] {
			played = id
			break
		}
	}
	if played == "" {
		t.Skip("every candidate release is an explicit version")
	}
	vs, err := svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), PlayedRelease: played}, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := ""
	for _, r := range idx.releases {
		if r.ID == played {
			want = autoLabel(withParsed(r))
		}
	}
	if vs[0].Label != want || vs[0].Release.ID != played {
		t.Fatalf("auto label after a play of %s: %q, want %q", played, vs[0].Label, want)
	}
	// When Auto played the second-row same-tier alternative (base[1]),
	// Auto's label, release, and bitrate/attributes follow that row.
	sameTierAlt := base[1]
	vs, err = svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), PlayedRelease: sameTierAlt.Release.ID}, 4)
	if err != nil {
		t.Fatal(err)
	}
	wantAltLabel := autoLabel(sameTierAlt.Release)
	if vs[0].Label != wantAltLabel || vs[0].Info.BitrateKbps != sameTierAlt.Info.BitrateKbps || vs[0].Release.ID != sameTierAlt.Release.ID {
		t.Fatalf("auto after playing second-row alternative %s: label=%q (want %q) bitrate=%d (want %d) id=%s",
			sameTierAlt.Release.ID, vs[0].Label, wantAltLabel, vs[0].Info.BitrateKbps, sameTierAlt.Info.BitrateKbps, vs[0].Release.ID)
	}

	// An explicit version in another tier or cut keeps Auto's own name.
	explicit := base[2].Release.ID
	vs, err = svc.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), PlayedRelease: explicit}, 4)
	if err != nil || vs[0].Label != base[0].Label {
		t.Fatalf("auto relabelled for an explicit version: %q (err %v)", vs[0].Label, err)
	}
}

func TestResolutionVariantsBalanceAndBounds(t *testing.T) {
	mk := func(id, name string, size int64) candidate { return candidate{rel: withParsed(rel(id, name, size))} }
	pool := []candidate{
		mk("auto", "The.Signal.1999.1080p.WEB-DL.H.264-TOP", 8000),
		mk("copy", "The.Signal.1999.1080p.WEB-DL.H.264-TOP", 8000),
		mk("hd", "The.Signal.1999.1080p.WEB-DL.H.264-ALT", 7000),
		mk("uhd", "The.Signal.1999.2160p.WEB-DL.H.265-TOP", 16000),
		mk("uhd2", "The.Signal.1999.2160p.WEB-DL.H.265-ALT", 14000),
		mk("uhd3", "The.Signal.1999.2160p.WEB-DL.H.265-THIRD", 13000),
		mk("sd", "The.Signal.1999.720p.WEB-DL.H.264-TOP", 4000),
		mk("sd2", "The.Signal.1999.720p.WEB-DL.H.264-ALT", 3000),
	}
	for _, tc := range []struct {
		name                       string
		alternatives, cap, ceiling int
		want                       string
	}{
		{"two per resolution", 1, 7, 2160, "auto,uhd,hd,sd,uhd2,sd2"},
		{"coverage before duplicates", 3, 3, 2160, "auto,uhd,hd"},
		{"profile ceiling", 1, 7, 1080, "auto,hd,sd,sd2"},
		{"no alternatives", 0, 7, 2160, "auto,uhd,hd,sd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.AlternativesPerResolution = true
			cfg.Resolver.SameQualityAlternatives = tc.alternatives
			svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
			defer svc.Close()
			req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
			got := svc.slotPlanVariants(t.Context(), req, core.QualityProfile{MaxHeight: tc.ceiling}, tc.cap, nil, pool, pool[0].rel, nil, nil, nil)
			var ids []string
			for i, v := range got {
				if v.Auto != (i == 0) {
					t.Fatal("Auto moved")
				}
				ids = append(ids, v.ID)
			}
			if strings.Join(ids, ",") != tc.want {
				t.Fatalf("%v, want %s", ids, tc.want)
			}
		})
	}
	// Exercise the public cache-only path and the actual device/profile filter.
	cfg := testCfg()
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Resolver.SameQualityAlternatives = 1
	idx := &fakeIndexer{}
	for _, c := range pool {
		idx.releases = append(idx.releases, c.rel)
	}
	svc := New(idx, fakeHealth{}, nil, cfg, Options{})
	primeSearchCache(t, svc, webCaps())
	searches := idx.searches.Load()
	got, err := svc.Variants(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, core.MaxVariants)
	if err != nil || len(got) == 0 || !got[0].Auto || idx.searches.Load() != searches {
		t.Fatalf("cache-only mode: %v %v", got, err)
	}
	for _, v := range got {
		if v.Release.Info.Height > 1080 {
			t.Fatalf("device/profile ceiling bypass: %+v", v)
		}
	}
}

// TestSourceVersionsReserveRequireAndKeepAuto is the lasting test for
// per-source Play Version control (#309). The cached results hold several
// remuxes and Blu-ray encodes at every resolution and one WEB-DL at each.
//   - Offer every source (the earlier AlternativesPerSource switch): a WEB-DL
//     shows at 4K and 1080p. Before, six Remux/Blu-ray reservations filled the
//     seven-entry menu first.
//   - Required survives the menu limit: a 720p WEB-DL marked Required is
//     listed even though nine offered cells cannot all fit.
//   - Off leaves the class out.
//   - Auto is the strict profile pick in every mode, and with per-source
//     control on, Variants (Jellyfin, Emby) lists the same releases as
//     VersionSlots (Plex, Vela, Silo).
func TestSourceVersionsReserveRequireAndKeepAuto(t *testing.T) {
	releases := []core.Release{
		rel("auto", "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-TOP", 60000),
		rel("r2", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HDR.HEVC.DTS-HD.MA.5.1-ALT", 58000),
		rel("uhdenc", "The.Signal.1999.2160p.UHD.BluRay.x265.HDR.DTS-HD.MA.5.1-ENC", 30000),
		rel("uhdweb", "The.Signal.1999.2160p.WEB-DL.HDR.DDP5.1.H.265-WEB", 20000),
		rel("hdremux", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-TOP", 30000),
		rel("hdenc", "The.Signal.1999.1080p.BluRay.x264.DTS-HD.MA.5.1-ENC", 12000),
		rel("hdweb", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-WEB", 8000),
		rel("sdremux", "The.Signal.1999.720p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-TOP", 20000),
		rel("sdenc", "The.Signal.1999.720p.BluRay.x264.DTS-HD.MA.5.1-ENC", 5000),
		rel("sdweb", "The.Signal.1999.720p.WEB-DL.DDP5.1.H.264-WEB", 3000),
	}
	offerAll := config.SourceVersionsAll(config.SourceVersionOffer)
	requireSD := offerAll
	requireSD.HD.WEB = config.SourceVersionRequired
	noWEB := offerAll
	noWEB.UHD.WEB, noWEB.FHD.WEB, noWEB.HD.WEB = config.SourceVersionOff, config.SourceVersionOff, config.SourceVersionOff
	menu := func(t *testing.T, legacy bool, matrix *config.SourceVersions) []string {
		t.Helper()
		cfg := testCfg()
		for i := range cfg.Quality.Profiles {
			if cfg.Quality.Profiles[i].Name == "4K" {
				cfg.Quality.Profiles[i].MinHeight = 0 // list 720p as well
			}
		}
		cfg.Resolver.AlternativesPerSource = legacy
		cfg.Resolver.SourceVersions = matrix
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
		defer svc.Close()
		primeSearchCache(t, svc, appleTVCaps())
		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
		slots, err := svc.VersionSlots(context.Background(), req, core.MaxVariants, true)
		if err != nil || len(slots) == 0 || len(slots) > core.MaxVariants || !slots[0].Auto {
			t.Fatalf("slots: %v %+v", err, slots)
		}
		var ids []string
		for _, v := range slots {
			if v.Release.ID != v.ID { // a filled choice, not a placeholder
				ids = append(ids, v.Release.ID)
			}
		}
		listed, err := svc.Variants(context.Background(), req, core.MaxVariants)
		if err != nil {
			t.Fatal(err)
		}
		var listedIDs []string
		for _, v := range listed {
			listedIDs = append(listedIDs, v.Release.ID)
		}
		if (legacy || matrix != nil) && !slices.Equal(ids, listedIDs) {
			t.Fatalf("VersionSlots %v and Variants %v disagree", ids, listedIDs)
		}
		if ids[0] != "auto" {
			t.Fatalf("Auto changed: %v", ids)
		}
		return ids
	}

	off := menu(t, false, nil)
	legacy := menu(t, true, nil)
	for _, want := range []string{"uhdweb", "hdweb"} {
		if !slices.Contains(legacy, want) {
			t.Fatalf("offer every source: %s missing from %v", want, legacy)
		}
	}
	if !slices.Equal(menu(t, false, &offerAll), legacy) {
		t.Fatal("an all-offer matrix differs from the earlier switch")
	}
	if slices.Contains(legacy, "sdweb") {
		t.Fatalf("an offered 720p WEB-DL fit a full menu: %v", legacy)
	}
	required := menu(t, false, &requireSD)
	if !slices.Contains(required, "sdweb") || !slices.Contains(required, "uhdweb") {
		t.Fatalf("required 720p WEB-DL dropped by the menu limit: %v", required)
	}
	for _, id := range menu(t, false, &noWEB) {
		if strings.Contains(id, "web") {
			t.Fatalf("WEB set to off is listed: %s", id)
		}
	}
	if off[0] != legacy[0] || off[0] != required[0] {
		t.Fatalf("Auto differs by mode: off=%s legacy=%s required=%s", off[0], legacy[0], required[0])
	}
}

func TestReleaseChoicesKeepsEveryEligibleCopyAndPutsReadyFirst(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.OfferHigherVersions = true
	cfg.Quality.Rules = nil // use the 1080p default
	idx := &fakeIndexer{releases: variantReleases()}
	svc := New(idx, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	svc.localCacheHas = func(id string) bool { return id == "sd720" }
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}

	ctx := context.Background()
	choices, err := svc.ReleaseChoices(ctx, req, true)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, choice := range choices {
		ids = append(ids, choice.ID)
	}
	if len(ids) != 4 || ids[0] != "sd720" || !slices.Contains(ids, "hd") || !slices.Contains(ids, "hdhevc") || !slices.Contains(ids, "dc") {
		t.Fatalf("release choices: %v, want cached SD followed by all three 1080p releases", ids)
	}
	actual := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Width: 3840, Height: 2160}}}
	if err := svc.CheckReleaseChoice(ctx, req, choices[0].Release, actual); err != core.ErrVersionUnavailable {
		t.Fatalf("probe exceeding the quality ceiling: %v", err)
	}
}
