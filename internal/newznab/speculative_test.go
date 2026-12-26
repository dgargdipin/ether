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

// Warming sends no requests and can reuse a descriptor saved by Play.
func TestWarmingReusesSavedNZBsWithoutIndexerRequests(t *testing.T) {
	var hits, grabs, caps atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nzb" {
			grabs.Add(1)
			w.Write([]byte(`<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="x"><segments><segment bytes="1" number="1">a@b</segment></segments></file></nzb>`))
			return
		}
		if r.URL.Query().Get("t") == "caps" {
			caps.Add(1)
		} else {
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
	for _, ctx := range []context.Context{warm, core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup)} {
		search(ctx, 2, "w")
		if _, err := m.FetchNZB(core.WithSpeculativeGrabs(ctx), release(0)); !errors.Is(err, core.ErrForegroundOnly) {
			t.Fatalf("cold warm-up fetch = %v, want a foreground-only refusal", err)
		}
	}
	if hits.Load() != 0 || caps.Load() != 0 || grabs.Load() != 0 {
		t.Fatalf("warming sent %d searches, %d caps, %d grabs, want zero of each", hits.Load(), caps.Load(), grabs.Load())
	}
	search(play, 20, "p")
	promoted, promote := core.WithSpeculative(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	promote()
	search(core.WithExplicitPlay(promoted), 5, "q")
	if hits.Load() != 25 {
		t.Fatalf("playback and promoted warm-ups were refused: %d hits, want 25", hits.Load())
	}
	body, err := m.FetchNZB(play, release(0))
	if err != nil {
		t.Fatalf("Play could not grab an NZB: %v", err)
	}
	saved, err := m.FetchNZB(warm, release(0))
	if err != nil || string(saved) != string(body) || grabs.Load() != 1 {
		t.Fatalf("warming saved NZB: bytes=%d, err=%v, total grabs=%d", len(saved), err, grabs.Load())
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

// Detail discovery and availability grabs keep their separate allowances.
func TestDiscoverySharesAreIndependent(t *testing.T) {
	for _, kind := range []string{"hit", "grab"} {
		for _, detailFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/detail-first=%t", kind, detailFirst), func(t *testing.T) {
				db := store.OpenTest(t)
				m := NewManager(db, []config.Indexer{{ID: "ix", Name: "IX", Enabled: true, DailyLimit: 100, DailyGrabs: 100}}, Options{})
				c := m.Clients()[0]
				availability := core.WithIndexerPurpose(context.Background(), core.IndexerPurposeAvailability)
				detail := core.WithIndexerPurpose(context.Background(), core.IndexerPurposeDetail)
				type discoveryClass struct {
					ctx   context.Context
					limit int
				}
				classes := []discoveryClass{{detail, 15}}
				if kind == "grab" {
					classes = append(classes, discoveryClass{availability, 10})
					if !detailFirst {
						classes[0], classes[1] = classes[1], classes[0]
					}
				}
				for _, class := range classes {
					for i := range class.limit {
						ctx := class.ctx
						if err := c.reserve(ctx, kind); err != nil {
							t.Fatalf("%s reservation %d: %v", core.IndexerPurpose(ctx), i, err)
						}
					}
					if err := c.reserve(class.ctx, kind); !errors.Is(err, errSpeculativeShare) {
						t.Fatalf("%s exceeded its share: %v", core.IndexerPurpose(class.ctx), err)
					}
				}
				if err := c.reserve(core.WithUnattendedSearch(detail), kind); !errors.Is(err, core.ErrForegroundOnly) {
					t.Fatalf("unattended detail could spend a request: %v", err)
				}
				play := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
				promoted, promote := core.WithSpeculative(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
				promote()
				for _, ctx := range []context.Context{play, core.WithExplicitPlay(promoted)} {
					if err := c.reserve(ctx, kind); err != nil {
						t.Fatalf("playback refused by discovery shares: %v", err)
					}
				}
			})
		}
	}
}
