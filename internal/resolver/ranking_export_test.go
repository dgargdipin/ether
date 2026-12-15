package resolver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A plugin's points join the custom format score: they decide between
// releases of one quality and never lift a release over a better quality.
func TestSortRankingCandidatesPluginPoints(t *testing.T) {
	step := "plugin:example/dub"
	profile := core.QualityProfile{QualityOrder: []core.QualityItem{{Qualities: []string{"webdl-2160"}}, {Qualities: []string{"webdl-1080"}}}}
	web := func(id string, h, cf int) RankingCandidate {
		return RankingCandidate{Release: core.Release{ID: id, Info: core.ReleaseInfo{Height: h, Source: core.SourceWEBDL}}, LanguageOK: true, CustomFormatScore: cf, PluginKeys: map[string]int64{step: int64(cf)}}
	}
	c := []RankingCandidate{web("plain", 2160, 0), web("dub", 1080, 500)}
	SortRankingCandidates(c, profile, nil)
	if c[0].Release.ID != "plain" {
		t.Fatalf("plugin points lifted a lower quality: %v", c[0].Release.ID)
	}
	c = []RankingCandidate{web("plain", 1080, 0), web("dub", 1080, 500)}
	SortRankingCandidates(c, profile, nil)
	if c[0].Release.ID != "dub" {
		t.Fatalf("plugin points did not decide within a quality: %v", c[0].Release.ID)
	}
}

// Reproduces the reported v0.3.34 bug on an English-original movie ("The End of
// Oak Street (2026)") under a Dictionarry 2160p Remux profile where all 2160p
// sources share one quality group and compete by custom format score: a lower-
// scored language-tagged UBWEB WEB-DL (943015) must not outrank higher-scored
// untagged CiNEPHiLES (986715) and FraMeSToR (986695/986680) remuxes when
// OptimisticStart is on, and SortRankingCandidates / SearchReleases must agree
// with Auto Resolve.
func TestOptimisticStartUntaggedOriginalLanguageRemuxBeatsTaggedWebDL(t *testing.T) {
	title := &core.Title{
		Key:           core.MovieKey(920026),
		Type:          core.TypeMovie,
		Title:         "The End of Oak Street",
		OriginalTitle: "The End of Oak Street",
		Year:          2026,
		Runtime:       110 * time.Minute,
		Language:      "en",
	}

	ubwebTaggedName := rel("ubweb-name", "[Tao Chu Jue Ming Jie].The.End.of.Oak.Street.2026.2160p.HMAX.WEB-DL.DDP5.1.Atmos.DV.H.265.ENG-UBWEB", 18000)
	ubwebIndexerAttr := rel("ubweb-attr", "[Tao Chu Jue Ming Jie].The.End.of.Oak.Street.2026.2160p.HMAX.WEB-DL.DDP5.1.Atmos.DV.H.265-UBWEB", 18000)
	ubwebIndexerAttr = withParsed(ubwebIndexerAttr)
	ubwebIndexerAttr.Info.Languages = []string{"english"}
	framestor2 := rel("framestor-2", "The.End.of.Oak.Street.2026.2160p.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD.7.1.Atmos-FraMeSToR", 61000)
	framestor1 := rel("framestor-1", "The.End.of.Oak.Street.2026.Hybrid.2160p.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD.7.1.Atmos-FraMeSToR", 62000)
	cinephiles := rel("cinephiles", "The.End.of.Oak.Street.2026.2160p.UHD.BluRay.REMUX.DV.HDR10Plus.HEVC.TrueHD.7.1.Atmos-CiNEPHiLES", 64000)

	releases := []core.Release{ubwebTaggedName, ubwebIndexerAttr, framestor2, framestor1, cinephiles}

	customFormats := []core.CustomFormat{
		{ID: "cf-cinephiles", Name: "Remux Tier 01 CiNEPHiLES", App: AppRadarr, Specifications: []core.FormatSpecification{
			{Name: "g", Implementation: "ReleaseGroupSpecification", Fields: map[string]json.RawMessage{"value": []byte(`"^CiNEPHiLES$"`)}},
		}},
		{ID: "cf-framestor", Name: "Remux Tier 01 FraMeSToR", App: AppRadarr, Specifications: []core.FormatSpecification{
			{Name: "g", Implementation: "ReleaseGroupSpecification", Fields: map[string]json.RawMessage{"value": []byte(`"^FraMeSToR$"`)}},
		}},
		{ID: "cf-hybrid", Name: "Hybrid", App: AppRadarr, Specifications: []core.FormatSpecification{
			{Name: "h", Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": []byte(`"\bHybrid\b"`)}},
		}},
		{ID: "cf-ubweb", Name: "WEB 2160p", App: AppRadarr, Specifications: []core.FormatSpecification{
			{Name: "g", Implementation: "ReleaseGroupSpecification", Fields: map[string]json.RawMessage{"value": []byte(`"^UBWEB$"`)}},
		}},
	}
	baseProfile := core.QualityProfile{
		Name:             "2160p Remux",
		MaxHeight:        2160,
		AllowHDR:         true,
		AllowDolbyVision: true,
		AllowedQualities: []string{"remux-2160", "bluray-2160", "webdl-2160"},
		QualityOrder: []core.QualityItem{
			{Name: "Merged 2160p", Qualities: []string{"remux-2160", "bluray-2160", "webdl-2160"}},
		},
		CustomFormatScores: map[string]int{
			"cf-cinephiles": 986715,
			"cf-framestor":  986680,
			"cf-hybrid":     15,
			"cf-ubweb":      943015,
		},
	}

	for _, tc := range []struct {
		name        string
		profile     core.QualityProfile
		user        *core.User
		probedUBWEB bool
	}{
		{
			name:    "viewer prefers original with English audio",
			profile: baseProfile,
			user:    &core.User{ID: 1, PreferOriginal: true, AudioLanguages: []string{"en"}},
		},
		{
			name:    "profile Original language",
			profile: func() core.QualityProfile { p := baseProfile; p.Language = core.ProfileLanguageOriginal; return p }(),
			user:    &core.User{ID: 2, AudioLanguages: []string{"en"}},
		},
		{
			name: "profile Preferred English",
			profile: func() core.QualityProfile {
				p := baseProfile
				p.Language = "en"
				p.AudioLanguageMode = core.AudioLanguageModePreferred
				return p
			}(),
			user: &core.User{ID: 3, AudioLanguages: []string{"en"}},
		},
		{
			name:        "ordered viewer languages with probed UBWEB",
			profile:     baseProfile,
			user:        &core.User{ID: 4, AudioLanguages: []string{"en", "es"}},
			probedUBWEB: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Catalog.Language = "en-US"
			cfg.Resolver.OptimisticStart = true
			cfg.Resolver.CustomFormats = customFormats
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = tc.profile.Name, "", nil
			cfg.Quality.Profiles = []core.QualityProfile{tc.profile}

			s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			if tc.probedUBWEB {
				s.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
					if strings.HasPrefix(r.ID, "ubweb-") {
						return core.MediaInfo{
							Container: "mkv",
							Streams: []core.StreamInfo{
								{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
								{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Default: true},
							},
						}, true
					}
					return core.MediaInfo{}, false
				})
			}

			caps := appleTV4K()
			res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: caps, User: tc.user})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if res.Release.ID != "cinephiles" {
				t.Fatalf("OptimisticStart picked %s (%.0f), want cinephiles (986715)", res.Release.ID, res.Release.Score)
			}

			consoleSearch, err := s.SearchReleases(t.Context(), title, SearchOptions{})
			if err != nil {
				t.Fatalf("SearchReleases: %v", err)
			}
			if consoleSearch.Winner != res.Release.ID {
				t.Fatalf("SearchReleases Winner = %s, Auto Resolve = %s", consoleSearch.Winner, res.Release.ID)
			}

			scores := map[string]int{
				"ubweb-name":  943015,
				"ubweb-attr":  943015,
				"framestor-2": 986680,
				"framestor-1": 986695,
				"cinephiles":  986715,
			}
			ranked := make([]RankingCandidate, 0, len(releases))
			for i, r := range releases {
				ranked = append(ranked, RankingCandidate{
					Index:             i,
					Release:           r,
					LanguageOK:        true,
					CustomFormatScore: scores[r.ID],
				})
			}
			SortRankingCandidates(ranked, tc.profile, title)
			if ranked[0].Release.ID != "cinephiles" || ranked[1].Release.ID != "framestor-1" || ranked[2].Release.ID != "framestor-2" {
				t.Fatalf("SortRankingCandidates order = [%s, %s, %s], want [cinephiles, framestor-1, framestor-2]",
					ranked[0].Release.ID, ranked[1].Release.ID, ranked[2].Release.ID)
			}
		})
	}
}

func TestSortRankingCandidatesAppliesResolverPreScoreKeys(t *testing.T) {
	// Foreign title with Preferred English: lower-scored English dub outranks
	// higher-scored untagged original via trackPreference.
	foreignTitle := &core.Title{
		Key:      core.MovieKey(920027),
		Type:     core.TypeMovie,
		Title:    "Foreign Film",
		Year:     2026,
		Language: "es",
	}
	prefEnProfile := core.QualityProfile{
		Name:              "2160p Preferred EN",
		Language:          "en",
		AudioLanguageMode: core.AudioLanguageModePreferred,
		AllowedQualities:  []string{"remux-2160", "webdl-2160"},
		QualityOrder:      []core.QualityItem{{Qualities: []string{"remux-2160", "webdl-2160"}}},
	}
	untaggedOrig := withParsed(rel("spanish-remux", "Foreign.Film.2026.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1-GRP", 60000))
	englishWeb := withParsed(rel("english-web", "Foreign.Film.2026.2160p.WEB-DL.DDP5.1.H.265.ENG-GRP", 18000))

	cands := []RankingCandidate{
		{Release: untaggedOrig, LanguageOK: true, CustomFormatScore: 986715},
		{Release: englishWeb, LanguageOK: true, CustomFormatScore: 943015},
	}
	SortRankingCandidates(cands, prefEnProfile, foreignTitle)
	if cands[0].Release.ID != "english-web" {
		t.Fatalf("SortRankingCandidates did not honor trackPreference on foreign title: got %s", cands[0].Release.ID)
	}

	// Minimum custom format score (belowScore): a candidate meeting the
	// profile minimum outranks one whose non-plugin score falls below it, even
	// if plugin points push its total CustomFormatScore higher.
	minScore := 100
	minProfile := core.QualityProfile{
		MinCustomFormatScore: &minScore,
		QualityOrder:         []core.QualityItem{{Qualities: []string{"webdl-2160"}}},
	}
	belowWithPlugin := RankingCandidate{
		Release:           englishWeb,
		LanguageOK:        true,
		CustomFormatScore: 550,
		PluginKeys:        map[string]int64{"plugin:example/boost": 500},
	}
	meetsMin := RankingCandidate{
		Release:           withParsed(rel("meets-min", "Foreign.Film.2026.2160p.WEB-DL.DDP5.1.H.265-GRP", 18000)),
		LanguageOK:        true,
		CustomFormatScore: 120,
	}
	minCands := []RankingCandidate{belowWithPlugin, meetsMin}
	SortRankingCandidates(minCands, minProfile, nil)
	if minCands[0].Release.ID != "meets-min" {
		t.Fatalf("SortRankingCandidates did not demote belowScore candidate: got %s", minCands[0].Release.ID)
	}
}

func TestPreScoreWinnerRecordsReasonAgainstHigherScoreInTrace(t *testing.T) {
	foreignTitle := &core.Title{
		Key:      core.MovieKey(920028),
		Type:     core.TypeMovie,
		Title:    "La Calle",
		Year:     2026,
		Runtime:  105 * time.Minute,
		Language: "es",
	}
	releases := []core.Release{
		rel("spanish-remux", "La.Calle.2026.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1-CiNEPHiLES", 60000),
		rel("english-web", "La.Calle.2026.2160p.WEB-DL.DDP5.1.H.265.ENG-UBWEB", 18000),
	}
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	cfg.Resolver.CustomFormats = []core.CustomFormat{
		{ID: "cf-remux", Name: "Remux", App: AppRadarr, Specifications: []core.FormatSpecification{
			{Name: "g", Implementation: "ReleaseGroupSpecification", Fields: map[string]json.RawMessage{"value": []byte(`"^CiNEPHiLES$"`)}},
		}},
		{ID: "cf-web", Name: "WEB", App: AppRadarr, Specifications: []core.FormatSpecification{
			{Name: "g", Implementation: "ReleaseGroupSpecification", Fields: map[string]json.RawMessage{"value": []byte(`"^UBWEB$"`)}},
		}},
	}
	profile := core.QualityProfile{
		Name:               "2160p Preferred EN",
		MaxHeight:          2160,
		Language:           "en",
		AudioLanguageMode:  core.AudioLanguageModePreferred,
		AllowedQualities:   []string{"remux-2160", "webdl-2160"},
		QualityOrder:       []core.QualityItem{{Qualities: []string{"remux-2160", "webdl-2160"}}},
		CustomFormatScores: map[string]int{"cf-remux": 986715, "cf-web": 900000},
	}
	cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = profile.Name, "", nil
	cfg.Quality.Profiles = []core.QualityProfile{profile}

	s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })

	res, err := s.Resolve(t.Context(), core.ResolveRequest{
		Title:  foreignTitle,
		Client: appleTV4K(),
		User:   &core.User{ID: 1, AudioLanguages: []string{"en"}},
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Release.ID != "english-web" {
		t.Fatalf("winner = %s, want english-web", res.Release.ID)
	}

	traces := s.Traces()
	if len(traces) == 0 {
		t.Fatal("expected recorded trace")
	}
	tr := traces[len(traces)-1]
	var winnerTrace *CandidateTrace
	for i := range tr.Candidates {
		if tr.Candidates[i].ReleaseID == "english-web" {
			winnerTrace = &tr.Candidates[i]
			break
		}
	}
	if winnerTrace == nil {
		t.Fatal("winner missing from trace candidates")
	}
	const wantReason = "ranked ahead of higher-scored release: preferred audio language track"
	if !strings.Contains(winnerTrace.CompatibilityReason, wantReason) {
		t.Fatalf("winner CompatibilityReason = %q, want substring %q", winnerTrace.CompatibilityReason, wantReason)
	}
}
