package resolver

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
)

func TestNativeCustomFormatLookaroundsAndGrouping(t *testing.T) {
	defs, err := ImportCustomFormats([]byte(`{"trash_id":"atmos","name":"Audio","trash_scores":{"default":5000},"specifications":[{"name":"TrueHD","implementation":"ReleaseTitleSpecification","required":true,"fields":{"value":"True[ .-]?HD"}},{"name":"not DD","implementation":"ReleaseTitleSpecification","required":true,"negate":true,"fields":{"value":"(?<!e-)\\b(ac-?3)\\b"}},{"name":"optional","implementation":"ReleaseTitleSpecification","fields":{"value":"DoesNotMatch"}},{"name":"group","implementation":"ReleaseGroupSpecification","fields":{"value":"^GRP$"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewFormatScorer(defs)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, group string
		score       int
	}{{"Movie.TrueHD.Atmos", "GRP", 5000}, {"Movie.TrueHD.AC3", "GRP", 0}, {"Movie.TrueHD", "OTHER", 0}, {"Movie.EAC3", "GRP", 0}} {
		score, matches, err := s.Score(core.Release{Name: tt.name, Info: core.ReleaseInfo{Group: tt.group}})
		if err != nil || score != tt.score {
			t.Fatalf("%s: score %d matches %v err %v", tt.name, score, matches, err)
		}
	}
	score, _, err := s.ScoreWithScores(core.Release{Name: "Movie.TrueHD", Info: core.ReleaseInfo{Group: "GRP"}}, map[string]int{"atmos": -500})
	if err != nil || score != -500 {
		t.Fatalf("override %d %v", score, err)
	}
	if _, err := ImportCustomFormats([]byte(`{"name":"unknown","specifications":[{"implementation":"ImaginarySpecification"}]}`)); err == nil {
		t.Fatal("unknown spec silently imported")
	}
}

func TestCroppedWidescreenResolutionMatching(t *testing.T) {
	for _, tt := range []struct {
		width, height, tier, heightOnly int
	}{
		{3840, 1746, 2160, 2000},
		{3840, 1600, 2160, 2000},
		{1920, 800, 1080, 1040},
	} {
		t.Run(strconv.Itoa(tt.width)+"x"+strconv.Itoa(tt.height), func(t *testing.T) {
			probe := localmedia.NewProbe(core.MediaInfo{Streams: []core.StreamInfo{
				{Type: "video", Width: tt.width, Height: tt.height, Codec: "hevc"},
			}})
			rel := core.Release{Info: core.ReleaseInfo{Height: 720, Source: core.SourceWEBDL}}
			probe.ApplyTo(&rel.Info)
			if rel.Info.Height != tt.tier {
				t.Fatalf("probed release height = %d, want %d", rel.Info.Height, tt.tier)
			}
			if video := probe.Info.Video(); video.Width != tt.width || video.Height != tt.height {
				t.Fatalf("probed dimensions = %dx%d, want %dx%d", video.Width, video.Height, tt.width, tt.height)
			}

			resolution := core.FormatSpecification{
				Implementation: "ResolutionSpecification",
				Fields:         map[string]json.RawMessage{"value": json.RawMessage(strconv.Itoa(tt.tier))},
			}
			otherResolution := resolution
			otherResolution.Negate = true
			scorer, err := NewFormatScorer([]core.CustomFormat{
				{ID: "matching-resolution", Name: "Matching resolution", Specifications: []core.FormatSpecification{resolution}},
				{ID: "blocked-resolution", Name: "Blocked resolution", Specifications: []core.FormatSpecification{otherResolution}},
			})
			if err != nil {
				t.Fatal(err)
			}
			scores := map[string]int{"matching-resolution": 100, "blocked-resolution": -999999}
			quality := "webdl-" + strconv.Itoa(tt.tier)
			order := []core.QualityItem{{Qualities: []string{quality}}}
			for _, height := range []int{rel.Info.Height, tt.heightOnly} {
				rel.Info.Height = height
				score, _, err := scorer.ScoreForProfile(rel, scores, nil)
				if err != nil || score != 100 {
					t.Fatalf("height %d: score = %d, err = %v, want 100", height, score, err)
				}
				if !qualityGateMatch(quality, rel.Info) || core.QualityPosition(order, rel.Info, height) != 1 {
					t.Fatalf("height %d did not match quality %s", height, quality)
				}
			}
		})
	}
}

func TestNativeSourceAndQualityProfile(t *testing.T) {
	defs, err := ImportCustomFormats([]byte(`{"name":"WEB","specifications":[{"implementation":"SourceSpecification","fields":{"value":7}}],"trash_scores":{"default":100}}`))
	if err != nil {
		t.Fatal(err)
	}
	s, _ := NewFormatScorer(defs)
	score, _, err := s.Score(core.Release{Info: core.ReleaseInfo{Source: core.SourceWEBDL}})
	if err != nil || score != 100 {
		t.Fatalf("native WEB enum %d %v", score, err)
	}
	imported, err := ImportQualityProfile([]byte(`{"name":"HD","minFormatScore":5,"items":[{"name":"WEB 1080p","allowed":true,"items":["WEBDL-1080p","WEBRip-1080p"]},{"name":"Remux-2160p","allowed":false}],"formatItems":{"Audio":"atmos"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(imported.Profile.AllowedQualities) != 2 || imported.Profile.MaxHeight != 1080 || *imported.Profile.MinCustomFormatScore != 5 || imported.FormatIDs["Audio"] != "atmos" {
		t.Fatalf("import: %+v", imported)
	}
}

type controlledHealth struct {
	slowStarted   chan struct{}
	slowCancelled chan struct{}
}

func (h controlledHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	if strings.Contains(string(nzb), "uhd") {
		close(h.slowStarted)
		<-ctx.Done()
		close(h.slowCancelled)
		return false, ctx.Err()
	}
	select {
	case <-h.slowStarted:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return true, nil
}
func TestHealthRaceCancelsSlowPreferredCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.HealthRace = 2
		h := controlledHealth{make(chan struct{}), make(chan struct{})}
		releases := movieReleases()
		releases[1].Name = "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-ALT"
		releases[1].Size = 35000 << 20
		svc := New(&fakeIndexer{releases: releases}, h, nil, cfg, Options{})
		defer svc.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
		if err != nil || res.Release.ID != "hd" {
			t.Fatalf("race got %+v %v", res, err)
		}
		select {
		case <-h.slowCancelled:
		default:
			t.Fatal("slow loser not joined")
		}
	})
}
func TestHealthRaceLetsHigherTierFinish(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		t.Run(strconv.FormatBool(healthy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testCfg()
				cfg.Resolver.HealthRace = 4
				cfg.Resolver.SourcePreference = PreferUsenet
				finish := make(chan struct{})
				hdChecked := make(chan struct{})
				health := windowHealth(func(ctx context.Context, id string) (bool, error) {
					if id == "uhd" {
						select {
						case <-finish:
							return healthy, nil
						case <-ctx.Done():
							return false, ctx.Err()
						}
					}
					if id == "hd" {
						close(hdChecked)
					}
					return true, nil
				})
				releases := movieReleases()
				releases[1].Name = "The.Signal.1999.1080p.BluRay.REMUX.AVC.TrueHD.7.1-ALT"
				svc := New(&fakeIndexer{releases: releases}, health, nil, cfg, Options{})
				defer svc.Close()
				ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
				done := make(chan struct{})
				var res *core.Resolution
				var err error
				go func() {
					defer close(done)
					res, err = svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
				}()
				synctest.Wait()
				select {
				case <-hdChecked:
				default:
					t.Error("the bounded race did not sample HD alongside UHD")
				}
				select {
				case <-done:
					t.Error("Auto picked a lower tier while UHD was being checked")
				default:
				}
				close(finish)
				<-done
				want := "uhd"
				if !healthy {
					want = "hd"
				}
				if err != nil || res == nil || res.Release.ID != want {
					t.Fatalf("Auto = %+v, %v, want %s", res, err, want)
				}
				if !healthy && svc.Traces()[0].PlaybackReason != "Higher-ranked releases did not pass their playback checks." {
					t.Fatalf("missing fallback reason: %+v", svc.Traces()[0])
				}
			})
		})
	}
}

func TestFlightKeyIncludesBandwidthAndCodecs(t *testing.T) {
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	p := defaultProfile()
	a := flightKey(req, p)
	req.Client.MaxBitrateKbps = 3000
	if a == flightKey(req, p) {
		t.Fatal("different remote caps coalesced")
	}
}
func TestRemoteBandwidthFitWins(t *testing.T) {
	cfg := testCfg()
	cfg.Quality.Rules = nil // the remote profile applies, not the Apple TV rule
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, nil, nil, cfg, Options{})
	defer svc.Close()
	c := appleTVCaps()
	c.Remote = true
	c.MaxBitrateKbps = 6000
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: c})
	if err != nil || res.Release.ID != "sd720" {
		t.Fatalf("bandwidth fit %+v %v", res, err)
	}
}

type backgroundBadHealth struct{ entered, release chan struct{} }

func (h backgroundBadHealth) Check(ctx context.Context, _ []byte) (bool, error) {
	close(h.entered)
	select {
	case <-h.release:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
func TestOptimisticStartChecksAndMarksBad(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	h := backgroundBadHealth{make(chan struct{}), make(chan struct{})}
	svc := New(&fakeIndexer{releases: movieReleases()}, h, nil, cfg, Options{})
	defer svc.Close()
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
	if err != nil || res.Release.ID != "uhd" {
		t.Fatalf("optimistic start %+v %v", res, err)
	}
	<-h.entered
	close(h.release)
	svc.bgWG.Wait()
	if !svc.isBad("uhd") {
		t.Fatal("background failure did not mark bad")
	}
}
func TestCustomFormatScoresAndMinimumAppearInTrace(t *testing.T) {
	cfg := testCfg()
	defs, err := ImportCustomFormats([]byte(`{"trash_id":"small","name":"720","trash_scores":{"default":1000},"specifications":[{"implementation":"ResolutionSpecification","fields":{"value":720}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Resolver.CustomFormats = defs
	minimum := 1
	for i := range cfg.Quality.Profiles {
		cfg.Quality.Profiles[i].MinCustomFormatScore = &minimum
		cfg.Quality.Profiles[i].CustomFormatScores[defs[0].ID] = 1000
	}
	svc := New(&fakeIndexer{releases: movieReleases()}, nil, nil, cfg, Options{})
	defer svc.Close()
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || res.Release.ID != "sd720" {
		t.Fatalf("custom score %+v %v", res, err)
	}
	found := false
	for _, c := range svc.Traces()[0].Candidates {
		if c.ReleaseID == "sd720" {
			for _, m := range c.CustomFormats {
				found = found || (m.ID == defs[0].ID && m.Score == 1000)
			}
		}
	}
	if !found {
		t.Fatal("score explanation absent")
	}
}

func TestClientRejectionDoesNotHideTitleForOtherClients(t *testing.T) {
	svc := New(&fakeIndexer{releases: movieReleases()[:1]}, nil, nil, testCfg(), Options{})
	defer svc.Close()
	if _, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}); err == nil {
		t.Fatal("web accepted incompatible 4K DV")
	}
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
	if err != nil || res.Release.ID != "uhd" {
		t.Fatalf("client rejection poisoned availability: %+v %v", res, err)
	}
}

func TestNativeLanguageSpecifications(t *testing.T) {
	defs, err := ImportCustomFormats([]byte(`[
		{"trash_id":"not-original","name":"Language: Not Original","trash_scores":{"default":-10000},"specifications":[{"name":"Not Original","implementation":"LanguageSpecification","negate":true,"required":false,"fields":{"value":-2}}]},
		{"trash_id":"korean","name":"Korean","trash_scores":{"default":10},"specifications":[{"name":"Korean","implementation":"LanguageSpecification","fields":{"value":21}}]},
		{"trash_id":"not-only-english","name":"Not Only English","trash_scores":{"default":1},"specifications":[{"name":"Except English","implementation":"LanguageSpecification","fields":{"value":1,"exceptLanguage":true}}]}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewFormatScorer(defs)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		langs    []string
		original string
		score    int
	}{
		{[]string{"korean"}, "korean", 10 + 1},
		{[]string{"english"}, "korean", -10000},
		{[]string{"english"}, "english", 0},
		{[]string{"english", "korean"}, "korean", 10 + 1},
		// Unknown original language: Original names no language, as in Radarr.
		{[]string{"english"}, "", -10000},
	} {
		score, matches, err := s.ScoreForTitle(core.Release{Info: core.ReleaseInfo{Languages: tt.langs}}, nil, tt.original)
		if err != nil || score != tt.score {
			t.Fatalf("%v original=%q: score %d matches %v err %v", tt.langs, tt.original, score, matches, err)
		}
	}
	for _, v := range []int{-3, 59} {
		if _, err := NewFormatScorer([]core.CustomFormat{{Name: "bad", Specifications: []core.FormatSpecification{{Implementation: "LanguageSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(strconv.Itoa(v))}}}}}); err == nil {
			t.Fatalf("language value %d imported", v)
		}
	}
	if got := originalLanguage(&core.Title{Language: "ko"}); got != "korean" {
		t.Fatalf("originalLanguage(ko) = %q", got)
	}
}

func TestFrenchRegionsMatchImportedFrenchFormat(t *testing.T) {
	defs, err := ImportCustomFormats([]byte(`[
		{"trash_id":"french","name":"French","trash_scores":{"default":10},"specifications":[{"name":"French","implementation":"LanguageSpecification","fields":{"value":2}}]}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	scorer, err := NewFormatScorer(defs)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tag, language string
	}{
		{"VFF", "french-france"},
		{"VFQ", "french-canada"},
	} {
		release := withParsed(rel("audio", "The.Signal.1999.1080p.WEB-DL."+tc.tag+".x264-GRP", 4000))
		score, matches, err := scorer.ScoreForProfile(release, map[string]int{"french": 10}, matrixTitle())
		if err != nil || score != 10 {
			t.Errorf("%s scored %d, matches %v, err %v; want 10", tc.tag, score, matches, err)
		}
		if id, ok := dictionarryLanguageEnum(tc.language); !ok || id != 2 {
			t.Errorf("Dictionarry %s = %d, %v; want French enum 2", tc.language, id, ok)
		}
		var profile QualityImport
		applyDictionarryLanguages(&profile, []dictionarryLangRule{{name: tc.language, kind: "must"}})
		if profile.Profile.Language != "french" || len(profile.Warnings) != 0 {
			t.Errorf("Dictionarry profile imported %q and warnings %v, want French", profile.Profile.Language, profile.Warnings)
		}
	}
}

// Sparse profile maps retain the existing global fallback; imports explicitly
// backfill zeroes for unrelated formats.
func TestScoreForTitleSparseProfileMapInheritsGlobalScores(t *testing.T) {
	defs := []core.CustomFormat{
		format("a", "A", map[string]int{"default": 10}, titleSpec),
		format("b", "B", map[string]int{"default": 20}, titleSpec),
	}
	release := core.Release{Name: "x", Info: core.ReleaseInfo{Languages: []string{"english"}}}
	scorer, err := NewFormatScorer(withDefaults(defs, map[string]int{"a": 5, "b": 7}))
	if err != nil {
		t.Fatal(err)
	}
	score := func(overrides map[string]int) int {
		t.Helper()
		total, _, err := scorer.ScoreForTitle(release, overrides, "")
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	if got := score(nil); got != 12 {
		t.Fatalf("global scores total %d, want 12", got)
	}
	if got := score(map[string]int{"b": 7}); got != 12 {
		t.Fatalf("profile map total %d, want 12 (absent format inherits global score)", got)
	}
	if got := score(map[string]int{}); got != 12 {
		t.Fatalf("empty profile map total %d, want 12", got)
	}
	if got := score(map[string]int{"a": -4}); got != 3 {
		t.Fatalf("negative profile score total %d, want 3", got)
	}
}

// The connection fit is a gate, so no streaming format scores it again.
func TestBandwidthIsNotAStreamingFormat(t *testing.T) {
	title := &core.Title{Runtime: 100 * time.Minute}
	rel := core.Release{Size: 2 << 30, Info: core.ReleaseInfo{VideoCodec: "h264", AudioCodec: "aac"}}
	caps := core.ClientCaps{MaxBitrateKbps: 1000, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}
	if note := compatibilityNote(rel, caps, title); !strings.Contains(note, "exceeds client cap") {
		t.Fatalf("note %q", note)
	}
	got := builtinFormatMatches(rel, core.QualityProfile{}, caps, formatFacts{})
	if want := []string{core.CodecFormat("h264"), core.AudioFormat("aac"), core.FormatAudioDirect}; !slices.Equal(got, want) {
		t.Fatalf("formats %v, want %v", got, want)
	}
}

func TestImportCustomFormatsPreservesSonarrApp(t *testing.T) {
	defs, err := ImportCustomFormats([]byte(`{"trash_id":"r","name":"Remux","app":"sonarr",
		"specifications":[{"implementation":"SourceSpecification","fields":{"value":7}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || defs[0].App != AppSonarr {
		t.Fatalf("app not preserved: %+v", defs)
	}
}
