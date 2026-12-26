package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleUnionPopularityUsesCurrentValuesAfterIndexSwap(t *testing.T) {
	ctx := core.WithBoundedItemTotals(t.Context())
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	movie := core.MovieKey
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	for _, row := range []struct {
		id            int64
		title         string
		popularity    float64
		manualLibrary core.LibraryID
	}{
		{1, "Zulu", 1, 0},
		{2, "Alpha", 10, 0},
		{3, "Zero One", 0, 0},
		{4, "Negative", -1, 0},
		{5, "Zero Two", 0, 0},
		{6, "Other Library", 99, 30},
		{7, "Second Library", 20, 20},
		{8, "Old Leader", 60, 0},
	} {
		manualType := ""
		if row.manualLibrary != 0 {
			manualType = "movie"
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles
			(key,type,title,sort_title,released_ts,browsable,detail,year_source,popularity,manual_type,manual_library)
			VALUES (?,'movie',?,?,?,1,1,'primary',?,?,?)`, movie(row.id), row.title, strings.ToLower(row.title),
			released, row.popularity, manualType, row.manualLibrary); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	// Before the next rank rebuild, one movie ties the plugin and another
	// moves from the zero tail to the top, displacing the old leader to the tail.
	for _, write := range []struct{ id, popularity int64 }{{1, 10}, {5, 30}, {8, 0}} {
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET popularity=? WHERE key=?`, write.popularity, movie(write.id)); err != nil {
			t.Fatal(err)
		}
	}
	filters := []core.Filter{
		{Type: core.TypeMovie, ManualLibraryID: 10},
		{Type: core.TypeMovie, ManualLibraryID: 20, IncludeKeys: []core.RatingKey{movie(2), movie(7)}},
	}
	plugin, pluginWithoutPopularity := core.PluginKey(1), core.PluginKey(2)
	pluginRank := core.TitleBrowseRank{
		SQL: `SELECT CAST(? AS BIGINT) AS rating_key, CAST(10 AS DOUBLE PRECISION) AS sort_value, 'aardvark' AS sort_title
			UNION ALL SELECT CAST(? AS BIGINT), CAST(NULL AS DOUBLE PRECISION), 'beta'`,
		Args:           []any{plugin, pluginWithoutPopularity},
		MembershipSQL:  "SELECT CAST(? AS BIGINT) AS rating_key UNION ALL SELECT CAST(? AS BIGINT)",
		MembershipArgs: []any{plugin, pluginWithoutPopularity},
		PluginLibrary:  40,
	}
	for _, source := range []struct {
		name  string
		ranks []core.TitleBrowseRank
	}{
		{name: "native"},
		{name: "mixed", ranks: []core.TitleBrowseRank{pluginRank}},
	} {
		t.Run(source.name, func(t *testing.T) {
			for _, order := range []struct {
				desc bool
				keys []core.RatingKey
			}{
				{true, []core.RatingKey{movie(5), movie(7), movie(1), movie(2), plugin, movie(4), movie(3), movie(8), pluginWithoutPopularity}},
				{false, []core.RatingKey{movie(4), movie(1), movie(2), plugin, movie(7), movie(5), movie(3), movie(8), pluginWithoutPopularity}},
			} {
				keys := order.keys
				if len(source.ranks) == 0 {
					keys = slices.DeleteFunc(keys, core.RatingKey.IsPluginKey)
				}
				const limit = 2
				total := len(keys)
				for offset := 0; offset <= total+1; offset += limit {
					page, err := c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortPopularity, Desc: order.desc, Offset: offset, Limit: limit}, filters, source.ranks...)
					if err != nil {
						t.Fatal(err)
					}
					var got []core.RatingKey
					for _, title := range page.Items {
						got = append(got, title.Key)
					}
					want := keys[min(offset, total):min(offset+limit, total)]
					if !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
						t.Fatalf("desc=%t offset=%d: got keys %v, total %d (exact %t); want keys %v, exact total %d", order.desc, offset, got, page.Total, page.TotalExact, want, total)
					}
				}
			}
		})
	}
}

func TestTitleUnionSharesPersonCreditAcrossLibraries(t *testing.T) {
	ctx := core.WithBoundedItemTotals(t.Context())
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	film, series, otherSeries := core.MovieKey(1), core.ShowKey(1), core.ShowKey(2)
	for _, title := range []core.Title{
		{Key: film, Type: core.TypeMovie, Title: "Alpha", Year: 2020, Released: released},
		{Key: series, Type: core.TypeShow, Title: "Bravo", Year: 2020, Released: released},
		{Key: otherSeries, Type: core.TypeShow, Title: "Charlie", Year: 2020, Released: released},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Delta", Year: 2021, Released: released},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Echo", Year: 2020, Released: released},
	} {
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	// The first movie matches two scopes and has two credits for the same
	// person. The second movie has the credit but misses both scopes.
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,kind,role) VALUES
		(?,7,'cast','Lead'),(?,7,'cast','Cameo'),(?,7,'director',''),(?,7,'cast','Lead'),(?,8,'cast','Lead')`,
		film, film, series, core.MovieKey(2), otherSeries); err != nil {
		t.Fatal(err)
	}
	base := []core.Filter{
		{Type: core.TypeMovie, Person: 7, Years: []int{2020}},
		{Type: core.TypeMovie, Person: 7, IncludeKeys: []core.RatingKey{film}},
	}
	read := func(show core.Filter, want []core.RatingKey) *store.QueryStats {
		t.Helper()
		req, stats := store.WithQueryStats(ctx)
		filters := append(slices.Clone(base), show)
		page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortTitle, Limit: 10}, filters)
		if err != nil {
			t.Fatal(err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		if !page.TotalExact || page.Total != len(want) || !slices.Equal(got, want) {
			t.Fatalf("got %v, total %d (exact %t), want %v", got, page.Total, page.TotalExact, want)
		}
		return stats
	}
	stats := read(core.Filter{Type: core.TypeShow, Person: 7}, []core.RatingKey{film, series})
	var counted, ranked bool
	for _, stmt := range stats.Statements() {
		isCount := strings.Contains(stmt.SQL, " AS title_union_total")
		isRank := strings.HasPrefix(stmt.SQL, "SELECT rating_key, 0, sort_value, sort_title")
		if isCount || isRank {
			if credits := strings.Count(stmt.SQL, "FROM catalog_credits"); credits != 1 {
				t.Fatalf("got %d credit lookups in %s, want 1", credits, stmt.SQL)
			}
			counted, ranked = counted || isCount, ranked || isRank
		}
	}
	if !counted || !ranked {
		t.Fatalf("expected both count and rank statements, got count=%t rank=%t", counted, ranked)
	}
	read(core.Filter{Type: core.TypeShow, Person: 8}, []core.RatingKey{film, otherSeries})
	read(core.Filter{Type: core.TypeShow, Person: 7, Credits: []core.CreditFilter{{People: []int64{8}, Kind: "cast"}}},
		[]core.RatingKey{film, otherSeries})
}

func TestTitleUnionRetriesIncompleteThirdWindow(t *testing.T) {
	ctx := core.WithCatalogViewer(context.Background(), &core.User{ID: 12})
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS state_watch_listing(user_id BIGINT PRIMARY KEY, committed BIGINT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS watchlist_items_revision(user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL)",
		"CREATE TABLE union_window_fixture(id BIGINT PRIMARY KEY)",
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<8600)
		INSERT INTO union_window_fixture(id) SELECT n FROM seq`); err != nil {
		t.Fatal(err)
	}

	// Use narrow synthetic plugin keys so the fixture tests ordering and
	// cache recovery without seeding 8,600 full catalogue title records.
	projection := core.TitleBrowseRank{
		SQL:           fmt.Sprintf("SELECT %d+id AS rating_key, id AS sort_value, '' AS sort_title FROM union_window_fixture", core.PluginKeyOffset),
		MembershipSQL: fmt.Sprintf("SELECT %d+id AS rating_key FROM union_window_fixture", core.PluginKeyOffset),
	}
	plan := newTitleUnionPlan(projection, nil)
	stamp, ok := c.titleUnionRevision(ctx, plan)
	if !ok {
		t.Fatal("missing title union cache revision")
	}
	filters := []string{"date-created-window-fixture"}
	q := core.BrowseQuery{Sort: core.SortAdded, Desc: true, Offset: 8500, Limit: 50}
	scope, ok := titleUnionScope(filters, nil)
	if !ok {
		t.Fatal("missing title union cache scope")
	}
	countKey := titleUnionCountKey{stamp: stamp, scope: scope}
	windowKey := titleUnionWindowKey{count: countKey, sort: q.Sort, desc: q.Desc, start: q.Offset / titleUnionWindowSize * titleUnionWindowSize}

	check := func(q core.BrowseQuery, total, size int) {
		t.Helper()
		page, err := c.cachedTitleUnionPage(ctx, q, plan, filters, nil, stamp)
		if err != nil || !page.TotalExact || page.Total != total || len(page.Items) != size {
			t.Fatalf("offset %d: page size %d total %d exact %t, err %v", q.Offset, len(page.Items), page.Total, page.TotalExact, err)
		}
		if size > 0 && page.Items[0].Key != core.PluginKey(int64(total-q.Offset)) {
			t.Fatalf("offset %d: first key %d", q.Offset, page.Items[0].Key)
		}
	}
	check(q, 8600, 50)
	pageKey := fmt.Sprintf("title-union:%+v:%d:%d", windowKey, q.Offset, q.Limit)
	c.cacheMu.Lock()
	c.browseCache.Add(pageKey, cachedBrowse{page: core.Page{Total: 8600, TotalExact: true}})
	c.cacheMu.Unlock()
	check(q, 8600, 50)

	q.Offset = 0
	check(q, 8600, 50)
	q.Offset = titleUnionWindowSize
	req, stats := store.WithQueryStats(ctx)
	page, err := c.cachedTitleUnionPage(req, q, plan, filters, nil, stamp)
	if err != nil || len(page.Items) != 50 || page.Items[0].Key != core.PluginKey(int64(8600-titleUnionWindowSize)) {
		t.Fatalf("sequential window: %+v, %v", page, err)
	}
	var sought bool
	for _, stmt := range stats.Statements() {
		sought = sought || strings.Contains(stmt.SQL, " seek_source WHERE ")
	}
	if !sought {
		t.Fatal("sequential window did not seek from the preceding key")
	}

	// Simulate an older count that outlived a short rank read. A direct
	// recount distinguishes a real end-of-list from an incomplete window.
	c.cacheMu.Lock()
	c.titleUnionCounts.Add(countKey, 9000)
	c.cacheMu.Unlock()
	q.Offset = 8700
	check(q, 8600, 0)
}

func TestTitleUnionEvidenceRefreshUsesItsScope(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS state_watch_listing(user_id BIGINT PRIMARY KEY, committed BIGINT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS watchlist_items_revision(user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL)",
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	first, second := core.MovieKey(1), core.MovieKey(2)
	for _, key := range []core.RatingKey{first, second} {
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Released: now.Add(-time.Hour)}, true); err != nil {
			t.Fatal(err)
		}
	}
	observation := core.Release{ID: "release"}
	write := func(key core.RatingKey, until time.Time) {
		t.Helper()
		if err := c.RecordConsoleReleaseEvidence(ctx, key, observation, "source", "", until.Unix(), 0, -1); err != nil {
			t.Fatal(err)
		}
	}
	read := func(playable string, keys []core.RatingKey, total int) responseexpiry.Checks {
		t.Helper()
		request, expiry := responseexpiry.Track(ctx, func(context.Context) (time.Time, error) {
			t.Error("scoped title union used global expiry")
			return time.Time{}, nil
		})
		f := core.Filter{Type: core.TypeMovie, IncludeKeys: keys, Playable: playable}
		page, err := c.BrowseCachedTitleUnion(request, core.BrowseQuery{Sort: core.SortTitle, Limit: 10}, []core.Filter{f})
		if err != nil || page.Total != total {
			t.Fatalf("Playable=%q: total %d, want %d, err %v", playable, page.Total, total, err)
		}
		until, err := expiry.Resolve(request)
		if err != nil || !until.IsZero() {
			t.Fatalf("Playable=%q: unexpected fixed deadline %s, err %v", playable, until, err)
		}
		return expiry.Checks()
	}
	knownUntil := now.Add(time.Minute)
	write(first, knownUntil)
	content := c.ContentGeneration()
	all := read("yes", nil, 1)
	movies := read("yes", []core.RatingKey{first}, 1)
	clips := read("yes", []core.RatingKey{second}, 0)
	unknown := read("unknown", []core.RatingKey{second}, 1)
	unfiltered := read("", nil, 2)
	for i := 0; i < 8; i++ {
		now = now.Add(10 * time.Second)
		write(first, now.Add(time.Minute))
		for _, checks := range []responseexpiry.Checks{all, movies, clips, unknown, unfiltered} {
			if !checks.Valid(ctx) || c.ContentGeneration() != content {
				t.Fatalf("refresh %d invalidated a page", i)
			}
		}
	}
	expires := now.Add(5 * time.Second)
	write(second, expires)
	if all.Valid(ctx) || clips.Valid(ctx) || unknown.Valid(ctx) || !movies.Valid(ctx) || !unfiltered.Valid(ctx) {
		t.Fatal("admission invalidated the wrong scopes")
	}
	read("yes", nil, 2)
	visible := read("yes", []core.RatingKey{second}, 1)
	now = expires
	if visible.Valid(ctx) || !movies.Valid(ctx) {
		t.Fatal("expiry invalidated the wrong scopes")
	}
	read("yes", []core.RatingKey{second}, 0)
	read("unknown", []core.RatingKey{second}, 1)
}

func TestPublishedBrowseGateRefreshUsesItsScope(t *testing.T) {
	ctx := t.Context()
	c := largeCatalogue(t, 3)
	if _, err := c.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS availability_gate(
		policy TEXT NOT NULL, rating_key BIGINT NOT NULL, closed BIGINT NOT NULL,
		PRIMARY KEY(policy,rating_key))`); err != nil {
		t.Fatal(err)
	}
	now := c.now().Unix()
	for _, key := range []core.RatingKey{core.MovieKey(1), core.MovieKey(2)} {
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Released: time.Unix(now-60, 0)}, true); err != nil {
			t.Fatal(err)
		}
	}
	watch := func(keys []core.RatingKey, total int) responseexpiry.Checks {
		t.Helper()
		request, expiry := responseexpiry.Track(ctx, nil)
		expiry.TrackAvailability()
		f := core.Filter{Type: core.TypeMovie, IncludeKeys: keys, GatePolicy: "policy", GateNow: now, MovieGateCutoff: now - 1800}
		p, err := c.BrowseTitleUnion(request, core.BrowseQuery{Limit: 10, Sort: core.SortTitle}, []core.Filter{f})
		if err != nil || p.Total != total {
			t.Fatalf("scope %v total %d, want %d, err %v", keys, p.Total, total, err)
		}
		if len(expiry.Checks()) == 0 {
			t.Fatal("published gate did not attach a scoped dependency")
		}
		return expiry.Checks()
	}
	keys := []core.RatingKey{core.MovieKey(1), core.MovieKey(2)}
	root, movies, clips := watch(keys, 0), watch(keys[:1], 0), watch(keys[1:], 0)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,closed) VALUES('policy',?,0)`, keys[0]); err != nil {
		t.Fatal(err)
	}
	c.ConsoleGateChanged()
	if root.Valid(ctx) || movies.Valid(ctx) || !clips.Valid(ctx) {
		t.Fatal("gate publication invalidated the wrong scopes")
	}
	movies = watch(keys[:1], 1)
	if _, err := c.db.ExecContext(ctx, `UPDATE availability_gate SET closed=1 WHERE policy='policy' AND rating_key=?`, keys[0]); err != nil {
		t.Fatal(err)
	}
	c.ConsoleGateChanged()
	if movies.Valid(ctx) || !clips.Valid(ctx) {
		t.Fatal("closing the gate invalidated the wrong scopes")
	}
	watch(keys[:1], 0)
}

func TestTitleUnionCacheExpiresAtRelease(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	release := now.Add(3*time.Minute + 17*time.Second)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS state_watch_listing(user_id BIGINT PRIMARY KEY, committed BIGINT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS watchlist_items_revision(user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL)",
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	insertMovie := func(id int64, at time.Time) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,browsable,adult,released_ts)
			VALUES(?,'movie',?,'Movie','movie',1,0,?)`, core.MovieKey(id), id, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	insertMovie(1, now.Add(-time.Hour))
	insertMovie(2, release)
	check := func(want int, cold bool) {
		t.Helper()
		req, stats := store.WithQueryStats(ctx)
		page, err := c.BrowseCachedTitleUnion(req, core.BrowseQuery{Sort: core.SortTitle, Limit: 10}, []core.Filter{{Type: core.TypeMovie}})
		if err != nil || page.Total != want || len(page.Items) != want {
			t.Fatalf("at %s: total %d items %d, want %d, err %v", now, page.Total, len(page.Items), want, err)
		}
		for _, stmt := range stats.Statements() {
			// Maintained tallies can answer the whole count without the
			// combined total statement.
			if strings.Contains(stmt.SQL, " AS title_union_total") || strings.Contains(stmt.SQL, "FROM catalog_browse_tally") {
				if !cold {
					t.Fatal("stable scope was recounted")
				}
				return
			}
		}
		if cold {
			t.Fatal("changed scope was served without recounting")
		}
	}
	check(1, true)
	now = release.Add(-time.Second)
	check(1, false)
	now = release
	check(2, true)
	now = release.Add(time.Minute)
	check(2, false)

	// A future row can also appear after the scope was cached. Skip
	// straight past its release so there was never a read of its pending
	// date. The most recent crossed boundary must still invalidate it.
	laterRelease := now.Add(3 * time.Minute)
	insertMovie(5, laterRelease)
	now = laterRelease.Add(2 * time.Second)
	check(3, true)
	check(3, false)

	// An episode airing can move an existing show in DateCreated order
	// while the membership count stays valid.
	episodeAir := now.Add(5 * time.Minute)
	if _, err := db.ExecContext(ctx, "UPDATE catalog_show_added_cursor SET ts=? WHERE id=1", now.Unix()); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		key, show core.RatingKey
		typ       core.MediaType
		at        time.Time
	}{
		{core.ShowKey(3), 0, core.TypeShow, now.Add(-2 * time.Hour)},
		{core.ShowKey(4), 0, core.TypeShow, now.Add(-time.Hour)},
		{core.EpisodeKey(3, 1, 1), core.ShowKey(3), core.TypeEpisode, episodeAir},
		{core.EpisodeKey(3, 1, 2), core.ShowKey(3), core.TypeEpisode, episodeAir},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,show_key,type,title,sort_title,browsable,adult,released_ts)
			VALUES(?,?,?,'Series','series',1,0,?)`, row.key, row.show, row.typ, row.at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	// Triggers use the store clock. Pin the baseline projection to the
	// test clock before exercising the pending-episode overlay.
	if _, err := db.ExecContext(ctx, "UPDATE catalog_titles SET show_added_ts=released_ts WHERE type='show'"); err != nil {
		t.Fatal(err)
	}
	rankFirst := func(want core.RatingKey) {
		t.Helper()
		page, err := c.BrowseCachedTitleUnion(ctx, core.BrowseQuery{Sort: core.SortAdded, Desc: true, Limit: 1}, []core.Filter{{Type: core.TypeShow}})
		if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Key != want {
			t.Fatalf("at %s: got %+v, want first key %d, err %v", now, page, want, err)
		}
	}
	rankFirst(core.ShowKey(4))
	now = episodeAir
	rankFirst(core.ShowKey(3))

	// Episodes at both inclusive bounds still repair the stale projection,
	// with the show appearing only once even when two episodes aired.
	if _, err := db.ExecContext(ctx, "UPDATE catalog_show_added_cursor SET ts=? WHERE id=1", now.Unix()); err != nil {
		t.Fatal(err)
	}
	req, stats := store.WithQueryStats(ctx)
	page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortAdded, Desc: true, Offset: 1, Limit: 1}, []core.Filter{{Type: core.TypeShow}})
	if err != nil || !page.TotalExact || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Key != core.ShowKey(4) {
		t.Fatalf("second show after the airing: %+v, %v", page, err)
	}
	if store.DialectOf(db) == store.Postgres {
		var probed bool
		for _, stmt := range stats.Statements() {
			if strings.HasPrefix(stmt.SQL, "SELECT rating_key, 0, sort_value, sort_title") &&
				strings.Contains(stmt.SQL, "AND NOT EXISTS (SELECT 1 FROM catalog_titles e WHERE e.show_key=t.key") {
				probed = true
			}
		}
		if !probed {
			t.Fatal("PostgreSQL DateCreated rank did not probe pending episodes by show")
		}
	}
}
