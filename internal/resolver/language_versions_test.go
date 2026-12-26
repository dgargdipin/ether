package resolver

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func langRel(id string, langs ...string) core.Release {
	return core.Release{ID: id, Info: core.ReleaseInfo{Height: 1080, Languages: langs}}
}

func TestReleaseCarriesLanguage(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	for _, tc := range []struct {
		name string
		rel  core.Release
		lang string
		want bool
	}{
		{"declared", langRel("a", "italian", "japanese"), "italian", true},
		{"declared by code", langRel("a", "italian"), "it", true},
		{"other", langRel("a", "french"), "italian", false},
		{"untagged is original", langRel("a"), "japanese", true},
		{"untagged is not a dub", langRel("a"), "italian", false},
		{"dual carries original", langRel("a", "dual"), "japanese", true},
		{"bare dual names no dub", langRel("a", "dual"), "italian", false},
		{"bare multi names no dub", langRel("a", "multi"), "italian", false},
		{"multi carries original", langRel("a", "multi"), "japanese", true},
	} {
		if got := languageCovered(svc.releaseAudioLanguages(t.Context(), tc.rel, "ja"), tc.lang); got != tc.want {
			t.Errorf("%s: carries(%v, %s) = %v, want %v", tc.name, tc.rel.Info.Languages, tc.lang, got, tc.want)
		}
	}
	dub := langRel("a", "dual")
	dub.SourceLanguage = "it"
	if !languageCovered(svc.releaseAudioLanguages(t.Context(), dub, "ja"), "italian") {
		t.Error("indexer source language should name a bare DUAL dub")
	}
}

func TestLanguageVersionPicksBestPerLanguage(t *testing.T) {
	title := matrixTitle()
	title.Language = "ja"
	auto := langRel("auto", "japanese")
	ranked := []candidate{
		{rel: auto},
		{rel: langRel("ita-best", "italian", "japanese")},
		{rel: langRel("ita-worse", "italian")},
		{rel: langRel("eng-dual", "english", "japanese")},
		{rel: langRel("fre", "french")},
	}
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	versions := []core.ReleaseVariant{{ID: auto.ID, Release: auto, Auto: true}}
	picks := svc.insertLanguageVersions(t.Context(), core.ResolveRequest{Title: title}, versions, ranked, []string{"english", "italian", "japanese", "french"}, core.QualityProfile{}, false, nil, core.MaxVariants, map[string]string{})
	var ids []string
	for _, p := range picks[1:] {
		ids = append(ids, p.ID)
	}
	// Language order, best first per language, Auto's own language
	// skipped, and a release offered for one language is not repeated
	// for another.
	if want := []string{"eng-dual", "ita-best", "fre"}; !slices.Equal(ids, want) {
		t.Fatalf("picks = %v, want %v", ids, want)
	}
}

func TestLanguageVersionLanguagesSetting(t *testing.T) {
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	user := &core.User{AudioLanguages: []string{"en", "it", "fr", "de"}}
	if got := svc.languageVersionLanguages(core.QualityProfile{}, user); got != nil {
		t.Fatalf("off by default, got %v", got)
	}
	cfg.Resolver.LanguageVersions = true
	svc2 := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc2.Close()
	got := svc2.languageVersionLanguages(core.QualityProfile{}, user)
	if want := []string{"english", "italian", "french"}; !slices.Equal(got, want) {
		t.Fatalf("languages = %v, want capped %v", got, want)
	}
}

func TestLanguageSlotsOnlyFillMissingAudio(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.LanguageVersions = true
	cfg.Resolver.SameQualityAlternatives = 1
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	title := matrixTitle()
	title.Language = "en"
	req := core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{AudioLanguages: []string{"en", "it", "fr"}}}
	langs := svc.languageVersionLanguages(core.QualityProfile{}, req.User)
	auto := langRel("auto", "japanese")
	svc.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
		return core.MediaInfo{Streams: []core.StreamInfo{{Type: "audio", Language: "eng"}}}, r.ID == auto.ID
	})
	cold, err := svc.VersionSlots(t.Context(), req, core.MaxVariants, false)
	if err != nil || len(cold) != 4 || core.VersionSlotLanguage(cold[1].ID) != "italian" ||
		core.VersionSlotLanguage(cold[2].ID) != "french" || core.VersionSlotLanguage(cold[3].ID) != "" {
		t.Fatalf("cold slots = %+v, %v", cold, err)
	}
	alt := langRel("ordinary-ita", "italian")
	dub := langRel("dub", "english", "italian", "french")
	dub.Info.Height = 720
	pool := []candidate{{rel: auto}, {rel: alt}, {rel: dub}}
	slots, picks := svc.menuSlotPicks(t.Context(), core.QualityProfile{}, req, 4, langs, pool, auto, nil)
	if len(slots) != 3 || slots[1].Language != "french" || picks[1].ID != dub.ID || picks[2].ID != alt.ID {
		t.Fatalf("slots %+v, picks %+v, want Auto, French and the ordinary Italian alternative", slots, picks)
	}
	req.PresentedAudioLanguages = []string{"fr"}
	slots, _ = svc.menuSlotPicks(t.Context(), core.QualityProfile{}, req, 4, langs, pool, auto, nil)
	if len(slots) != 2 || slots[1].Kind != "alternative" {
		t.Fatalf("already presented French audio left a redundant slot: %+v", slots)
	}
}

// TestLanguageVersionsMenu is the lasting test for #1148: with the
// setting on, a Japanese title for a viewer who wants English and
// Italian lists Auto (unchanged) then the best English and Italian
// copies; version names show their audio languages in both menu paths.
func TestLanguageVersionsMenu(t *testing.T) {
	releases := []core.Release{
		rel("auto", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1.JPN-TOP", 60000),
		rel("ita", "The.Signal.1999.1080p.BluRay.x265.AAC.2.0.ITA.JPN-ITA", 12000),
		rel("eng", "The.Signal.1999.1080p.BluRay.x265.FLAC.2.0.ENG.JPN-ENG", 11000),
		rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264.JPN-WEB", 8000),
	}
	title := matrixTitle()
	title.Language = "ja"
	user := &core.User{ID: 7, AudioLanguages: []string{"en", "it"}}
	run := func(t *testing.T, on bool) []core.ReleaseVariant {
		t.Helper()
		cfg := testCfg()
		cfg.Resolver.LanguageVersions = on
		// Plex rows come from saved (verified or cached) copies; every
		// release here is one.
		saved := func(context.Context, *core.Title) []core.Release { return slices.Clone(releases) }
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{SavedVersionCandidates: saved})
		defer svc.Close()
		primeSearchCache(t, svc, appleTVCaps())
		req := core.ResolveRequest{Title: title, Client: appleTVCaps(), User: user}
		vs, err := svc.Variants(context.Background(), req, core.MaxVariants)
		if err != nil {
			t.Fatal(err)
		}
		if on {
			for _, protocol := range []core.Protocol{"vela", "plex", "jellyfin"} {
				req.Client.Protocol = protocol
				slots, err := svc.VersionSlots(t.Context(), req, core.MaxVariants, true)
				if err != nil {
					t.Fatal(err)
				}
				listed, err := svc.VersionSlots(t.Context(), req, core.MaxVariants, false)
				if err != nil {
					t.Fatal(err)
				}
				for _, menu := range [][]core.ReleaseVariant{slots, listed} {
					if len(menu) < 3 || !menu[0].Auto || menu[1].Release.ID != "eng" || menu[2].Release.ID != "ita" {
						t.Fatalf("%s: expected Auto, English and Italian, got %+v", protocol, menu)
					}
				}
			}
		}
		return vs
	}
	off := run(t, false)
	on := run(t, true)
	if len(off) == 0 || len(on) == 0 || off[0].Release.ID != on[0].Release.ID || !on[0].Auto {
		t.Fatalf("Auto changed: off %+v on %+v", off, on)
	}
	if len(on) < 3 || on[1].Release.ID != "eng" || on[2].Release.ID != "ita" {
		var ids []string
		for _, v := range on {
			ids = append(ids, v.Release.ID+":"+v.Label)
		}
		t.Fatalf("language versions after Auto = %v", ids)
	}
	for _, want := range []string{"ENG/JPN", "ITA/JPN"} {
		found := false
		for _, v := range on {
			if strings.Contains(v.Label, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("no version label shows %s in %+v", want, on)
		}
	}
	// Names show languages with the setting off too.
	found := false
	for _, v := range off {
		if strings.Contains(v.Label, "JPN") {
			found = true
		}
	}
	if !found {
		t.Errorf("off menu labels show no language: %+v", off)
	}
	seen := map[string]bool{}
	for _, v := range on {
		if seen[v.Release.ID] {
			t.Errorf("duplicate release %s", v.Release.ID)
		}
		seen[v.Release.ID] = true
	}
}

func TestLanguageSlotFallsBackToUntaggedRelease(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.LanguageVersions = true
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()

	title := matrixTitle()
	title.Language = "ro"
	req := core.ResolveRequest{Title: title, Client: webCaps()}
	slot := versionSlot{Kind: "language", Language: "english"}
	dub := langRel("dub", "multi", "french")
	untagged := langRel("untagged")
	probedFrench := langRel("probed-french")
	svc.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
		return core.MediaInfo{Streams: []core.StreamInfo{{Type: "audio", Language: "fra"}}}, r.ID == probedFrench.ID
	})
	ranked := []candidate{{rel: dub, langOK: true}, {rel: probedFrench}, {rel: untagged}, {rel: langRel("second-untagged")}}
	pool := svc.menuAudioCandidates(t.Context(), ranked, []string{slot.Language}, title)
	slots, picks := svc.menuSlotPicks(t.Context(), core.QualityProfile{}, req, core.MaxVariants, []string{slot.Language}, pool, dub, nil)
	i := slices.Index(slots, slot)
	if i >= 0 && picks[i].ID != "" {
		t.Fatalf("menu should have no English pick, got %v", picks[i])
	}
	if len(pool) != 1 || pool[0].rel.ID != dub.ID {
		t.Fatalf("shared menu pool should only contain the admitted copy, got %+v", pool)
	}
	// A previously listed file is still subject to today's audio evidence.
	stalePicks := []core.Release{dub}
	matcher := svc.newSlotMatcher(t.Context(), slot, 0, stalePicks, core.Release{}, title.Language)
	got, _, _ := partitionSlotCandidates(matcher, 0, stalePicks, pool, ranked)
	if len(got) != 2 || got[0].rel.ID != untagged.ID || got[1].rel.ID != "second-untagged" {
		t.Fatalf("expected only the untagged copies in ranked order, got %+v", got)
	}
	got, _, _ = partitionSlotCandidates(matcher, 0, stalePicks, pool, ranked[:2])
	if len(got) != 0 {
		t.Fatalf("French copies must not fill the English slot, got %+v", got)
	}
	english := langRel("english", "english")
	got, _, _ = partitionSlotCandidates(matcher, 0, stalePicks, append(pool, candidate{rel: english}), ranked)
	if len(got) != 1 || got[0].rel.ID != english.ID {
		t.Fatalf("a match should take precedence over untagged copies, got %+v", got)
	}
}
