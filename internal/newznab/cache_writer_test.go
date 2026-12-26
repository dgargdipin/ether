package newznab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSearchCacheDoesNotWaitForSQLiteWriter(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := New(testConfig("https://x"), db, Options{})
	defer c.cacheWriter.close()

	results := make([]core.Release, 400)
	for i := range results {
		results[i] = core.Release{
			ID: fmt.Sprint(i), Name: strings.Repeat("A returned release. ", 40),
			NZBURL: "https://x/api?id=" + fmt.Sprint(i),
		}
	}
	c.cachePut(ctx, "old", results)
	waitSearchCache(t, c.cacheWriter)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	done := make(chan error, 1)
	go func() {
		c.cachePut(ctx, "new", results)
		got, ok := c.cacheGet(ctx, "old")
		if !ok || len(got) != len(results) {
			done <- fmt.Errorf("cache read during write: hit=%v, count=%d", ok, len(got))
			return
		}
		done <- nil
	}()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("search cache admission or read waited for the writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitSearchCache(t, c.cacheWriter)
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT results FROM newznab_cache WHERE cache_key='new'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) > searchCacheRowLimit || !strings.HasPrefix(raw, store.CompressedJSONPrefix) {
		t.Fatalf("stored search has %d bytes", len(raw))
	}
	if got, ok := c.decodeCached(raw); !ok || len(got) != len(results) || got[399].NZBURL != results[399].NZBURL {
		t.Fatal("packed search lost a playable result")
	}
}

func TestOversizeSearchSurvivesPersistenceAndMigration(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cfg := testConfig("https://indexer.example")
	c := New(cfg, db, Options{})
	defer c.cacheWriter.close()

	rng := rand.NewChaCha8([32]byte{1})
	results := make([]core.Release, 1075)
	for i := range results {
		var entropy [480]byte
		_, _ = rng.Read(entropy[:])
		results[i] = core.Release{
			ID: fmt.Sprint(i), Name: "Release.1080p", Category: 2000,
			NZBURL: cfg.URL + "/download/" + base64.RawURLEncoding.EncodeToString(entropy[:]),
		}
	}
	c.cachePut(ctx, "large", results)
	if got, ok := c.cacheGet(ctx, "large"); !ok || len(got) != len(results) {
		t.Fatalf("warm search has %d releases, hit=%v", len(got), ok)
	}
	waitSearchCache(t, c.cacheWriter)

	legacy, err := json.Marshal(cachedResults{Format: cacheFormat, Identity: searchIdentity(cfg), Releases: results})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_cache(cache_key,indexer_id,results,expires_at) VALUES (?,?,?,?)`,
		"legacy", c.indexerID(), string(legacy), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := compactStoredSearchCache(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	reopened := New(cfg, db, Options{})
	defer reopened.cacheWriter.close()
	for _, key := range []string{"large", "legacy"} {
		var marker string
		if err := db.QueryRowContext(ctx, `SELECT results FROM newznab_cache WHERE cache_key=?`, key).Scan(&marker); err != nil || marker != searchCachePartsMarker {
			t.Fatalf("%s did not use bounded overflow rows: %v", key, err)
		}
		var maxPart int
		if err := db.QueryRowContext(ctx, `SELECT MAX(octet_length(data)) FROM newznab_cache_parts WHERE cache_key=?`, key).Scan(&maxPart); err != nil || maxPart > searchCacheRowLimit {
			t.Fatalf("%s part size=%d: %v", key, maxPart, err)
		}
		got, ok := reopened.cacheGet(ctx, key)
		if !ok || len(got) != len(results) || got[len(got)-1].NZBURL != results[len(results)-1].NZBURL {
			t.Fatalf("%s after reopen has %d releases, hit=%v", key, len(got), ok)
		}
	}
}

func TestSQLitePlaybackBudgetKeepsChargesWhileWriterIsHeld(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 2*time.Second)
	defer cancel()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := testConfig("https://indexer.example")
	cfg.DailyGrabs = 1
	c := New(cfg, db, Options{})
	defer c.cacheWriter.close()

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	unsent, err := c.reserveRequest(ctx, "grab", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := unsent(false); err != nil {
		t.Fatal(err)
	}
	sent, err := c.reserveRequest(ctx, "grab", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := sent(true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.reserveRequest(ctx, "grab", time.Minute); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("a second grab exceeded the budget: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	c.cacheWriter.close()
	var grabs int
	if err := db.QueryRowContext(ctx, `SELECT grabs FROM newznab_budget WHERE indexer_id=? AND day=?`, c.indexerID(), c.today()).Scan(&grabs); err != nil || grabs != 1 {
		t.Fatalf("settled grabs=%d: %v", grabs, err)
	}
}

func TestSQLitePlaybackSearchDispatchesWithHeldWriter(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := testConfig("https://indexer.example")
	cfg.DailyLimit = 2
	caps := loadFixture(t, "caps.xml", cfg.URL)
	movie := loadFixture(t, "movie.xml", cfg.URL)
	var requests []string
	now := time.Now()
	m := NewManager(db, []config.Indexer{cfg}, Options{
		Now: func() time.Time { return now },
		UnguardedTransportForTests: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mode := req.URL.Query().Get("t")
			requests = append(requests, mode)
			var body string
			switch mode {
			case "caps":
				body = caps
			case "movie":
				body = movie
			default:
				return nil, fmt.Errorf("unexpected request type %q", mode)
			}
			return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	})
	defer m.Close()
	c := m.Clients()[0]

	tx, err := db.BeginTx(store.WithSQLiteBackgroundWriter(ctx), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Purpose-only Play must work even when an uncached capability lookup
	// precedes the query. The deadline does not release the simulated chunk.
	play, cancel := context.WithTimeout(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), 5*time.Second)
	defer cancel()
	rs, err := m.SearchWith(play, core.SearchRequest{
		Type: core.TypeMovie, Title: "The Signal", Year: 1999, IDs: core.IDs{IMDB: "tt0133093"},
	}, func([]core.Release) {})
	if err != nil || len(rs) == 0 || !slices.Equal(requests, []string{"caps", "movie"}) {
		t.Fatalf("Play with writer held: requests=%v releases=%d err=%v", requests, len(rs), err)
	}
	if r, err := c.Remaining(play); err != nil || r.HitsUsed != 2 || r.HitsRemaining != 0 {
		t.Fatalf("local quota while the writer is held: %+v, %v", r, err)
	}
	var hits, pending, leases int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(hits),0) FROM newznab_budget`).Scan(&hits); err != nil || hits != 0 {
		t.Fatalf("charges on disk while the writer is held: %d, %v", hits, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	m.Close()
	if err := db.QueryRowContext(ctx, `SELECT hits, pending_hits,
		(SELECT COUNT(*) FROM newznab_budget_leases) FROM newznab_budget WHERE indexer_id=? AND day=?`,
		cfg.ID, c.today()).Scan(&hits, &pending, &leases); err != nil || hits != 2 || pending != 0 || leases != 0 {
		t.Fatalf("flushed quota: hits=%d pending=%d leases=%d err=%v", hits, pending, leases, err)
	}
	var capsHits, playHits int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN purpose=? THEN hits END),0),
		COALESCE(SUM(CASE WHEN purpose=? THEN hits END),0) FROM newznab_usage WHERE indexer_id=? AND day=?`,
		core.IndexerPurposeCaps, core.IndexerPurposePlayback, cfg.ID, c.today()).Scan(&capsHits, &playHits); err != nil || capsHits != 1 || playHits != 1 {
		t.Fatalf("flushed usage: caps=%d playback=%d err=%v", capsHits, playHits, err)
	}
}
