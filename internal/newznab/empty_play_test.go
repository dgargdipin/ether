package newznab

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A plugin's search that found nothing answers a Play for a minute, and
// pages and background work for its whole time.
func TestEmptyAnswerHoldsPlayOnlyForAMinute(t *testing.T) {
	play := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	page := core.WithIndexerPurpose(context.Background(), core.IndexerPurposeDetail)
	warm := core.WithUnattendedSearch(play)
	for name, db := range map[string]*sql.DB{"memory": nil, "database": store.OpenTest(t)} {
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("t") != "caps" {
					hits.Add(1)
				}
				_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
			}))
			defer srv.Close()
			start := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
			var passed atomic.Int64
			c := New(config.Indexer{ID: "ix", Name: "IX", URL: srv.URL, APIKey: "k", Enabled: true}, db, Options{
				HTTPClient: srv.Client(), Now: func() time.Time { return start.Add(time.Duration(passed.Load())) }, SearchCacheTTL: 6 * time.Hour})
			req := core.SearchRequest{Title: "Paper Harbor", Category: "3000"}
			asks := func(at time.Duration, ctx context.Context) int32 {
				passed.Store(int64(at))
				before := hits.Load()
				_, _ = c.Search(ctx, req)
				return hits.Load() - before
			}
			for _, step := range []struct {
				at   time.Duration
				who  string
				ctx  context.Context
				asks bool
			}{
				{0, "Play", play, true},
				{50 * time.Second, "Play", play, false},
				{90 * time.Second, "background", warm, false},
				{90 * time.Second, "page", page, false},
				{90 * time.Second, "Play", play, true},
				{140 * time.Second, "Play", play, false},
			} {
				if got := asks(step.at, step.ctx) > 0; got != step.asks {
					t.Errorf("%s after %v asked the indexer: %v, want %v", step.who, step.at, got, step.asks)
				}
			}
		})
	}
}
