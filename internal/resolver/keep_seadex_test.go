package resolver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepSeaDex(t *testing.T) {
	for _, mode := range []string{"blocked", "full queue", "failure", "unopened", "stale", "empty", "unmapped", "partial", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const best = `{"items":[{"alID":1,"trs":["best"],"expand":{"trs":[{"id":"best","releaseGroup":"JySzE","isBest":true}]}}]}`
				release := make(chan struct{})
				var keepHits, playHits atomic.Int64
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					status, body := 200, best
					if r.URL.Path == "/map" {
						body = `[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}}]`
					} else if core.KeepWork(r.Context()) {
						keepHits.Add(1)
						switch mode {
						case "blocked", "full queue":
							<-release
						case "failure":
							status = 503
						case "empty":
							body = `{"items":[]}`
						case "partial":
							body = `{"totalPages":2,"items":[]}`
						case "invalid":
							body = `{}`
						}
					} else {
						playHits.Add(1)
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				mapping := animemap.New(animemap.Options{URL: "https://example.invalid/map", Client: client})
				title := testAnimeEpisode()
				if mode == "unmapped" {
					title.ShowIDs.TMDB = 123
				}
				other := makeAnimeRelease("other", "[Other] Cowboy Bebop - S01E01 [1080p BluRay x264].mkv", strings.Repeat("1", 40), 1800<<20)
				chosen := makeAnimeRelease("best", "[JySzE] Cowboy Bebop - S01E01 [1080p BluRay x264].mkv", strings.Repeat("2", 40), 1200<<20)
				s := New(&fakeIndexer{releases: []core.Release{other, chosen}}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: mapping, SeaDexClient: client, SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
				defer s.Close()
				keep := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
				play := core.WithExplicitPlay(t.Context())
				search := func() ([]core.Release, error) { return s.SearchForKeep(keep, title, "1080p") }
				resolve := func() string {
					got, err := s.Resolve(play, core.ResolveRequest{Title: title, Client: core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}})
					if err != nil {
						t.Error(err)
						return ""
					}
					return got.Release.ID
				}
				if mode == "stale" {
					resolve()
					synctest.Wait()
					time.Sleep(25 * time.Hour)
					rows, err := search()
					if len(rows) != 0 || !errors.Is(err, core.ErrSourceUnavailable) {
						t.Fatal("unconfirmed Play result", idsForKeep(rows), err)
					}
					synctest.Wait()
					before := keepHits.Load()
					rows, err = search()
					synctest.Wait()
					if err != nil || len(rows) == 0 || rows[0].ID != "best" || before == 0 || keepHits.Load() != before || rankAnime(t, s, title) != "best" {
						t.Fatal("confirmed retry", idsForKeep(rows), err)
					}
					return
				}
				if rows, err := search(); len(rows) > 0 || !errors.Is(err, core.ErrSourceUnavailable) {
					t.Fatal("cold result", err)
				}
				synctest.Wait()
				if mode != "unmapped" && keepHits.Load() == 0 {
					t.Fatal("Keep did not fetch")
				}
				switch mode {
				case "blocked", "full queue":
					if mode == "full queue" {
						for i := range maxSeaDexQueue + 1 {
							req := searchRequestFor(title)
							req.IDs.TMDB = int64(1000 + i)
							s.seaDexForRank(keep, req, false)
						}
						if len(s.seaDexKeep.queue) != maxSeaDexQueue {
							t.Error("Keep queue not saturated")
						}
					}
					finished := false
					go func() { finished = resolve() != "" }()
					synctest.Wait()
					if !finished || playHits.Load() == 0 {
						t.Error("Play waited or lost its enqueue")
					}
					close(release)
					synctest.Wait()
				case "failure", "partial", "invalid":
					before := keepHits.Load()
					rows, err := search()
					synctest.Wait()
					if len(rows) > 0 || !errors.Is(err, core.ErrSourceUnavailable) || keepHits.Load() != before {
						t.Error("failure published or repeated", err)
					}
					resolve()
					synctest.Wait()
					if playHits.Load() == 0 {
						t.Error("Play inherited Keep backoff")
					}
				default:
					// The cold lookup checked the map itself, so an unmapped
					// title is confirmed on the first pass.
					rows, err := search()
					if err != nil || len(rows) == 0 || mode == "unopened" && rows[0].ID != "best" || mode == "unmapped" && keepHits.Load() != 0 {
						t.Fatal(mode, idsForKeep(rows), err)
					}
				}
			})
		})
	}
}
