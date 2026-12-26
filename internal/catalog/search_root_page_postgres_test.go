package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresRestrictedRootSearchKeepsExactTotalsAndRankedPages(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL root search")
	}
	t.Cleanup(c.Close)
	ctx := core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7, MaxContentRating: "PG-13"}))
	c.RunPostgresStoredLexicon(ctx)
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready || !c.storedRankReady(ctx) {
		t.Fatal("stored posting ranks are pending")
	}

	const query = "star"
	exact, credit := core.MovieKey(1001), core.MovieKey(1002)
	first, second, denied := core.MovieKey(1003), core.MovieKey(1004), core.MovieKey(1005)
	outsideCredit := core.MovieKey(1006)
	released := c.now().Add(-72 * time.Hour)
	movie := func(key core.RatingKey, title, rating string) core.Title {
		return core.Title{Key: key, Type: core.TypeMovie, Title: title, ContentRating: rating, Released: released}
	}
	firstTitle := movie(first, "Starlight Alpha", "PG")
	firstTitle.OriginalTitle = "Stardust Alpha"
	titles := []core.Title{
		movie(exact, "Star", "PG"), movie(credit, "Northern Skies", "PG"), firstTitle,
		movie(second, "Starlight Beta", "PG"), movie(denied, "Star", "R"), movie(outsideCredit, "Quiet Lake", "PG"),
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []core.RatingKey{exact, credit, denied, outsideCredit} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,kind) VALUES (?,42,'Star','cast')`, key); err != nil {
			t.Fatal(err)
		}
	}
	a, b := core.LocalCatalogueSource(37), core.LocalCatalogueSource(38)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key)
		VALUES (?,?),(?,?),(?,?),(?,?),(?,?),(?,?)`, a, exact, a, first, a, denied, b, first, b, second, b, credit); err != nil {
		t.Fatal(err)
	}
	filters := []core.Filter{
		{Type: core.TypeMovie, CatalogueSources: []string{a}, MaxContentRating: "PG-13"},
		{Type: core.TypeMovie, CatalogueSources: []string{b}, MaxContentRating: "PG-13"},
		{Type: core.TypeSeason, MaxContentRating: "PG-13"},
		{Type: core.TypeEpisode, MaxContentRating: "PG-13", SearchRegularEpisodes: true},
	}
	policy, policyArgs, err := c.searchRootAdmission(ctx, filters, "t.key")
	if err != nil {
		t.Fatal(err)
	}
	arm := storedPostingArm{gram: "n:star", gramEnd: "n:stas", gramStrict: true, kinds: "'movie'", tier: postingNameStart}
	source := c.renderStoredPostingRanks(ctx, []storedPostingArm{arm}, policy, policyArgs, 3, false)
	if strings.Count(source.sql, "page_postings AS MATERIALIZED") != 1 ||
		strings.Contains(source.sql, "posting_hits") ||
		strings.Contains(source.sql, "catalog_search_lexemes") ||
		strings.Contains(source.sql, "FROM catalog_titles e WHERE e.key=t.key") ||
		strings.Contains(source.sql, "FROM catalog_titles s WHERE s.key=t.key") ||
		!strings.Contains(source.sql, "EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.key AND (") ||
		strings.Count(source.sql, "?") != len(source.args) {
		t.Fatalf("expected a shared bounded posting probe and keyed admission: %s", source.sql)
	}

	types := []core.MediaType{core.TypeMovie, core.TypeSeason, core.TypeEpisode}
	leading := func(_ context.Context, named bool, total int) ([]core.Title, error) {
		if !named || total != 4 {
			return nil, fmt.Errorf("leading results saw named=%v and total=%d, want true and 4", named, total)
		}
		return nil, nil
	}
	check := func(t *testing.T) {
		t.Helper()
		for _, tc := range []struct {
			offset, limit int
			keys          []core.RatingKey
		}{
			{offset: 0, limit: 2, keys: []core.RatingKey{exact, credit}},
			{offset: 2, limit: 2, keys: []core.RatingKey{first, second}},
			{offset: 3, limit: 2, keys: []core.RatingKey{second}},
			{offset: 0, limit: 0},
		} {
			readCtx, stats := store.WithQueryStats(ctx)
			page, handled, err := c.StoredRootSearchPage(readCtx, query, types, filters, core.SearchPageOrder{}, tc.offset, tc.limit, nil, nil, leading, nil)
			var keys []core.RatingKey
			for _, item := range page.Items {
				keys = append(keys, item.Key)
			}
			if err != nil || !handled || page.Total != 4 || page.ExactTitlePrefix != 1 || !page.Named || !slices.Equal(keys, tc.keys) {
				t.Fatalf("offset %d limit %d: keys=%v total=%d exact=%d named=%v handled=%v err=%v, want %v with total 4 and exact 1",
					tc.offset, tc.limit, keys, page.Total, page.ExactTitlePrefix, page.Named, handled, err, tc.keys)
			}
			if tc.limit > 0 {
				var creditOnlyTitleRead bool
				for _, stmt := range stats.Statements() {
					creditOnlyTitleRead = creditOnlyTitleRead || (strings.Contains(stmt.SQL, "FROM ranks r LEFT JOIN LATERAL") &&
						strings.Contains(stmt.SQL, "WHERE NOT (r.native_score IS NOT NULL AND r.credit_score IS NULL) AND t.key=r.key"))
				}
				if !creditOnlyTitleRead {
					t.Fatal("ranked page must skip the second title lookup for already admitted postings without credits")
				}
			}
		}
	}

	t.Run("complete posting range", check)
	t.Run("relevance without credit matches", func(t *testing.T) {
		readCtx, stats := store.WithQueryStats(ctx)
		page, handled, err := c.StoredRootSearchPage(readCtx, "Starlight Alpha", types, filters, core.SearchPageOrder{}, 0, 1, nil, nil, nil, nil)
		if err != nil || !handled || len(page.Items) != 1 || page.Items[0].Key != first || page.Items[0].Title != firstTitle.Title {
			t.Fatalf("items=%+v handled=%v err=%v, want hydrated title %q", page.Items, handled, err, firstTitle.Title)
		}
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "stored_scored AS") && strings.Contains(stmt.SQL, " FROM ranks r)") {
				return
			}
		}
		t.Fatal("ranked page must read directly from posting ranks when no credits require title facts")
	})

	// More than a complete range of higher-ranked titles lack a grant.
	// They must consume neither the title page nor the exact total.
	var ungranted []core.Title
	for i := range storedPostingCompleteRead + 1 {
		title := movie(core.MovieKey(int64(2000+i)), fmt.Sprintf("Starlight Extra %03d", i), "PG")
		title.Popularity, title.VoteCount = 300, 40000
		ungranted = append(ungranted, title)
	}
	if err := c.upsertMany(ctx, ungranted, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	t.Run("ranked posting walk", check)

	t.Run("children inherit the parent rating", func(t *testing.T) {
		const visibleID, hiddenID = 4001, 4002
		var children []core.Title
		for _, id := range []int64{visibleID, hiddenID} {
			show := core.ShowKey(id)
			rating := "TV-PG"
			if id == hiddenID {
				rating = "TV-MA"
			}
			children = append(children,
				core.Title{Key: show, Type: core.TypeShow, Title: "Far Away", ContentRating: rating, Released: released},
				core.Title{Key: core.SeasonKey(id, 1), ShowKey: show, Type: core.TypeSeason, Season: 1, Title: "Star", ChildCount: 1, ContentRating: "TV-PG", Released: released},
				core.Title{Key: core.EpisodeKey(id, 1, 1), ShowKey: show, Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "Star", ContentRating: "TV-PG", Released: released},
			)
		}
		if err := c.upsertMany(ctx, children, upsertOpts{browsable: true, detail: true}); err != nil {
			t.Fatal(err)
		}
		page, handled, err := c.StoredRootSearchPage(ctx, query, types, filters, core.SearchPageOrder{Sort: core.SortKey}, 0, 10, nil, nil, nil, nil)
		want := []core.RatingKey{exact, credit, first, second, core.SeasonKey(visibleID, 1), core.EpisodeKey(visibleID, 1, 1)}
		slices.Sort(want)
		var keys []core.RatingKey
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		if err != nil || !handled || page.Total != len(want) || !slices.Equal(keys, want) {
			t.Fatalf("keys=%v total=%d handled=%v err=%v, want %v", keys, page.Total, handled, err, want)
		}
	})
}

func TestPostgresRootSearchCountExpandsEachFranchiseOnce(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL root search")
	}
	t.Cleanup(c.Close)
	ctx := t.Context()
	c.RunPostgresStoredLexicon(ctx)
	const collection = 710
	a, b := core.MovieKey(711), core.MovieKey(712)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_search_franchise_members(key,collection_id)
		VALUES (?,?),(?,?)`, a, collection, b, collection); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band)
		VALUES ('f:n:star',?,0,'movie',0,0,0),('f:n:starlight',?,2,'movie',0,0,0)`, collection, collection); err != nil {
		t.Fatal(err)
	}
	source := c.renderPostgresPostingRanks([]storedPostingArm{
		{gram: "f:n:star", kinds: "'movie'", franchise: true, tier: postingCorrection, nameRank: ExactTitleName},
		{gram: "f:n:star", gramEnd: "f:n:stas", gramStrict: true, kinds: "'movie'", franchise: true, tier: postingNameStart},
	}, "", nil, 0, true, false)
	rows, err := c.db.QueryContext(ctx, source.sql+" ORDER BY member.key", source.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		var name core.TitleNameRank
		var score float64
		if err := rows.Scan(&key, &name, &score); err != nil {
			t.Fatal(err)
		}
		if name != ExactTitleName || score != 1 {
			t.Fatalf("member %d has count rank (%d, %g), want (%d, 1)", key, name, score, ExactTitleName)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []core.RatingKey{a, b}) {
		t.Fatalf("count source returned %v, want one row each for %d and %d", keys, a, b)
	}
}
