package catalog

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"

	// Their triggers on catalog_titles compile into the title upsert too.
	// A package that adds one belongs here.
	_ "github.com/braedonsaunders/ether/internal/localmedia"
	_ "github.com/braedonsaunders/ether/internal/networkindex"
	_ "github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// The search and rating maintenance runs at commit from these queues
// (store.SQLiteCommitWork) instead of inside the title statements, so the
// title upsert fits a connection's statement cache beside a title's other
// statements. A trigger added to catalog_titles compiles into the upsert;
// this holds the headroom that is left, in bytes.
func TestCommitWorkQueuesKeepTitleUpsertInStmtCache(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite statement cache")
	}
	// The TEMP queues belong to the connection: ask on one, and give it
	// back before measuring, as an in-memory store has only the one.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The durable queues the persistent triggers write, and each
	// connection's own copies that the commit work drains.
	for _, table := range []struct{ schema, name string }{
		{"main", "catalog_search_pending"},
		{"main", "catalog_rating_pending"},
		{"temp", "catalog_search_queued"},
		{"temp", "catalog_rating_queued"},
		{"temp", "catalog_rating_due"},
		{"main", "catalog_season_sort_pending"},
		{"temp", "catalog_season_sort_pending_queued"},
		{"main", "catalog_show_added_pending"},
		{"temp", "catalog_show_added_pending_queued"},
		{"main", "catalog_episode_show_sort_pending"},
		{"temp", "catalog_episode_show_sort_pending_queued"},
		{"main", "catalog_episode_library_parent_pending"},
		{"temp", "catalog_episode_library_parent_pending_queued"},
		{"main", "catalog_tally_unaired_title_delta"},
		{"temp", "catalog_tally_unaired_title_delta_queued"},
		{"main", "catalog_tally_pending_title_delta"},
		{"temp", "catalog_tally_pending_title_delta_queued"},
		{"main", "network_index_title_pending"},
		{"temp", "network_index_title_pending_queued"},
		{"main", "local_plex_parts_title_pending"},
		{"temp", "local_plex_parts_title_pending_queued"},
	} {
		var found bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table.schema+`.sqlite_schema WHERE type='table' AND name=?)`,
			table.name).Scan(&found); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Errorf("%s.%s does not exist on a writer connection", table.schema, table.name)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	// The server measured the upsert at 1,868 KiB with the search and
	// rating maintenance in the trigger bodies and 1,662 KiB without. With
	// the season and series dates, the episodes' series sort title, the
	// network memberships, the mixed-library ranks and the local file Parts
	// queued as well (title_queues.go and its siblings) it measures 1,056
	// KiB, and this test binary 1,060 KiB. Keeping 896 KiB free holds the
	// upsert near half the cache: a title's other statements, the air-date
	// UPDATE among them, stay prepared beside it from chunk to chunk.
	const headroom = 896 << 10
	size, err := store.SQLitePreparedBytes(ctx, db, titleUpsertSQL(false))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("title upsert: %d KiB of a %d KiB statement cache", size>>10, store.SQLiteStatementCacheBytes>>10)
	if size+headroom > store.SQLiteStatementCacheBytes {
		t.Fatalf("title upsert prepares to %d KiB; with %d KiB of headroom it no longer fits the %d KiB statement cache",
			size>>10, headroom>>10, store.SQLiteStatementCacheBytes>>10)
	}
}

func TestSQLiteTitleRefreshReusesFullUpsert(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("SQLite statement cache")
	}
	db := store.OpenTest(t)
	ctx := store.WithSQLiteBackgroundWriter(t.Context())
	aired := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return aired.AddDate(1, 0, 0) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	const showID = 1771
	const episodeCount = backgroundSummaryRows + 2
	show := core.Title{Key: core.ShowKey(showID), Type: core.TypeShow, IDs: core.IDs{TMDB: showID}, Title: "Series", Released: aired}
	season := core.Title{Key: core.SeasonKey(showID, 1), Type: core.TypeSeason, ShowKey: show.Key, ShowIDs: show.IDs,
		Season: 1, Title: "Season One", ShowTitle: show.Title, Released: aired}
	seed := []core.Title{show, season}
	episodes := make([]core.Title, 0, episodeCount)
	for n := 1; n <= episodeCount; n++ {
		ep := core.Title{Key: core.EpisodeKey(showID, 1, n), Type: core.TypeEpisode, ShowKey: show.Key, ShowIDs: show.IDs,
			Season: 1, Episode: n, Title: fmt.Sprintf("Episode %d", n), ShowTitle: show.Title, SeasonTitle: season.Title, Released: aired.AddDate(0, 0, n)}
		episodes = append(episodes, ep)
		if n%2 == 1 {
			seed = append(seed, ep)
		}
	}
	opts := upsertOpts{browsable: true, preserveDetailed: true}
	if err := c.upsertMany(ctx, seed, opts); err != nil {
		t.Fatal(err)
	}
	query := titleUpsertSQL(false)
	checkRetained := store.SQLiteStatementRetentionCheck(ctx, t, db, query)
	ctx, stats := store.WithQueryStats(ctx)
	checkRuns := func(phase string, want int) {
		t.Helper()
		checkRetained()
		var got int64
		for _, stmt := range stats.Statements() {
			if stmt.SQL == query {
				got += stmt.Count
			}
		}
		if got != int64(want) {
			t.Fatalf("after %s, full upsert executed %d times, want %d", phase, got, want)
		}
		t.Logf("after %s, %d cumulative full upserts on the retained statement", phase, got)
	}

	// The same summary write handles the stored series and alternating
	// stored and new episodes, across multiple background summary chunks.
	show.Summary = "Refreshed series overview"
	items := []upsertItem{{t: show, o: opts}}
	for i := range episodes {
		episodes[i].Summary = "New episode overview"
		items = append(items, upsertItem{t: episodes[i], o: opts})
	}
	if err := c.upsertSummaryChunks(ctx, items); err != nil {
		t.Fatal(err)
	}
	checkRuns("mixed series and episode summaries", len(items))

	// The season refresh updates every stored episode's date and publishes
	// the header in the last chunk. Its writes share the same upsert.
	for i := range episodes {
		episodes[i].Released = episodes[i].Released.AddDate(0, 0, 7)
	}
	season.ChildCount = len(episodes)
	publish := upsertItem{t: season, o: upsertOpts{detail: true}}
	if err := c.upsertSeasonChunks(ctx, episodes, upsertOpts{airDates: true}, &publish, nil); err != nil {
		t.Fatal(err)
	}
	checkRuns("stored season refresh", len(items)+len(episodes)+1)
}
