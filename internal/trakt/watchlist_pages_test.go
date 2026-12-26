package trakt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// watchlistServer pages a watchlist the way Trakt does, 100 entries at a time,
// and counts the page reads. A failPage answers HTTP 502.
func watchlistServer(t *testing.T, items []watchlistItem, failPage int) (*Client, *int) {
	t.Helper()
	const perPage = 100
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sync/watchlist" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reads++
		page := 1
		if raw := r.URL.Query().Get("page"); raw != "" {
			page, _ = strconv.Atoi(raw)
		}
		if page == failPage {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		start := min((page-1)*perPage, len(items))
		w.Header().Set("X-Pagination-Page", strconv.Itoa(page))
		w.Header().Set("X-Pagination-Limit", strconv.Itoa(perPage))
		w.Header().Set("X-Pagination-Page-Count", strconv.Itoa((len(items)+perPage-1)/perPage))
		w.Header().Set("X-Pagination-Item-Count", strconv.Itoa(len(items)))
		_ = json.NewEncoder(w).Encode(items[start:min(start+perPage, len(items))])
	}))
	t.Cleanup(srv.Close)
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := New(Options{
		Config: config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:     db, BaseURL: srv.URL, HTTPClient: srv.Client(), MaxRetryAfter: time.Second, MinPostInterval: -1,
	})
	connect(t, c, 1)
	return c, &reads
}

func watchlistFilms(n int) []watchlistItem {
	items := make([]watchlistItem, n)
	for i := range items {
		id := int64(i + 1)
		items[i] = watchlistItem{Type: "movie", Movie: &traktTitle{Title: "Film", IDs: traktIDs{Trakt: id, TMDB: id}}}
	}
	return items
}

func TestWatchlistReadsAsManyPagesAsItsLimitNeeds(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		listed, limit, want, reads int
	}{
		{"limit within the first page", 250, 20, 20, 1},
		{"limit equal to a page", 250, 100, 100, 1},
		{"limit in the second page", 250, 150, 150, 2},
		{"list shorter than the limit", 114, 200, 114, 2},
		{"empty list", 0, 200, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, reads := watchlistServer(t, watchlistFilms(tc.listed), 0)
			got, err := c.Watchlist(context.Background(), 1, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want || *reads != tc.reads {
				t.Fatalf("%d titles in %d reads, want %d in %d", len(got), *reads, tc.want, tc.reads)
			}
			for i, title := range got {
				if title.IDs.TMDB != int64(i+1) {
					t.Fatalf("title %d is TMDB %d: Trakt's order was not kept", i, title.IDs.TMDB)
				}
			}
		})
	}
}

// Trakt also lists seasons and episodes, which Ether leaves out. They must not
// count towards the limit.
func TestWatchlistReadsPastEntriesItLeavesOut(t *testing.T) {
	items := watchlistFilms(150)
	for i := range 95 {
		items[i] = watchlistItem{Type: "season"}
	}
	c, reads := watchlistServer(t, items, 0)
	got, err := c.Watchlist(context.Background(), 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 20 || got[0].IDs.TMDB != 96 || got[19].IDs.TMDB != 115 || *reads != 2 {
		t.Fatalf("%d titles in %d reads: %+v", len(got), *reads, got)
	}
}

// A failed later page is an error, not a shorter watchlist.
func TestWatchlistFailsWhenALaterPageFails(t *testing.T) {
	c, _ := watchlistServer(t, watchlistFilms(114), 2)
	if got, err := c.Watchlist(context.Background(), 1, 200); err == nil {
		t.Fatalf("read %d titles without an error", len(got))
	}
}
