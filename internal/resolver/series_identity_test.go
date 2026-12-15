package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestEpisodeRejectsSameNamedRebootAndUsesSeriesYear(t *testing.T) {
	title := &core.Title{Key: core.EpisodeKey(100, 2, 2), Type: core.TypeEpisode, Title: "Stone and Sky", ShowKey: core.ShowKey(100), ShowTitle: "Space Pilot", ShowYear: 2005, Year: 2006, Season: 2, Episode: 2, Runtime: 45 * time.Minute}
	wrong := rel("reboot", "Space.Pilot.2023.S02E02.1080p.WEB.H264-GRP", 2000)
	wrong.Grabs = 10000
	right := rel("original", "Space.Pilot.2005.S02E02.1080p.WEB.H264-GRP", 2000)
	for _, r := range []core.Release{right, rel("no-year", "Space.Pilot.S02E02.1080p.WEB.H264-GRP", 2000)} {
		idx := &fakeIndexer{releases: []core.Release{wrong, rel("unnamed-reboot", "Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", 2000), r}}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{
			EpisodeIdentity: func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
				return core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{
					"Space Pilot": {{Year: 2023, EpisodeTitle: "Light"}},
				}}, nil
			},
		})
		got, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: title, Client: webCaps()})
		if err != nil || got.Release.ID != r.ID {
			t.Fatalf("selected a reboot for the original: %+v %v", got, err)
		}
		if search := searchRequestFor(title); search.Year != 2005 {
			t.Fatalf("search used episode year %d instead of series year", search.Year)
		}
	}
}

func TestTorrentTargetCarriesSeriesAndEpisodeIdentity(t *testing.T) {
	req := core.SearchRequest{Type: core.TypeEpisode, Year: 2005, Season: 2, Episode: 2, EpisodeTitle: "Stone and Sky"}
	rel := core.Release{ID: "r", Protocol: core.ProtocolTorrent}
	for range 2 {
		rel = withTarget(rel, req)
		if rel.ID != "r" || rel.Target == nil || rel.Target.ShowYear != 2005 || rel.Target.EpisodeTitle != req.EpisodeTitle {
			t.Fatalf("lost target identity: %+v", rel.Target)
		}
	}
}

func TestCombinedSeriesSeasonIdentity(t *testing.T) {
	const japan = "James.May.Our.Man.in.Japan.S01E01.Go.2160p.AMZN.WEB-DL.HDR.DDP5.1.H.265-aKraa"
	const italy = "James.May.Our.Man.In.Italy.S01E01.2160p.AMZN.WEB-DL.DDP5.1.HDR.HEVC-FLUX"
	const umbrella = "James May: Our Man In..."
	order := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	for _, tc := range []struct {
		name    string
		seasons map[int]string
		aliases []string
		right   string
	}{
		{"series aliases", map[int]string{1: "Our Man in Japan", 2: "Our Man in Italy"}, []string{"James May: Our Man in Japan", "James May: Our Man in Italy"}, japan},
		{"full season names without aliases", map[int]string{1: "Our Man in Japan", 2: "Our Man in Italy"}, nil, japan},
		{"short season names without aliases", map[int]string{1: "Japan", 2: "Italy"}, nil, japan},
		{"episode title on umbrella release", map[int]string{1: "Japan", 2: "Italy"}, nil, "James.May.Our.Man.In.S01E01.Go.2160p.AMZN.WEB-DL.HDR.DDP5.1.H.265-aKraa"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := &core.Title{
				Type: core.TypeEpisode, ShowKey: core.ShowKey(1), ShowTitle: umbrella, ShowYear: 2020,
				ShowIDs: core.IDs{TVDB: 360888}, Season: 1, Episode: 1, Title: "Go!",
				EpisodeOrder: order, ShowAlternativeTitles: tc.aliases,
			}
			cfg := testCfg()
			svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{
				EpisodeIdentity: func(_ context.Context, show core.RatingKey, gotOrder core.EpisodeOrder, season, episode int, _ []string) (core.EpisodeIdentity, error) {
					if show != title.ShowKey || gotOrder != order || season != 1 || episode != 1 {
						t.Fatalf("unexpected metadata lookup: %v %v S%dE%d", show, gotOrder, season, episode)
					}
					return core.EpisodeIdentity{Seasons: tc.seasons}, nil
				},
			})
			makeRelease := func(id, name string) core.Release {
				return core.Release{ID: id, Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolUsenet}
			}
			caps := appleTVCaps()
			profile := SelectProfileForMedia(cfg.Quality, caps, nil, titleMedia(title))
			results := []core.Release{
				makeRelease("italy", italy),
				makeRelease("umbrella", "James.May.Our.Man.In.S01E01.2160p.AMZN.WEB-DL.HDR.DDP5.1.H.265-aKraa"),
				makeRelease("correct", tc.right),
			}
			results[0].TitleIDs = title.ShowIDs
			req := core.ResolveRequest{Title: title, Client: caps}
			trace := &Trace{}
			got, _, err := svc.rankCandidates(t.Context(), req, searchRequestFor(title), profile, results, trace, "")
			if err != nil || len(got) != 2 || got[0].rel.ID != "correct" || got[1].rel.ID != "umbrella" {
				t.Fatalf("expected correct release ahead of umbrella fallback, with Italy rejected: %v, trace=%+v", err, trace.Candidates)
			}
			if !trace.Candidates[0].Rejected || trace.Candidates[0].Reason != "release names another season" {
				t.Fatalf("Italy rejection = %+v", trace.Candidates[0])
			}
			if svc.RememberedReleaseAllowed(t.Context(), title, results[0]) {
				t.Fatal("remembered Italy release still eligible")
			}
		})
	}
}

func TestGenericSeasonLabels(t *testing.T) {
	generic := []string{
		"", "Season 1", "Season 1 (2020)", "2023-2024", "2023 Season",
		"Season 1: Part 2", "1st Season", "The Final Season", "The Final Season Part 2",
		"Limited Series", "Miniseries", "Year 1", "Year One", "Cycle 1", "Cour 2",
		"Chapter 3", "Act II", "Specials", "Staffel 1", "Saison 2", "Temporada 3",
		"Stagione 1", "Seizoen 4", "Сезон 1", "シーズン1", "시즌 1", "第1季",
	}
	for _, name := range generic {
		if !isGenericSeasonLabel(identityWords(name)) {
			t.Errorf("isGenericSeasonLabel(%q) = false, want true", name)
		}
	}
	distinctive := []string{
		"Japan", "Italy", "Our Man in Japan", "The Book of Carol",
		"Book 1: Water", "Season 1: Phantom Blood", "Mix", "Civil", "Wano Arc",
	}
	for _, name := range distinctive {
		if isGenericSeasonLabel(identityWords(name)) {
			t.Errorf("isGenericSeasonLabel(%q) = true, want false", name)
		}
	}
}

func parsedRel(id, name string, mb int64) core.Release {
	r := rel(id, name, mb)
	r.Info = releaseparse.Parse(name)
	return r
}

func TestSeasonIdentitySiblingSubstringInCanonicalTitle(t *testing.T) {
	title := &core.Title{
		Type: core.TypeEpisode, ShowKey: core.ShowKey(2),
		ShowTitle: "The Walking Dead: Daryl Dixon", ShowYear: 2023,
		Season: 2, Episode: 1, Title: "La Gentillesse Des Etrangers",
	}
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{
		EpisodeIdentity: func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{
				Seasons: map[int]string{1: "Daryl Dixon", 2: "The Book of Carol"},
			}, nil
		},
	})
	plain := parsedRel("plain", "The.Walking.Dead.Daryl.Dixon.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	subtitled := parsedRel("subtitled", "The.Walking.Dead.Daryl.Dixon.The.Book.of.Carol.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	caps := appleTVCaps()
	profile := SelectProfileForMedia(cfg.Quality, caps, nil, titleMedia(title))
	req := core.ResolveRequest{Title: title, Client: caps}
	trace := &Trace{}
	got, _, err := svc.rankCandidates(t.Context(), req, searchRequestFor(title), profile, []core.Release{plain, subtitled}, trace, "")
	if err != nil || len(got) != 2 || got[0].rel.ID != "subtitled" || got[1].rel.ID != "plain" {
		t.Fatalf("expected both canonical and S2-subtitled releases eligible, got=%v err=%v trace=%+v", len(got), err, trace.Candidates)
	}
}

func TestGenericSeasonYearDoesNotDemoteHigherQuality(t *testing.T) {
	title := &core.Title{
		Type: core.TypeEpisode, ShowKey: core.ShowKey(3),
		ShowTitle: "Harbor Watch", ShowYear: 2020,
		Season: 1, Episode: 1, Title: "First Light",
	}
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{
		EpisodeIdentity: func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{
				Seasons: map[int]string{1: "Season 1 (2020)", 2: "Season 2 (2021)"},
			}, nil
		},
	})
	remux := parsedRel("remux", "Harbor.Watch.S01E01.2160p.BluRay.REMUX.HEVC-GRP", 18000)
	low := parsedRel("low", "Harbor.Watch.S01E01.First.Light.720p.WEB-DL.H264-GRP", 900)
	caps := appleTVCaps()
	profile := SelectProfileForMedia(cfg.Quality, caps, nil, titleMedia(title))
	req := core.ResolveRequest{Title: title, Client: caps}
	got, _, err := svc.rankCandidates(t.Context(), req, searchRequestFor(title), profile, []core.Release{low, remux}, nil, "")
	if err != nil || len(got) != 2 || got[0].rel.ID != "remux" {
		t.Fatalf("generic season name caused episode-titled 720p to beat 2160p remux: got=%+v err=%v", got, err)
	}
}

func TestSeasonIdentityAllowsAnimeAbsoluteAndOrderAliases(t *testing.T) {
	id := localIdentity{core.EpisodeIdentity{
		Seasons: map[int]string{1: "East Blue", 2: "Alabasta", 3: "Skypiea"},
	}}
	t.Run("anime continuous absolute", func(t *testing.T) {
		title := &core.Title{
			Type: core.TypeEpisode, ShowTitle: "Sample Anime",
			Season: 2, Episode: 1, AbsoluteEpisode: 27, Genres: []string{"Animation"},
		}
		sreq := searchRequestFor(title)
		sreq.Anime = true
		absRel := parsedRel("abs", "[SubsPlease] Sample Anime East Blue - 27 (1080p).mkv", 1200)
		if reason := id.otherSeason(absRel, title, sreq); reason != "" {
			t.Fatalf("continuous absolute release rejected: %q", reason)
		}
		wrongSeason := parsedRel("wrong", "Sample.Anime.East.Blue.S01E01.1080p.WEB-DL.H264-GRP", 1200)
		if reason := id.otherSeason(wrongSeason, title, sreq); reason == "" {
			t.Fatal("explicit S01E01 with sibling arc name should still be rejected")
		}
	})
	t.Run("tmdb tvdb alias season", func(t *testing.T) {
		title := &core.Title{Type: core.TypeEpisode, ShowTitle: "Sample Show", Season: 2, Episode: 10}
		sreq := searchRequestFor(title)
		sreq.AltSeason, sreq.AltEpisode = 3, 1
		aliasRel := parsedRel("alias", "Sample.Show.Skypiea.S03E01.1080p.WEB-DL.H264-GRP", 1500)
		if reason := id.otherSeason(aliasRel, title, sreq); reason != "" {
			t.Fatalf("alias-season release rejected: %q", reason)
		}
		mismatched := parsedRel("wrong", "Sample.Show.Skypiea.S02E10.1080p.WEB-DL.H264-GRP", 1500)
		if reason := id.otherSeason(mismatched, title, sreq); reason == "" {
			t.Fatal("non-alias release naming sibling season should still be rejected")
		}
	})
}

func TestCombinedSeriesOnDemandTargetAndNamesakeRemembered(t *testing.T) {
	title := &core.Title{
		Type: core.TypeEpisode, ShowKey: core.ShowKey(4),
		ShowTitle: "James May: Our Man In...", ShowYear: 2020,
		ShowIDs: core.IDs{IMDB: "tt10622058"}, Season: 1, Episode: 1, Title: "Go!",
	}
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{
		EpisodeIdentity: func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{
				Seasons: map[int]string{1: "Our Man in Japan", 2: "Our Man in Italy"},
				OtherShows: map[string][]core.EpisodeNamesake{
					"James May: Our Man In...": {{Year: 2012}},
				},
			}, nil
		},
	})
	const name = "James.May.Our.Man.in.Japan.S01E01.2160p.AMZN.WEB-DL.H.265-GRP"
	r := core.Release{
		ID:                 "stremio-japan",
		Name:               name,
		Info:               releaseparse.Parse(name),
		Protocol:           core.ProtocolHTTP,
		StreamOnDemand:     true,
		StreamURL:          "https://example.invalid/japan.mkv",
		StremioEpisodeIMDb: "tt10622058",
	}
	caps := appleTVCaps()
	profile := SelectProfileForMedia(cfg.Quality, caps, nil, titleMedia(title))
	req := core.ResolveRequest{Title: title, Client: caps}
	got, _, err := svc.rankCandidates(t.Context(), req, searchRequestFor(title), profile, []core.Release{r}, nil, "")
	if err != nil || len(got) != 1 {
		t.Fatalf("expected on-demand standalone-season release admitted, got=%d err=%v", len(got), err)
	}
	if got[0].rel.Target == nil || len(got[0].rel.Target.ShowTitles) == 0 {
		t.Fatalf("expected Target.ShowTitles to carry admitted season title, target=%+v", got[0].rel.Target)
	}
	if !svc.RememberedReleaseAllowed(t.Context(), title, got[0].rel) {
		t.Fatal("remembered standalone-season release rejected under namesake check")
	}
}

// Hunter x Hunter (1999) and Hunter x Hunter (2011) share a name and their
// episode numbers; the episode titles, written with "×" in the catalogue and
// ".x." in release names, are what tell them apart.
func TestNamesakeEpisodeTitleWithCrossSeparator(t *testing.T) {
	id := localIdentity{core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{
		"Hunter x Hunter": {{Year: 2011, EpisodeTitle: "A × Brutal × Battlefield", Language: "ja"}},
	}}}
	title := &core.Title{
		Type: core.TypeEpisode, ShowTitle: "Hunter x Hunter", ShowYear: 1999,
		Title: "Spider × Yorknew × Assemble", Season: 1, Episode: 51,
	}
	sreq := searchRequestFor(title)
	other := parsedRel("2011", "Hunter.X.Hunter.S01E51.A.x.Brutal.x.Battlefield.AAC2.0.1080p.Bluray.x265-SiQ", 1200)
	if reason := id.reject(other, title, sreq); reason != "release names another show's episode" {
		t.Fatalf("2011 episode accepted for the 1999 show: %q", reason)
	}
	own := parsedRel("1999", "Hunter.X.Hunter.S01E51.Spider.x.Yorknew.x.Assemble.1080p.BluRay.x264-GRP", 1200)
	if reason := id.reject(own, title, sreq); reason != "" {
		t.Fatalf("1999 episode rejected: %q", reason)
	}
}

// Ranking passes the rejection it already computed to evidenceAfterCheck.
// A rejected release gives no evidence, even with a matching series year.
func TestRejectedReleaseGivesNoIdentityEvidence(t *testing.T) {
	id := localIdentity{core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{
		"Hunter x Hunter": {{Year: 2011, EpisodeTitle: "A × Brutal × Battlefield", Language: "ja"}},
	}}}
	title := &core.Title{
		Type: core.TypeEpisode, ShowTitle: "Hunter x Hunter", ShowYear: 1999,
		Title: "Spider × Yorknew × Assemble", Season: 1, Episode: 51,
	}
	sreq := searchRequestFor(title)
	own := parsedRel("own", "Hunter.X.Hunter.1999.S01E51.1080p.BluRay.x264-GRP", 1200)
	if reason, ev := id.reject(own, title, sreq), id.evidence(own, title, sreq); reason != "" || ev == "" {
		t.Fatalf("own episode: rejected %q, evidence %q", reason, ev)
	}
	other := parsedRel("other", "Hunter.X.Hunter.1999.S01E51.A.x.Brutal.x.Battlefield.1080p.BluRay.x264-GRP", 1200)
	reason := id.reject(other, title, sreq)
	if reason == "" {
		t.Fatal("release naming another show's episode was not rejected")
	}
	if ev := id.evidence(other, title, sreq); ev != "" {
		t.Fatalf("rejected release gave evidence %q", ev)
	}
	if ev := id.evidenceAfterCheck(other, title, sreq, reason); ev != "" {
		t.Fatalf("rejected release gave evidence %q", ev)
	}
}
