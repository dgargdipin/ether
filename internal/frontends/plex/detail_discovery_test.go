package plex

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type detailDiscoveryBackend struct {
	newznab.Backend
	calls chan refillSearchCall
}

type refillSearchCall struct {
	purpose string
	fresh   bool
	bounded bool
}

func (b detailDiscoveryBackend) Search(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	if err := reserve(ctx, "hit"); err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	b.calls <- refillSearchCall{core.IndexerPurpose(ctx), req.Fresh, ok && time.Until(deadline) <= 45*time.Second}
	return nil, nil
}

func TestPlezyColdEpisodeDetailDoesNotSearchLive(t *testing.T) {
	f := newFixture(func(d *testServerDeps) { d.DisableEnrichment = true })
	title := core.Title{Key: core.EpisodeKey(400063, 3, 5), Type: core.TypeEpisode,
		ShowIDs: core.IDs{TMDB: 400063}, Title: "Taskmaster S03E05", ShowTitle: "Taskmaster", Season: 3, Episode: 5}
	f.catalog.titles[title.Key] = title
	dir := t.TempDir()
	db, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	log := slog.Default()
	backend := detailDiscoveryBackend{calls: make(chan refillSearchCall, 2)}
	idx := newznab.NewManager(db, []config.Indexer{
		{ID: "addon", Name: "Add-on", Kind: config.IndexerKindStremio, Enabled: true, URL: "https://addon.example/manifest.json"},
	}, newznab.Options{Logger: log, Backend: func(config.Indexer) (newznab.Backend, error) { return backend, nil }})
	t.Cleanup(idx.Close)
	sources := debrid.NewIndexer(idx, debrid.NewService(config.Debrid{}, debrid.Options{Logger: log}))
	rs := resolver.New(sources, nil, nil, config.Defaults(dir), resolver.Options{})
	t.Cleanup(func() { rs.Close() })
	observed := &observedRefillResolver{Service: rs, scheduled: make(chan (<-chan struct{}), 2)}
	f.srv.setVariants(observed)
	t.Cleanup(func() { f.srv.Close() })

	r := f.get(t, "/library/metadata/"+title.Key.String()+"?includeStreams=1", "X-Plex-Product", "Plezy", "X-Plex-Client-Identifier", "cold-episode-detail")
	if r.Code != 200 {
		t.Fatalf("detail status = %d: %s", r.Code, r.Body.String())
	}
	select {
	case done := <-observed.scheduled:
		waitResumeRefill(t, done)
	case <-time.After(5 * time.Second):
		t.Fatal("detail did not request a refill")
	}
	if len(backend.calls) != 0 {
		t.Fatal("a cold detail page searched an indexer")
	}
	var hits int
	if err := db.QueryRowContext(t.Context(), "SELECT COALESCE(SUM(hits), 0) FROM newznab_usage WHERE indexer_id=?", "addon").Scan(&hits); err != nil || hits != 0 {
		t.Fatalf("indexer hits = %d, err = %v", hits, err)
	}

	// Exercise the independent cache-only preparation against a cold episode.
	cold := title
	cold.Episode++
	cold.Title = "Taskmaster S03E06"
	cold.Key = core.EpisodeKey(400063, cold.Season, cold.Episode)
	ctx, _ := core.WithSpeculative(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup))
	ctx = core.WithCachedIndexerSearch(ctx)
	if _, err := rs.Resolve(ctx, core.ResolveRequest{Title: &cold}); !errors.Is(err, core.ErrForegroundOnly) {
		t.Fatalf("cache-only resolve error = %v, want %v", err, core.ErrForegroundOnly)
	}
	history, total, err := rs.History(t.Context(), resolver.HistoryFilter{TitleKey: cold.Key})
	if err != nil || total != 0 || len(history) != 0 {
		t.Fatalf("cache-only release history = %+v, total = %d, err = %v", history, total, err)
	}
	if len(backend.calls) != 0 {
		t.Fatal("unexpected additional live search")
	}

}
