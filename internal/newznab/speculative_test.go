package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// On an indexer that reports no limits (assumed: the strictest private
// tier, 1,000 API requests and 1,000 grabs a day), work nobody is waiting
// on sends no title searches and takes at most 10% of grabs; playback is never refused by that share,
// a warm-up promoted to Play is playback, and an NZB once downloaded is
// read from disk instead of being grabbed again.
func TestUnattendedWorkKeepsToItsShare(t *testing.T) {
	var hits, grabs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nzb" {
			grabs.Add(1)
			w.Write([]byte(`<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="x"><segments><segment bytes="1" number="1">a@b</segment></segments></file></nzb>`))
			return
		}
		if r.URL.Query().Get("t") != "caps" {
			hits.Add(1)
		}
		w.Write([]byte(`<?xml version="1.0"?><rss><channel></channel></rss>`))
	}))
	defer srv.Close()
	m := NewManager(store.OpenTest(t), []config.Indexer{{ID: "ix", Name: "IX", URL: srv.URL, APIKey: "k", Enabled: true}}, Options{HTTPClient: srv.Client(), Vault: &testVault{}})
	warm := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	play := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	search := func(ctx context.Context, n int, prefix string) {
		for i := range n {
			_, _ = m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: fmt.Sprint(prefix, i), Year: 2020})
		}
	}
	release := func(i int) core.Release {
		return core.Release{ID: fmt.Sprint("r", i), Name: fmt.Sprint("r", i), Indexer: "IX", NZBURL: srv.URL + "/nzb"}
	}
	search(warm, 150, "w")
	if hits.Load() != 0 {
		t.Fatalf("unattended searches reached the indexer %d times, want zero", hits.Load())
	}
	search(play, 20, "p")
	promoted, promote := core.WithSpeculative(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	promote()
	search(promoted, 5, "q")
	if hits.Load() != 25 {
		t.Fatalf("playback and promoted warm-ups were refused: %d hits, want 25", hits.Load())
	}
	for i := range 130 {
		_, _ = m.FetchNZB(core.WithSpeculativeGrabs(warm), release(i))
	}
	if grabs.Load() != 100 {
		t.Fatalf("unattended grabs reached the indexer %d times, want 100", grabs.Load())
	}
	for i := range 130 {
		if _, err := m.FetchNZB(play, release(i)); err != nil {
			t.Fatalf("playback grab %d refused: %v", i, err)
		}
	}
	if grabs.Load() != 130 {
		t.Fatalf("indexer grabs %d, want 130: a downloaded NZB is read from disk", grabs.Load())
	}
}

// A rescue keeps the class of the search that asked for it: speculative
// work (warm-ups, detail discovery, availability) cannot spend past its
// share by triggering a rescue (it sends none at all), while Play's rescue
// is tagged rescue and is never refused by that share.
func TestRescueInheritsSpeculativeClass(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") != "caps" {
			hits.Add(1)
		}
		w.Write([]byte(`<?xml version="1.0"?><rss><channel></channel></rss>`))
	}))
	defer srv.Close()
	db := store.OpenTest(t)
	m := NewManager(db, []config.Indexer{{ID: "ix", Name: "IX", URL: srv.URL, APIKey: "k", Enabled: true, DailyLimit: 100}}, Options{HTTPClient: srv.Client()})
	warm := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	for i := range 20 {
		_, _ = m.Search(warm, core.SearchRequest{Type: core.TypeMovie, Title: fmt.Sprint("w", i), Year: 2020})
	}
	spent := hits.Load()
	if spent != 0 {
		t.Fatalf("warm-ups sent %d requests, want zero", spent)
	}
	rescue := core.SearchRequest{Type: core.TypeEpisode, Title: "Show", Season: 1, Episode: 2}
	for _, ctx := range []context.Context{
		warm,
		core.WithIndexerPurpose(context.Background(), core.IndexerPurposeDetail),
		core.WithIndexerPurpose(context.Background(), core.IndexerPurposeAvailability),
	} {
		if _, err := m.SearchRescue(ctx, rescue); err != nil && !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatal(err)
		}
	}
	if hits.Load() != spent {
		t.Fatalf("speculative rescues sent %d requests past the spent share", hits.Load()-spent)
	}
	play := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	if _, err := m.SearchRescue(play, rescue); err != nil {
		t.Fatal(err)
	}
	var rescued int
	if err := db.QueryRow(`SELECT COALESCE(SUM(hits),0) FROM newznab_usage WHERE purpose='rescue'`).Scan(&rescued); err != nil {
		t.Fatal(err)
	}
	if rescued == 0 || int(hits.Load()-spent) != rescued {
		t.Fatalf("Play's rescue sent %d requests, %d recorded as rescue", hits.Load()-spent, rescued)
	}
}

// The two discovery classes cannot spend each other's allowance in either
// direction. Availability grabs stay with warm-ups, and playback bypasses
// both shares. Exercise real reservations so purpose recording is covered too.
func TestDiscoverySharesAreIndependent(t *testing.T) {
	for _, kind := range []string{"hit", "grab"} {
		for _, detailFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/detail-first=%t", kind, detailFirst), func(t *testing.T) {
				db := store.OpenTest(t)
				m := NewManager(db, []config.Indexer{{ID: "ix", Name: "IX", Enabled: true, DailyLimit: 100, DailyGrabs: 100}}, Options{})
				c := m.Clients()[0]
				warm := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
				detail := core.WithIndexerPurpose(context.Background(), core.IndexerPurposeDetail)
				classes := []struct {
					ctx   context.Context
					limit int
				}{{warm, 10}, {detail, 15}}
				if detailFirst {
					classes[0], classes[1] = classes[1], classes[0]
				}
				for _, class := range classes {
					for i := range class.limit {
						ctx := class.ctx
						if kind == "grab" && ctx == warm && i == 0 {
							ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability)
						}
						if err := c.reserve(ctx, kind); err != nil {
							t.Fatalf("%s reservation %d: %v", core.IndexerPurpose(ctx), i, err)
						}
					}
					if err := c.reserve(class.ctx, kind); !errors.Is(err, errSpeculativeShare) {
						t.Fatalf("%s exceeded its share: %v", core.IndexerPurpose(class.ctx), err)
					}
				}
				if err := c.reserve(core.WithUnattendedSearch(detail), kind); !errors.Is(err, errSpeculativeShare) {
					t.Fatalf("unattended detail escaped warm-up share: %v", err)
				}
				play := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
				promoted, promote := core.WithSpeculative(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
				promote()
				for _, ctx := range []context.Context{play, promoted} {
					if err := c.reserve(ctx, kind); err != nil {
						t.Fatalf("playback refused by discovery shares: %v", err)
					}
				}
			})
		}
	}
}
