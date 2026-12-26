package resolver

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A remembered release is judged on the verdicts of the lane that asks.
// Keep's own answer decides it; Play's answer never does.
func TestKeepRememberedVerdicts(t *testing.T) {
	for _, input := range []string{"series year", "title IDs"} {
		for _, tc := range []struct {
			name             string
			keepOK, playOK   bool
			playFirst, check bool // check under Keep, else Play
			want             bool
		}{
			{"Keep accepts, Play never asked", true, false, false, true, true},
			{"Keep rejects, Play accepted", false, true, true, true, false},
			{"Play control", false, true, true, false, true},
		} {
			t.Run(input+"/"+tc.name, func(t *testing.T) {
				verdict := func(ctx context.Context) bool {
					if core.KeepWork(ctx) {
						return tc.keepOK
					}
					return tc.playOK
				}
				var title *core.Title
				var r core.Release
				opts := Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }}
				switch input {
				case "series year":
					title = &core.Title{Key: core.EpisodeKey(123, 2, 2), ShowKey: core.ShowKey(123), Type: core.TypeEpisode, Title: "Stone and Sky", ShowTitle: "Space Pilot", ShowYear: 2005, ShowIDs: core.IDs{TMDB: 123}, Season: 2, Episode: 2, Runtime: 45 * time.Minute}
					r = withParsed(rel("w", "Space.Pilot.2006.S02E02.1080p.WEB.H264-GRP", 1500))
					opts.SeriesYearConflict = func(ctx context.Context, _ core.RatingKey, _ string, _ int) (bool, error) {
						return !verdict(ctx), nil
					}
				case "title IDs":
					title = iLiveAloneE674Title()
					r = parsedEpisodeRel("alt", "I.Live.Alone.E674.241115.1080p.WEB-DL-NEXT", 1800)
					r.TitleIDs = core.IDs{TVDB: 998877}
					opts.VerifyTitleIDs = func(ctx context.Context, _ core.MediaType, _, _ core.IDs) (TitleIDVerdict, error) {
						if verdict(ctx) {
							return TitleIDVerified, nil
						}
						return TitleIDConflict, nil
					}
				}
				svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), opts)
				defer svc.Close()
				play := core.WithExplicitPlay(t.Context())
				if tc.playFirst {
					req := searchRequestFor(title)
					svc.prepareSeriesYears(play, title, req, []core.Release{r})
					svc.prepareTitleIDVerifications(play, title, req, "", []core.Release{r})
				}
				ctx := play
				if tc.check {
					ctx = core.WithKeptBackground(t.Context())
				}
				if got := svc.RememberedReleaseAllowed(ctx, title, r); got != tc.want {
					t.Fatalf("allowed = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

// A title-mismatch release whose differing series year Keep has accepted is
// an identity-only mismatch for Keep, as it is for Play with Play's answer.
func TestKeepReleaseTitleSeriesYear(t *testing.T) {
	for _, lane := range []string{"Keep", "Play"} {
		t.Run(lane, func(t *testing.T) {
			var lookups atomic.Int32
			cfg := testCfg()
			s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{
				SeriesYearConflict: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil },
				SeriesNamesake:     func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil },
				ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) {
					lookups.Add(1)
					return core.IDs{TMDB: 456}, nil
				},
			})
			defer s.Close()
			title := metadataEpisode()
			title.ShowKey = core.ShowKey(456)
			sreq := searchRequestFor(title)
			alias := withParsed(rel("alias", "Los Simpsons 1995 S07E03 1080p WEB-DL H264 AAC", 1500))
			if alias.Info.Year != 1995 {
				t.Fatal("fixture year", alias.Info.Year)
			}
			ctx := core.WithExplicitPlay(t.Context())
			if lane == "Keep" {
				ctx = core.WithKeptBackground(t.Context())
			}
			req := core.ResolveRequest{Title: title, Client: webCaps()}
			cands, _, err := s.rankCandidates(ctx, req, sreq, SelectProfile(cfg.Quality, webCaps(), nil), []core.Release{alias}, nil, "")
			if err != nil || len(cands) != 1 || lookups.Load() != 1 {
				t.Fatalf("candidates %d, lookups %d, err %v", len(cands), lookups.Load(), err)
			}
		})
	}
}
