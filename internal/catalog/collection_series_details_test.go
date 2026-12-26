package catalog

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// collectionSeriesCatalog is a catalogue with the collection tables and a
// TMDB fake that knows one aired series (100). Every other title is a 404.
func collectionSeriesCatalog(t *testing.T) (*Catalog, *atomic.Int64) {
	t.Helper()
	return collectionSeriesCatalogOn(t, store.OpenTest(t))
}

func collectionSeriesCatalogOn(t *testing.T, db *sql.DB) (*Catalog, *atomic.Int64) {
	t.Helper()
	var detailCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		if strings.Count(p, "/") == 2 && strings.HasPrefix(p, "/tv/") {
			detailCalls.Add(1)
		}
		switch p {
		case "/tv/100":
			fmt.Fprint(w, `{"id":100,"name":"Space Show","first_air_date":"2020-01-10","last_air_date":"2020-01-17","status":"Ended","number_of_seasons":1,"number_of_episodes":2,"vote_average":8.8,"vote_count":5000,"popularity":80.0,"original_language":"en","seasons":[{"id":1001,"name":"Season 1","season_number":1,"episode_count":2,"air_date":"2020-01-10"}]}`)
		case "/tv/100/season/1":
			fmt.Fprint(w, `{"id":1001,"name":"Season 1","season_number":1,"air_date":"2020-01-10","episodes":[{"id":5001,"name":"Pilot","episode_number":1,"season_number":1,"air_date":"2020-01-10"},{"id":5002,"name":"Second","episode_number":2,"season_number":1,"air_date":"2020-01-17"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status_message":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	for _, q := range []string{
		`CREATE TABLE collections_specs (id BIGINT PRIMARY KEY, spec_json TEXT NOT NULL, owner_user_id BIGINT NOT NULL DEFAULT 0,
			builtin INTEGER NOT NULL DEFAULT 0, last_built_at BIGINT NOT NULL DEFAULT 0)`,
		`CREATE TABLE collections_members (spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL DEFAULT 1, PRIMARY KEY (spec_id, pos))`,
		`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	client := tmdb.New("testkey", nil, tmdb.WithBaseURL(srv.URL), tmdb.WithCacheTTL(0))
	t.Cleanup(client.Close)
	c, err := New(db, client, config.Catalog{Region: "US"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{} })
	return c, &detailCalls
}

func TestCollectionDetailsWaitForUpgrade(t *testing.T) {
	ctx := t.Context()
	url, pg := store.NewTestPostgresTarget(t)
	opts := store.Options{URL: url, DataDir: t.TempDir()}
	if !pg {
		// Use the same independent migration as the Home model upgrade test.
		legacy := store.WithMigrationCeiling(ctx, map[string]int{"state_watch_played": 0})
		db, _, err := store.OpenWith(legacy, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		opts.OnlineUpgrade = true
	}
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	finish := store.TrackUpgradeWork(db)
	defer finish()
	c, calls := collectionSeriesCatalogOn(t, db)
	aired := time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC)
	addCollectionMembers(t, c, 7, true, bareShow(99, aired), bareShow(100, aired))
	if !store.UpgradeProgress(ctx, db).Pending() {
		t.Fatal("expected a pending upgrade")
	}
	cursor := core.ShowKey(99)
	next, wait := c.collectionDetailPass(ctx, cursor)
	if calls.Load() != 0 || next != cursor || wait != collectionDetailBacklog {
		t.Fatalf("during upgrade: calls=%d next=%d wait=%s", calls.Load(), next, wait)
	}
	finish()
	if !pg {
		if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	next, wait = c.collectionDetailPass(ctx, next)
	if calls.Load() != 1 || next != 0 || wait != time.Hour {
		t.Fatalf("after upgrade: calls=%d next=%d wait=%s", calls.Load(), next, wait)
	}
}

func addCollectionMembers(t *testing.T, c *Catalog, spec int64, built bool, titles ...core.Title) {
	t.Helper()
	ctx := t.Context()
	builtAt := int64(0)
	if built {
		builtAt = c.now().Unix()
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json,last_built_at) VALUES(?,'{}',?)`, spec, builtAt); err != nil {
		t.Fatal(err)
	}
	for i, title := range titles {
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,?,?,1)`, spec, i, title.Key); err != nil {
			t.Fatal(err)
		}
	}
}

func bareShow(id int64, firstAired time.Time) core.Title {
	return core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id},
		Title: fmt.Sprintf("Series %d", id), Released: firstAired}
}

func TestCollectionSeriesGetDetailsAndPassAiredGate(t *testing.T) {
	c, _ := collectionSeriesCatalog(t)
	ctx := t.Context()
	now := c.now()
	aired := bareShow(100, time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC))
	unaired := bareShow(200, now.AddDate(0, 1, 0))
	unbuilt := bareShow(300, time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC))
	film := core.Title{Key: core.MovieKey(551), Type: core.TypeMovie, IDs: core.IDs{TMDB: 551}, Title: "Film",
		Released: time.Date(2020, 5, 1, 0, 0, 0, 0, time.UTC)}
	addCollectionMembers(t, c, 7, true, aired, unaired, film)
	addCollectionMembers(t, c, 8, false, unbuilt)

	listed := func() map[core.RatingKey]bool {
		t.Helper()
		f := core.Filter{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: now.Add(-24 * time.Hour).Unix(), GateNow: now.Unix()}
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := c.db.QueryContext(ctx, "SELECT t.key FROM catalog_titles t WHERE "+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[core.RatingKey]bool{}
		for rows.Next() {
			var k core.RatingKey
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			got[k] = true
		}
		return got
	}
	if got := listed(); got[aired.Key] || got[unaired.Key] {
		t.Fatalf("before details: listed %v, want neither series", got)
	}
	keys, err := c.collectionDetailKeys(ctx, now.Unix(), 0, collectionDetailBatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] != aired.Key {
		t.Fatalf("candidates %v, want only the aired series of the built collection", keys)
	}
	if next, err := c.warmCollectionDetails(ctx, 0); err != nil || next != 0 {
		t.Fatalf("pass: next %v, err %v", next, err)
	}
	got := listed()
	if !got[aired.Key] {
		t.Fatalf("after details: listed %v, want the aired series", got)
	}
	if got[unaired.Key] {
		t.Fatalf("after details: the unaired series is listed: %v", got)
	}
}

func TestCollectionSeriesDetailPassIsBounded(t *testing.T) {
	c, detailCalls := collectionSeriesCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for id := int64(1000); id < 1000+collectionDetailBatch+5; id++ {
		titles = append(titles, bareShow(id, time.Date(2021, 3, 1, 0, 0, 0, 0, time.UTC)))
	}
	addCollectionMembers(t, c, 7, true, titles...)

	next, err := c.warmCollectionDetails(ctx, 0)
	if err != nil || next != titles[collectionDetailBatch-1].Key {
		t.Fatalf("first pass: next %v, err %v, want %v", next, err, titles[collectionDetailBatch-1].Key)
	}
	if n := detailCalls.Load(); n != collectionDetailBatch {
		t.Fatalf("first pass fetched %d series, want %d", n, collectionDetailBatch)
	}
	next, err = c.warmCollectionDetails(ctx, next)
	if err != nil || next != 0 {
		t.Fatalf("second pass: next %v, err %v, want the end of the list", next, err)
	}
	if n := detailCalls.Load(); n != collectionDetailBatch+5 {
		t.Fatalf("two passes fetched %d series, want %d", n, collectionDetailBatch+5)
	}
}
