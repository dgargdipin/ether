package resolver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A saved version plays with Auto's other copies behind it, so a file that
// dies mid-film is replaced without another search.
func TestSavedVersionHasBackups(t *testing.T) {
	saved := rel("saved", "The.Signal.1999.1080p.WEB-DL.x264-BBB", 6000)
	pool := []core.Release{rel("best", "The.Signal.1999.1080p.BluRay.x264-AAA", 9000), saved, rel("other", "The.Signal.1999.1080p.WEB-DL.x264-CCC", 5000)}
	for _, tc := range []struct {
		name, threeD string
		searched     bool // an earlier request already searched
	}{
		{"checked before a known search", core.ThreeDOff, true},
		{"checked before any search", core.ThreeDOff, false},
		{"checked after ranking", core.ThreeDPrefer, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testCfg()
				for i := range cfg.Quality.Profiles {
					cfg.Quality.Profiles[i].ThreeDMode = tc.threeD
				}
				ix := &fakeIndexer{releases: pool, delay: 2 * time.Second}
				svc := New(ix, fakeHealth{}, nil, cfg, Options{})
				defer svc.Close()
				title := matrixTitle()
				ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
				if tc.searched {
					if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()}); err != nil {
						t.Fatal(err)
					}
				}
				pick := svc.normalizeSearchResults(searchRequestFor(title), []core.Release{saved})[0]
				if err := svc.RecordViewerChoice(t.Context(), 7, title, pick.ID, pick, nil); err != nil {
					t.Fatal(err)
				}
				req := core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{ID: 7}}
				start := time.Now()
				res, err := svc.Resolve(ctx, req)
				if err != nil || res.Release.ID != "saved" {
					t.Fatalf("res=%+v err=%v, want the saved version", res, err)
				}
				if tc.searched && len(res.Alternates) != 2 {
					t.Fatalf("backups = %v, want the two other copies", res.Alternates)
				}
				if !tc.searched && time.Since(start) >= ix.delay {
					t.Fatalf("Play waited %v for a search", time.Since(start))
				}
				time.Sleep(time.Minute)
				searches := ix.searches.Load()
				// The saved file dies. Playback asks for another copy.
				req.Exclude = []string{"saved"}
				next, err := svc.Resolve(ctx, req)
				if err != nil || next.Release.ID == "saved" {
					t.Fatalf("next=%+v err=%v, want another copy", next, err)
				}
				if got := ix.searches.Load() - searches; got != 0 {
					t.Fatalf("switching over made %d searches", got)
				}
			})
		})
	}
}

func TestSavedSeriesVersionHasBackupsAndStrictPinDoesNot(t *testing.T) {
	first, second := testEpisodeTitle(95396, 1, 1), testEpisodeTitle(95396, 1, 2)
	pool := []core.Release{rel("top", "Severance.S01E02.1080p.BluRay.x264-AAA", 4000), rel("saved", "Severance.S01E02.720p.WEB-DL.x264-BBB", 1000)}
	ix := &fakeIndexer{releases: pool}
	svc := New(ix, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	pick := svc.normalizeSearchResults(searchRequestFor(first), []core.Release{rel("e1", "Severance.S01E01.720p.WEB-DL.x264-BBB", 1000)})[0]
	if err := svc.RecordViewerChoice(t.Context(), 7, first, pick.ID, pick, nil); err != nil {
		t.Fatal(err)
	}
	ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
	req := core.ResolveRequest{Title: second, Client: webCaps(), User: &core.User{ID: 7}}
	res, err := svc.Resolve(ctx, req)
	if err != nil || res.Release.ID != "saved" || len(res.Alternates) != 1 || res.Alternates[0].ID != "top" {
		t.Fatalf("res=%+v err=%v, want the saved version backed by top", res, err)
	}
	strict := svc.normalizeSearchResults(searchRequestFor(second), pool[:1])[0]
	if _, err := svc.Pin(t.Context(), second.Key, "", strict, ""); err != nil {
		t.Fatal(err)
	}
	if res, err = svc.Resolve(ctx, req); err != nil || res.Release.ID != "top" || len(res.Alternates) != 0 {
		t.Fatalf("strict pin: res=%+v err=%v, want top with no backups", res, err)
	}
}

// Finding backups must not hold up Play, start needless searches or ignore
// the owner's source order.
func TestSavedVersionBackupsStayOutOfTheWay(t *testing.T) {
	saved := rel("saved", "The.Signal.1999.1080p.WEB-DL.x264-BBB", 6000)
	usenet := rel("usenet", "The.Signal.1999.720p.WEB-DL.x264-CCC", 2500)
	torrent := rel("torrent", "The.Signal.1999.1080p.BluRay.x264-AAA", 9000)
	torrent.Protocol, torrent.InfoHash = core.ProtocolTorrent, "0123456789abcdef0123456789abcdef01234567"
	doubt := torrent
	doubt.ID, doubt.GUID, doubt.TitleIDs = "doubt", "doubt", core.IDs{TMDB: 999, IMDB: "tt9999999"}
	setup := func(t *testing.T, cfg config.Config, ix core.Indexer, opts Options, known bool) (*Service, core.ResolveRequest) {
		svc := New(ix, fakeHealth{}, nil, cfg, opts)
		title := matrixTitle()
		if known {
			if _, _, err := svc.searchCached(t.Context(), svc.searchRequest(t.Context(), title), true); err != nil {
				t.Fatal(err)
			}
		}
		pick := svc.normalizeSearchResults(searchRequestFor(title), []core.Release{saved})[0]
		if err := svc.RecordViewerChoice(t.Context(), 7, title, pick.ID, pick, nil); err != nil {
			t.Fatal(err)
		}
		return svc, core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{ID: 7}}
	}
	play := func(ctx context.Context) context.Context {
		return core.WithExplicitPlay(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
	}
	t.Run("slow metadata lookups", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			slow := func(ctx context.Context) {
				select {
				case <-time.After(3 * time.Second):
				case <-ctx.Done():
				}
			}
			svc, req := setup(t, testCfg(), &fakeIndexer{releases: []core.Release{saved, usenet, doubt}}, Options{
				VerifyTitleIDs: func(ctx context.Context, _ core.MediaType, _, _ core.IDs) (TitleIDVerdict, error) {
					slow(ctx)
					var v TitleIDVerdict
					return v, nil
				},
			}, true)
			defer svc.Close()
			start := time.Now()
			res, err := svc.Resolve(play(t.Context()), req)
			if err != nil || res.Release.ID != "saved" || time.Since(start) > 0 {
				t.Fatalf("res=%+v err=%v after %v, want the saved version at once", res, err, time.Since(start))
			}
		})
	})
	t.Run("probe recheck", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ix := &fakeIndexer{releases: []core.Release{saved, usenet}}
			svc, req := setup(t, testCfg(), ix, Options{}, false)
			defer svc.Close()
			prepared := &core.Resolution{Title: req.Title.Key, Release: saved, NZB: []byte("nzb:saved")}
			res, err := svc.RecheckPlayProbeAuto(play(t.Context()), req, prepared)
			if err != nil || res.Release.ID != "saved" {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			time.Sleep(time.Minute)
			if n := ix.searches.Load(); n != 0 {
				t.Fatalf("the recheck made %d searches", n)
			}
		})
	})
	t.Run("backups the last request prepared", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ix := &fakeIndexer{releases: []core.Release{saved, usenet}}
			svc, req := setup(t, testCfg(), ix, Options{}, false) // the search results expired
			defer svc.Close()
			prepared := &core.Resolution{Title: req.Title.Key, Release: saved, NZB: []byte("nzb:saved"), Alternates: []core.Release{usenet}}
			res, err := svc.RecheckPreparedAuto(play(t.Context()), req, prepared)
			if err != nil || res.Release.ID != "saved" || len(res.Alternates) != 1 || res.Alternates[0].ID != "usenet" {
				t.Fatalf("res=%+v err=%v, want the prepared backup kept", res, err)
			}
			time.Sleep(time.Minute)
			if n := ix.searches.Load(); n != 0 {
				t.Fatalf("%d searches although a backup was known", n)
			}
		})
	})
	t.Run("only the saved copy known", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ix := &partialIndexer{fakeIndexer: &fakeIndexer{releases: []core.Release{saved}}}
			svc, req := setup(t, testCfg(), ix, Options{}, true)
			defer svc.Close()
			before := ix.live.Load()
			if res, err := svc.Resolve(play(t.Context()), req); err != nil || res.Release.ID != "saved" {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			time.Sleep(time.Minute)
			if n := ix.live.Load() - before; n != 1 {
				t.Fatalf("%d background searches for a missing backup, want 1", n)
			}
		})
	})
	t.Run("Usenet first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.SourcePreference = PreferUsenet
			svc, req := setup(t, cfg, &fakeIndexer{releases: []core.Release{saved, torrent, usenet}}, Options{}, true)
			defer svc.Close()
			res, err := svc.Resolve(play(t.Context()), req)
			if err != nil || res.Release.ID != "saved" || len(res.Alternates) != 2 || res.Alternates[0].ID != "usenet" {
				t.Fatalf("res=%+v err=%v, want Usenet ahead of the torrent", res, err)
			}
		})
	})
}
