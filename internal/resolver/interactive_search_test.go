package resolver

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

func TestInteractiveEpisodeSearchRecoversRememberedMiss(t *testing.T) {
	const show = "Surgeons: A Matter of Life or Death"
	const release = "Surgeons.A.Matter.of.Life.or.Death.S04E03.1080p.WEB.H264-TEST"
	for _, action := range []string{"play", "detail", "console"} {
		t.Run(action, func(t *testing.T) {
			var published atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch {
				case q.Get("t") == "caps":
					fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,season,ep"/></searching><categories><category id="5000" name="TV"/></categories></caps>`)
				case q.Get("t") == "get":
					fmt.Fprint(w, `<nzb><file poster="test" date="1" subject="test.mkv"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="10" number="1">test@example.test</segment></segments></file></nzb>`)
				default:
					fmt.Fprint(w, `<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`)
					idQuery := action == "detail" && q.Get("tvdbid") == "437453" && q.Get("season") == "4" && q.Get("ep") == "3"
					textQuery := q.Get("t") == "search" && q.Get("q") == "Surgeons A Matter of Life or Death S04E03"
					if published.Load() && (idQuery || textQuery) {
						fmt.Fprintf(w, `<item><title>%s</title><guid>episode-3</guid><link>http://%s/api?t=get&amp;id=episode-3</link><newznab:attr name="size" value="2500000000"/><newznab:attr name="category" value="5000"/></item>`, release, r.Host)
					}
					fmt.Fprint(w, `</channel></rss>`)
				}
			}))
			defer server.Close()

			clock := &fakeClock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
			indexers := newznab.NewManager(nil, []config.Indexer{{
				ID: "fixture", Name: "fixture", URL: server.URL, Enabled: true,
			}}, newznab.Options{HTTPClient: server.Client(), Now: clock.now})
			defer indexers.Close()
			cfg := testCfg()
			cfg.Debrid.CachedOnly = true
			svc := New(indexers, fakeHealth{}, nil, cfg, Options{Now: clock.now})
			defer svc.Close()

			ctx := t.Context()
			title := &core.Title{
				Key: core.EpisodeKey(231082, 4, 3), Type: core.TypeEpisode, Title: "Episode 3",
				ShowTitle: show, ShowYear: 2023, ShowIDs: core.IDs{TMDB: 231082, TVDB: 437453, IMDB: "tt29603356"},
				Season: 4, Episode: 3, Runtime: 90 * time.Minute,
				EpisodeAirDate: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
			}
			req := core.ResolveRequest{Title: title, Client: webCaps()}
			if _, err := svc.Resolve(ctx, req); !errors.Is(err, core.ErrNotAvailable) {
				t.Fatalf("initial resolve = %v, want unavailable", err)
			}
			if known, available := svc.Available(ctx, title.Key); !known || available {
				t.Fatal("initial miss was not remembered")
			}

			published.Store(true)
			switch action {
			case "play":
				res, err := svc.Resolve(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), req)
				if err != nil || res.Release.Name != release {
					t.Fatalf("Play did not resolve the newly indexed release: %v", err)
				}
			case "detail":
				if done := svc.RefillSearchCache(title); done != nil {
					waitRefill(t, done)
				}
				candidates, _ := svc.peekSearchCacheFor(searchRequestFor(title))
				if len(candidates) != 0 {
					t.Fatal("browsing spent a search on a newly indexed release")
				}
			case "console":
				res, err := svc.SearchReleases(core.WithIndexerPurpose(ctx, core.IndexerPurposeConsole), title, SearchOptions{})
				if err != nil || res.Winner == "" {
					t.Fatalf("console search did not find a matching release: %v", err)
				}
			}
		})
	}
}
