package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestReadAnimeEpisodeHalfMarker(t *testing.T) {
	names := map[string]bool{}
	for _, name := range []string{
		"Made in Abyss",
		"Re:ZERO -Starting Life in Another World-",
		"Re Zero Starting Life in Another World",
		"Mushoku Tensei",
		"Mushoku Tensei Jobless Reincarnation",
	} {
		names[animeTitleKey(name)] = true
	}
	known := func(title string) bool { return names[animeTitleKey(title)] }
	for _, tc := range []struct {
		name         string
		found, extra bool
	}{
		// Dotted scene names carry technical tokens after the episode. The
		// reader leaves them to the shared parser; they are not extras.
		{"Made.in.Abyss.S01E01.1080p.BluRay.Opus2.0.x265-Flugel", false, false},
		{"Re.Zero.Starting.Life.in.Another.World.S01E01.1080p.BluRay.Opus2.0.x264-Flugel", false, false},
		{"Re.ZERO.-Starting.Life.in.Another.World-.S01E01v2.2016.1080p.Bluray.Hybrid-REMUX.AVC.LPCM.2.0.Dual.Audio.-ZR", false, false},
		{"Mushoku.Tensei.Jobless.Reincarnation.S01E01.1080p.Blu-Ray.10-Bit.Dual-Audio.TrueHD.x265-iAHD", false, false},
		{"Made.in.Abyss.S01E01.1080p.BluRay.x264-GRP", false, false},
		{"Made.in.Abyss.S01E01.720p.WEB-DL.AAC2.0.H.264-GRP", false, false},
		{"Made.in.Abyss.S01E01v2.1080p.BluRay-GRP", false, false},
		{"Made.in.Abyss.S01E01.2160p.WEB-DL-GRP", false, false},
		{"Made.in.Abyss.S01E01.4K.WEB-DL-GRP", false, false},
		{"Made.in.Abyss.S01E01.10bit.1080p-GRP", false, false},
		{"Mushoku.Tensei.S02E01.1080p.WEB-DL-GRP", false, false},
		{"Made.in.Abyss.S01E01.REPACK.1080p.BluRay.x264-GRP", false, false},
		{"Made in Abyss S01E01 1080p BluRay x264-GRP", true, false},
		{"[GRP] Made in Abyss - 01 (1080p)", true, false},
		{"[GRP] Made in Abyss - 01.mkv", true, false},
		// Halves and fractions stay extras.
		{"[GRP] Made in Abyss - 01.5 [1080p]", false, true},
		{"[GRP] Made in Abyss - 01,5 [1080p]", false, true},
		{"[GRP] Made in Abyss - 01.5", false, true},
		{"[GRP] Made in Abyss - 01.5v2 [1080p]", false, true},
		{"[GRP] Made in Abyss - 01.5.mkv", false, true},
		{"[GRP] Made in Abyss - 01½ [1080p]", false, true},
		{"[GRP] Made in Abyss - 01.2 [1080p]", false, true},
		{"Made.in.Abyss.S01E01.5.1080p.BluRay-GRP", false, true},
		{"Made.in.Abyss.S01E01.5-GRP", false, true},
		{"Made.in.Abyss.S01E01.75.1080p-GRP", false, true},
		{"Made.in.Abyss.S01E01.75", false, true},
		{"Made.in.Abyss.S01E01.5of12.1080p-GRP", false, true},
		// A dotted multi-episode form stays rejected too.
		{"Made.in.Abyss.S01E01.02", false, true},
		{"Made.in.Abyss.S01E01.02.1080p-GRP", false, true},
	} {
		_, found, extra := readAnimeEpisode(tc.name, known)
		if found != tc.found || extra != tc.extra {
			t.Errorf("readAnimeEpisode(%q) found, extra = %v, %v; want %v, %v", tc.name, found, extra, tc.found, tc.extra)
		}
	}
}

type abyssEntries struct{}

func (abyssEntries) Lookup(context.Context, core.SearchRequest, string) (int64, int, bool, error) {
	return 0, 0, false, nil
}
func (abyssEntries) LookupCached(core.SearchRequest, string) (int64, int, bool) { return 0, 0, false }
func (abyssEntries) EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64) {
	return []animemap.Entry{{
		Names: []string{"Made in Abyss", "メイドインアビス"}, EpisodeCount: 13, IDs: map[string]int64{"anilist": 97986},
		Kind: "TV", Season: 1, TVDBSeason: 1, Fribb: true,
	}}, 1
}

func TestMappedAnimeDottedEpisodeIdentity(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: abyssEntries{}})
	t.Cleanup(func() { _ = s.Close() })
	title := &core.Title{
		Key: core.EpisodeKey(72636, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(72636),
		ShowTitle: "Made in Abyss", ShowYear: 2017, ShowIDs: core.IDs{TMDB: 72636},
		Title: "The City of the Great Pit", Season: 1, Episode: 1, AbsoluteEpisode: 1, Language: "ja",
		Genres: []string{"Animation"}, Keywords: []string{"anime"}, Runtime: 24 * time.Minute,
	}
	ctx := context.Background()
	req := s.searchRequest(ctx, title)
	if req.AnimeNames() == nil {
		t.Fatal("request has no anime entry names")
	}
	for _, tc := range []struct {
		name   string
		accept bool
	}{
		{"Made.in.Abyss.S01E01.1080p.BluRay.x264-GRP", true},
		{"Made.in.Abyss.S01E01v2.2017.1080p.BluRay-GRP", true},
		{"[GRP] Made in Abyss - 01 [1080p]", true},
		{"[GRP] Made in Abyss - 01.5 [1080p]", false},
		{"Made.in.Abyss.S01E01.5.1080p.BluRay-GRP", false},
		{"Made.in.Abyss.S01E01.75.1080p.BluRay-GRP", false},
	} {
		rel := core.Release{Name: tc.name, Info: releaseparse.Parse(tc.name)}
		anime := identifyAnimeRelease(ctx, rel, req)
		rel.Info = anime.info
		rel = anime.targetRelease(rel, req)
		why := checkIdentityMetadata(rel, title, req, "en-US", nil, false, nil, &anime)
		if (why == "") != tc.accept {
			t.Errorf("%q: reason %q, want accept %v", tc.name, why, tc.accept)
		}
	}
}
