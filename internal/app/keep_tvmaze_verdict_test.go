package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestKeepTVmazeVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		official bool
	}{
		{"unknown", 404, false},
		{"different show", 200, false},
		{"different show with fallback", 200, true},
		{"skipped fallback", 404, true},
		{"outage", 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tv/93392":
					fmt.Fprint(w, `{"id":93392,"external_ids":{"imdb_id":"tt7826108","tvdb_id":473968}}`)
				case "/find/335985":
					fmt.Fprint(w, `{}`)
				case "/lookup/shows":
					if hits.Add(1) > 1 {
						fmt.Fprint(w, raisingDionTVmaze)
						return
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, `{"externals":{"thetvdb":335985,"imdb":"tt0000001"}}`)
				default:
					t.Errorf("unexpected lookup %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			official := &officialTVDBFixture{configured: tc.official}
			a := &App{tmdb: tmdb.New("test-key", quietLog(), tmdb.WithBaseURL(srv.URL)), metadataSources: core.NewMetadataSources(official)}
			defer a.tmdb.Close()
			verify := func(ctx context.Context, want resolver.TitleIDVerdict, gap bool) {
				t.Helper()
				got, err := a.verifyTitleIDsWithTVmaze(ctx, core.TypeShow, core.IDs{TVDB: 335985}, core.IDs{TVDB: 473968, TMDB: 93392, IMDB: "tt7826108"}, srv.URL)
				if got != want || (err != nil) != gap {
					t.Errorf("got %v, %v, want %v gap=%v", got, err, want, gap)
				}
			}
			keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
			gap := tc.status == 503 || tc.status == 404 && tc.official
			verify(keep, resolver.TitleIDConflict, gap)
			want := resolver.TitleIDConflict
			if gap {
				want = resolver.TitleIDVerified
			}
			verify(keep, want, false)
			before := hits.Load()
			verify(keep, want, false)
			if hits.Load() != before || official.lookups != 0 {
				t.Error("repeated a completed lookup or called the official source")
			}
			verify(play, resolver.TitleIDVerified, false)
			if hits.Load() == before {
				t.Error("Play used Keep verdict")
			}
		})
	}
}

func TestKeepTVmazeAfterPlayFailure(t *testing.T) {
	var v tvmazeVerification
	key := tvmazeKey{tvdb: 335985, imdb: "tt7826108"}
	v.store(key, tvmazeVerdict{err: context.DeadlineExceeded, expires: time.Now().Add(tvmazeUnverifiedTTL)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, raisingDionTVmaze) }))
	defer srv.Close()
	if err := v.verify(core.WithKeptBackground(t.Context()), srv.URL, key.tvdb, 93392, key.imdb, nil); err != nil {
		t.Fatal(err)
	}
}
