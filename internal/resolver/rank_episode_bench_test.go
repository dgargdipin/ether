package resolver

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// episodeRankNames builds n distinct release names a search for one episode
// returns: scene and spaced indexer names, neighbouring episodes, season
// packs, namesakes, foreign-language tags, hardsubs and stray soundtracks.
// suffix, when set, makes every name new (a fresh search).
func episodeRankNames(n int, suffix string) []string {
	shows := []string{"Night.Harbor", "Night Harbor", "Night.Harbor.2021", "Night Harbor (2021)", "Night.Harbor.US", "Night_Harbor"}
	episodes := []string{"S02E05", "S02E05.The.Lighthouse", "S02E04", "S02E06", "S02", "Season 2 Complete", "S01E05", "2x05", "S02E05E06", "S02E05 - The Lighthouse"}
	qualities := []string{
		"1080p.WEB.h264", "2160p.WEB.H265", "720p.HDTV.x264", "1080p.AMZN.WEB-DL.DDP5.1.H.264", "1080p.BluRay.x264",
		"MULTi.1080p.WEB.H264", "German.DL.1080p.WEB.x264", "VOSTFR.1080p.WEB.x264", "iTA.ENG.1080p.WEB-DL.DD5.1",
		"HC.720p.HDRip.XviD", "2160p.NF.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265", "1080p WEB-DL DDP5.1 H 264", "480p.x264",
	}
	groups := []string{"NTb", "FLUX", "GRP", "SuccessfulCrab", "EDITH", "playWEB", "MiNX", "RARBG"}
	extras := []string{
		"Night Harbor Season 2 OST 2023 FLAC",
		"Night Harbor - Temporada 2 [HDTV 720p][Cap.205][AC3 5.1 Castellano]",
		"Night.Harbor.S02E05.RUS.1080p.WEB-DL",
		"[SubsPlease] Night Harbor - 05 (1080p) [ABCD1234].mkv",
		"www.Torrenting.com - Night.Harbor.S02E05.1080p.WEB.h264-ETHEL",
		"Night Harbor S02E05 1080p WEB H264-GRP [eztv]",
	}
	names := make([]string, 0, n)
	seen := map[string]bool{}
	add := func(s string) {
		if len(names) < n && !seen[s] {
			seen[s] = true
			names = append(names, s)
		}
	}
	for _, e := range extras {
		add(e + suffix)
	}
	for i := 0; len(names) < n; i++ {
		show := shows[i%len(shows)]
		ep := episodes[(i/len(shows))%len(episodes)]
		q := qualities[(i*7)%len(qualities)]
		g := groups[(i/3)%len(groups)]
		sep := "."
		if show == "Night Harbor" || show == "Night Harbor (2021)" {
			sep = " "
		}
		name := show + sep + ep + sep + q + "-" + g + suffix
		if i >= len(shows)*len(episodes)*len(qualities) {
			name += strconv.Itoa(i)
		}
		add(name)
	}
	return names
}

// episodeRankSearches numbers fresh searches across benchmark runs.
var episodeRankSearches atomic.Uint64

func episodeRankSetup(b *testing.B) (*Service, core.ResolveRequest, core.SearchRequest, core.QualityProfile) {
	cfg := testCfg()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	b.Cleanup(func() { s.Close() })
	title := &core.Title{
		Key: core.EpisodeKey(9001, 2, 5), Type: core.TypeEpisode,
		ShowTitle: "Night Harbor", ShowYear: 2021, Title: "The Lighthouse",
		Season: 2, Episode: 5, Runtime: 45 * time.Minute,
	}
	caps := webCaps()
	return s, core.ResolveRequest{Title: title, Client: caps}, searchRequestFor(title), SelectProfile(cfg.Quality, caps, nil)
}

func episodeRankReleases(names []string) []core.Release {
	out := make([]core.Release, len(names))
	for i, name := range names {
		out[i] = rel("r"+strconv.Itoa(i), name, 2500)
		out[i].Info = releaseparse.Parse(name)
	}
	return out
}

// BenchmarkRankEpisode475Releases/cold parses a fresh search's names and
// ranks them once; /warm ranks the same results again, as every playback
// start and detail page does for a title whose search is cached.
func BenchmarkRankEpisode475Releases(b *testing.B) {
	const n = 475
	b.Run("cold", func(b *testing.B) {
		s, req, sreq, profile := episodeRankSetup(b)
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			names := episodeRankNames(n, "x"+strconv.FormatUint(episodeRankSearches.Add(1), 10))
			b.StartTimer()
			releases := episodeRankReleases(names)
			trace := Trace{}
			if _, _, err := s.rankCandidates(context.Background(), req, sreq, profile, releases, &trace, ""); err != nil || len(trace.Candidates) != n {
				b.Fatalf("traces=%d err=%v", len(trace.Candidates), err)
			}
		}
	})
	b.Run("warm", func(b *testing.B) {
		s, req, sreq, profile := episodeRankSetup(b)
		releases := episodeRankReleases(episodeRankNames(n, ""))
		trace := Trace{}
		if _, _, err := s.rankCandidates(context.Background(), req, sreq, profile, releases, &trace, ""); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			trace := Trace{}
			if _, _, err := s.rankCandidates(context.Background(), req, sreq, profile, releases, &trace, ""); err != nil || len(trace.Candidates) != n {
				b.Fatalf("traces=%d err=%v", len(trace.Candidates), err)
			}
		}
	})
}

// TestEpisodeRankNamesDistinct keeps the benchmark honest about its size.
func TestEpisodeRankNamesDistinct(t *testing.T) {
	names := episodeRankNames(475, "")
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			t.Fatalf("duplicate %q", name)
		}
		seen[name] = true
	}
	if len(names) != 475 {
		t.Fatal(fmt.Sprint(len(names)))
	}
}
