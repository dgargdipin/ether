package newznab

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepSearchSharing(t *testing.T) {
	for _, site := range []struct {
		name, kind string
		hosted     bool
	}{
		{"Newznab", "", false}, {"Torznab", "", false}, {"Prowlarr", "", false}, {"Zilean", "zilean", false},
		{"Cardigann", "cardigann", false}, {"built-in", "cardigann", false}, {"Stremio", "stremio", false}, {"hosted", "addon", true}, {"plugin", "addon", false},
	} {
		t.Run(site.name+"/persistent", func(t *testing.T) {
			cfg := testConfig("https://index.invalid")
			cfg.Kind, cfg.Definition = site.kind, site.name
			var b Backend = funcBackend{}
			if site.hosted {
				b = purposeAwareBackend{funcBackend{}}
			}
			c := New(cfg, store.OpenTest(t), Options{Backend: func(config.Indexer) (Backend, error) { return b, nil }})
			ctx := t.Context()
			keep := core.WithKeptBackground(ctx)
			positive := []core.Release{{ID: "result", Name: "Example"}}
			c.cachePut(keep, "answer", positive)
			c.cachePut(core.WithExplicitPlay(ctx), "play", positive)
			c.cachePut(core.WithExplicitPlay(ctx), "play-empty", nil)
			c.cachePut(keep, "empty", nil)
			gap, _ := core.WithSearchCoverage(keep)
			core.NoteSearchIncomplete(gap)
			c.cachePut(gap, "partial", positive)
			cancelled, cancel := context.WithCancel(keep)
			cancel()
			c.cachePut(cancelled, "cancelled", positive)
			c.cacheWriter.close()
			if _, ok := c.cacheGet(keep, "play-empty"); ok {
				t.Error("Keep accepted an empty playback answer")
			}
			if rows, ok := c.cacheGet(keep, "play"); !ok || len(rows) != 1 || rows[0].Name != "Example" {
				t.Error("Keep missed playback answer", rows, ok)
			}
			for _, key := range []string{"empty", "partial", "cancelled"} {
				if _, ok := c.cacheGet(core.WithExplicitPlay(ctx), key); ok {
					t.Errorf("%s shared with Play", key)
				}
			}
			if _, ok := c.cacheGet(core.WithExplicitPlay(ctx), "answer"); ok == site.hosted {
				t.Errorf("persistent answer visible to Play: %v", ok)
			}
		})
		for _, order := range []string{"Play-Play", "Keep-Play", "in-flight", "Play-Keep"} {
			t.Run(site.name+"/"+order, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					play, _ := playCtx(ctx)
					keep := core.WithKeptBackground(core.WithIndexerPurpose(ctx, core.IndexerPurposeKeep))
					cfg := testConfig("https://index.invalid")
					cfg.Kind = site.kind
					cfg.Definition = site.name
					if site.name == "Torznab" || site.name == "Zilean" {
						cfg.Protocol = "torrent"
					}
					var calls atomic.Int32
					gate := make(chan struct{})
					hit := func() {
						if calls.Add(1) == 1 && order == "in-flight" {
							<-gate
						}
					}
					backend := funcBackend{search: func(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
						if err := reserve(ctx, "search"); err != nil {
							return nil, err
						}
						hit()
						return nil, nil
					}}
					opts := Options{Backend: func(config.Indexer) (Backend, error) {
						if site.hosted {
							return purposeAwareBackend{backend}, nil
						}
						return backend, nil
					}, UnguardedTransportForTests: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						body := "<rss><channel/></rss>"
						if r.URL.Query().Get("t") == "caps" {
							body = `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`
						} else {
							hit()
						}
						return &http.Response{Request: r, Header: http.Header{}, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
					})}
					if site.name == "Prowlarr" {
						opts.ProwlarrURL = cfg.URL
					}
					c := New(cfg, nil, opts)
					req := core.SearchRequest{Type: core.TypeMovie, Title: "Signal", Year: 2020}
					run := func(ctx context.Context) {
						if _, err := c.Search(ctx, req); err != nil {
							t.Error(err)
						}
					}
					if order == "in-flight" {
						go run(keep)
						synctest.Wait()
						if calls.Load() == 0 {
							t.Error("no Keep departure")
						}
						done := false
						go func() { run(play); done = true }()
						synctest.Wait()
						if !done {
							t.Error("Play waited on Keep")
						}
						close(gate)
						synctest.Wait()
					} else {
						first, second := play, play
						if order == "Keep-Play" {
							first = keep
						}
						if order == "Play-Keep" {
							second = keep
						}
						run(first)
						before := calls.Load()
						if before == 0 {
							t.Fatal("no search")
						}
						run(second)
						wantReuse := order == "Play-Play"
						if (before == calls.Load()) != wantReuse {
							t.Errorf("reuse = %t, want %t", before == calls.Load(), wantReuse)
						}
					}

				})
			})
		}
	}
}
