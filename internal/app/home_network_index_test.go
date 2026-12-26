package app

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeNetworkReadinessBatchesReceipts(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	const component = "network_index_links_collections_backfill"
	if _, err := db.ExecContext(ctx, `UPDATE schema_migrations SET version=2 WHERE component=? AND version=1`, component); err != nil {
		t.Fatal(err)
	}
	check := func(wantReady bool, wantReads int64) {
		t.Helper()
		read, stats := store.WithQueryStats(ctx)
		if ready := networkindex.Ready(read, db); ready != wantReady {
			t.Fatalf("network ready=%t, want %t", ready, wantReady)
		}
		if got := stats.Reads(); got != wantReads {
			t.Fatalf("network receipt reads = %d, want %d", got, wantReads)
		}
	}
	check(false, 1)
	check(false, 1)
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,1)`, component); err != nil {
		t.Fatal(err)
	}
	check(true, 1)
	check(true, 0)
}

func TestNetworkRuleFacetsFollowSavedRulesAndTitleChanges(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	harbor, other := core.ShowKey(1), core.ShowKey(2)
	for i, studio := range []string{"Harbor TV", "Summit Channel"} {
		key := core.ShowKey(int64(i + 1))
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,content_rating_rank,rating,language)
		 VALUES(?,'show','Fixture','Fixture',1,1,100,1,5,'en')`, key)
		exec("INSERT INTO catalog_studios(key,studio) VALUES(?,?)", key, studio)
	}
	exec("INSERT INTO catalog_keywords(key,keyword) VALUES(?,'Underwater')", other)
	exec("INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation'),(?,'ANIMATION'),(?,'Animation')", other, other, harbor)
	exec("INSERT INTO catalog_keywords(key,keyword) VALUES(?,'Unreferenced')", harbor)
	const groups = `[{"action":"show","mediaType":"show","match":"all","rules":[{"field":"keyword","op":"is","value":"  Underwater  "}]}]`
	const tabs = `[{"key":"spoken","filters":{"rules":[{"field":"language","op":"is","value":"fr"}]}},{"key":"popular","filters":{"rules":[{"field":"votes","op":"gte","value":1000000}]}}]`
	exec(`INSERT INTO libraries(id,key,name,source,media_type,rules,tabs,visibility_default,created_at,updated_at)
	 VALUES(1234,'fixture','Fixture','custom','show',?,?,'hide',1,1)`, groups, tabs)
	count := func(query string, want int, args ...any) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("count = %d, want %d, err=%v", got, want, err)
		}
	}
	const keywordCount = "SELECT COALESCE(SUM(titles),0) FROM network_index_keyword_counts WHERE keyword=?"
	const keywordGenreCount = "SELECT COALESCE(SUM(titles),0) FROM network_index_keyword_genre_totals WHERE keyword='underwater' AND studio=? AND genre='animation'"
	count(keywordGenreCount, 1, "summit channel")
	count(keywordGenreCount, 0, "harbor tv")
	const keywordLinks = "SELECT COUNT(*) FROM network_index_keyword_members WHERE keyword=?"
	const associations = "SELECT COUNT(*) FROM catalog_keywords WHERE LOWER(keyword)=?"
	// The catalogue retains every association, including an unattached key.
	// The network projection keeps only watched terms.
	exec(`INSERT INTO catalog_keywords(key,keyword) SELECT key,'batch' FROM catalog_titles WHERE key IN (?,?)`, harbor, other)
	exec(`INSERT INTO catalog_keywords(key,keyword) VALUES(?,'batch')`, core.ShowKey(99))
	count(associations, 3, "batch")
	count(keywordLinks, 0, "batch")
	exec("DELETE FROM catalog_keywords WHERE keyword='batch'")
	count(associations, 0, "batch")
	count(keywordCount, 1, "underwater")
	count(keywordCount, 0, "unreferenced")
	count(keywordLinks, 0, "unreferenced")
	count(associations, 1, "unreferenced")
	rule := func(field, op, value string) core.Filter {
		return core.Filter{Type: core.TypeShow, LocalOnly: true, MaxContentRating: "TV-Y", ExtraFallback: "hide",
			ExtraRules: []core.LibraryExclusion{{Action: "show", MediaType: "show", Match: "all",
				Rules: []core.CollectionRule{{Field: field, Op: op, Value: []byte(value)}}}}}
	}
	keyword := rule("keyword", "is", `"underwater"`)
	score := rule("rating", "gte", "6")
	language := rule("language", "is", `"fr"`)
	check := func(filter core.Filter, name, alias string, want core.RatingKey) {
		t.Helper()
		proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{alias})
		if err != nil || proofs[alias] != want {
			t.Fatalf("presence = %v, want %v, err=%v", proofs, want, err)
		}
		titles, err := c.HomeNetworkFacet(ctx, filter, name, 10)
		if err != nil || (want == 0 && len(titles) != 0) || (want != 0 && (len(titles) != 1 || titles[0].Key != want)) {
			t.Fatalf("titles = %v, want %v, err=%v", titles, want, err)
		}
	}
	check(keyword, "Harbor TV", "harbor tv", 0)
	check(score, "Harbor TV", "harbor tv", 0)
	check(language, "Harbor TV", "harbor tv", 0)
	draft := rule("keyword", "is", `"unreferenced"`)
	check(draft, "Harbor TV", "harbor tv", harbor)
	check(draft, "Summit Channel", "summit channel", 0)
	compound := func(field, op, value string) core.Filter {
		filter := rule("keyword", "is", `"unreferenced"`)
		filter.ExtraRules[0].Rules = append(filter.ExtraRules[0].Rules, core.CollectionRule{Field: field, Op: op, Value: []byte(value)})
		return filter
	}
	draftRange := compound("rating", "between", "[9.605,9.635]")
	draftVotes := compound("votes", "gte", "1000000")
	draftVotes.Genres = []string{"Animation"}
	draftLanguage := compound("language", "in", `["zz"]`)
	draftLanguage.Genres = []string{"Animation"}
	for _, filter := range []core.Filter{draftRange, draftVotes, draftLanguage} {
		check(filter, "Harbor TV", "harbor tv", 0)
		check(filter, "Harbor TV", "harbor tv", 0)
	}
	exec("UPDATE catalog_titles SET rating=9.62,vote_count=1000000,language='zz' WHERE key=?", harbor)
	for _, filter := range []core.Filter{draftRange, draftVotes, draftLanguage} {
		check(filter, "Harbor TV", "harbor tv", harbor)
	}
	exec("UPDATE catalog_titles SET rating=5,vote_count=0,language='en' WHERE key=?", harbor)
	for _, filter := range []core.Filter{draftRange, draftVotes, draftLanguage} {
		check(filter, "Harbor TV", "harbor tv", 0)
	}
	exec("UPDATE catalog_titles SET released_ts=4102444800 WHERE key=?", harbor)
	check(draft, "Harbor TV", "harbor tv", 0)
	exec("UPDATE catalog_titles SET released_ts=100 WHERE key=?", harbor)
	check(draft, "Harbor TV", "harbor tv", harbor)

	exec("UPDATE catalog_titles SET rating=8, language='fr' WHERE key=?", harbor)
	exec("UPDATE catalog_studios SET studio='Harbor TV' WHERE key=?", other)
	check(score, "Harbor TV", "harbor tv", harbor)
	check(language, "Harbor TV", "harbor tv", harbor)
	check(keyword, "Harbor TV", "harbor tv", other)
	savedGenre := keyword
	savedGenre.Genres = []string{"Animation"}
	count(keywordGenreCount, 0, "summit channel")
	count(keywordGenreCount, 1, "harbor tv")
	check(savedGenre, "Harbor TV", "harbor tv", other)
	exec("DELETE FROM catalog_genres WHERE key=? AND genre='ANIMATION'", other)
	count(keywordGenreCount, 1, "harbor tv")
	exec("UPDATE catalog_genres SET genre='Documentary' WHERE key=? AND genre='Animation'", other)
	count(keywordGenreCount, 0, "harbor tv")
	check(savedGenre, "Harbor TV", "harbor tv", 0)
	exec("INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation'),(?,'ANIMATION')", other, other)
	count(keywordGenreCount, 1, "harbor tv")
	check(savedGenre, "Harbor TV", "harbor tv", other)
	exec("DELETE FROM catalog_genres WHERE key=?", other)
	count(keywordGenreCount, 0, "harbor tv")
	check(savedGenre, "Harbor TV", "harbor tv", 0)
	exec("INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation')", other)
	savedScore := keyword
	savedScore.MinRating = 6
	check(savedScore, "Harbor TV", "harbor tv", 0)
	exec("UPDATE catalog_titles SET rating=8 WHERE key=?", other)
	check(savedScore, "Harbor TV", "harbor tv", other)
	exec("UPDATE catalog_titles SET content_rating_rank=4 WHERE key=?", other)
	check(keyword, "Harbor TV", "harbor tv", 0)
	check(savedScore, "Harbor TV", "harbor tv", 0)
	exec("UPDATE catalog_keywords SET keyword='Above Water' WHERE key=? AND keyword='Underwater'", other)
	count(keywordCount, 0, "underwater")
	count(keywordGenreCount, 0, "harbor tv")
	exec("UPDATE libraries SET rules='[]', tabs='' WHERE id=1234")
	count("SELECT COUNT(*) FROM network_index_keywords WHERE keyword<>'anime'", 0)
	count("SELECT COUNT(*) FROM network_index_keyword_members", 0)
	count("SELECT COUNT(*) FROM network_index_rule_fields", 0)
	count("SELECT COUNT(*) FROM network_index_rule_facts", 0)
	check(draft, "Harbor TV", "harbor tv", harbor)

	if store.DialectOf(db) == store.SQLite {
		// Raw SQL writes leave the catalogue's optional fold shadow empty.
		// The projections must still agree with the rule compiler.
		exec("INSERT INTO catalog_keywords(key,keyword) VALUES(?,'ÑoÑo-kw'),(?,'ñoño-kw')", harbor, harbor)
		unicodeRule := rule("keyword", "is", `"ñoño-kw"`)
		check(unicodeRule, "Harbor TV", "harbor tv", harbor)
		count(keywordCount, 0, "ñoño-kw")
		count(keywordLinks, 0, "ñoño-kw")
		count(associations, 1, "ñoño-kw")
		const unicodeGroups = `[{"action":"show","mediaType":"show","match":"all","rules":[{"field":"keyword","op":"is","value":"\u00a0ÑOÑO-KW\u00a0"}]}]`
		exec("UPDATE libraries SET rules=? WHERE id=1234", unicodeGroups)
		count(keywordCount, 1, "ñoño-kw")
		count(keywordLinks, 1, "ñoño-kw")
		exec("DELETE FROM catalog_keywords WHERE key=? AND keyword='ÑoÑo-kw'", harbor)
		count(keywordCount, 1, "ñoño-kw")
		check(unicodeRule, "Harbor TV", "harbor tv", harbor)
		exec("UPDATE catalog_keywords SET keyword='Above Water' WHERE key=? AND keyword='ñoño-kw'", harbor)
		count(keywordCount, 0, "ñoño-kw")
		count(associations, 0, "ñoño-kw")
		check(unicodeRule, "Harbor TV", "harbor tv", 0)
	}
}

func TestCatalogueMembershipReplacementBatchesChangedNetworkLinks(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	dialect := store.DialectOf(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,key,name,source,media_type,rules,visibility_default,created_at,updated_at)
	 VALUES(1234,'fixture','Fixture','custom','show',?,'hide',1,1)`,
		`[{"action":"show","mediaType":"show","match":"all","rules":[{"field":"keyword","op":"is","value":"Underwater"}]}]`)
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var titles []core.Title
	for n := int64(1); n <= 40; n++ {
		titles = append(titles, core.Title{
			Key: core.ShowKey(n), Type: core.TypeShow, Title: "Fixture", Released: time.Unix(100, 0),
			Studios: []string{"Harbor TV"}, Keywords: []string{"Underwater", "Documentary"},
			Genres: []string{"Animation", "ANIMATION"},
		})
	}
	if err := c.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	const source = "fixture"
	exec("INSERT INTO libraries_catalogue_members(source_id,key) VALUES('other',?)", titles[0].Key)

	replace := func(wanted []core.Title, commit bool) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := replaceCatalogueMembers(ctx, tx, dialect, source, wanted); err != nil {
			t.Fatal(err)
		}
		if commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	count := func(query string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const generation = "SELECT generation FROM network_index_presence_generation WHERE id=1"
	const links = "SELECT COUNT(*) FROM network_index_keyword_members WHERE scope=?"
	const linksFor = links + " AND key=?"
	const savedGenres = "SELECT COALESCE(SUM(titles),0) FROM network_index_keyword_genre_totals WHERE scope=? AND keyword='underwater' AND genre='animation'"
	if got := count(savedGenres, "nonmanual"); got != 40 {
		t.Fatalf("fresh-title genre count = %d, want 40", got)
	}
	epochBefore := count(generation)

	replace(titles[:24], true)
	if got := count(links, "source:fixture"); got != 24 {
		t.Fatalf("initial replacement links = %d, want 24", got)
	}
	if got := count(savedGenres, "source:fixture"); got != 24 {
		t.Fatalf("initial saved genre count = %d, want 24", got)
	}
	before := count(generation)
	if before != epochBefore+1 {
		t.Fatalf("initial membership batch advanced the epoch by %d, want 1", before-epochBefore)
	}
	reshuffled := append(slices.Clone(titles[1:24]), titles[0], titles[0])
	replace(reshuffled, true)
	if got := count(generation); got != before {
		t.Fatalf("identical replacement changed network generation from %d to %d", before, got)
	}
	replace(titles[20:], false)
	if got := count(links, "source:fixture"); got != 24 || count(generation) != before {
		t.Fatalf("rolled back replacement left %d links or advanced the generation", got)
	}
	replace(titles[20:], true)
	if got := count(links, "source:fixture"); got != 20 {
		t.Fatalf("changed replacement links = %d, want 20", got)
	}
	if got := count(savedGenres, "source:fixture"); got != 20 || count(generation) != before+1 {
		t.Fatalf("changed saved genre count = %d, want 20 and one epoch advance", got)
	}
	for _, item := range []struct {
		title int
		links int64
	}{{0, 0}, {20, 1}, {39, 1}} {
		if got := count(linksFor, "source:fixture", titles[item.title].Key); got != item.links {
			t.Fatalf("title %d links = %d, want %d", item.title, got, item.links)
		}
	}
	if got := count(linksFor, "source:other", titles[0].Key); got != 1 {
		t.Fatalf("other scope links = %d, want 1", got)
	}
	if dialect == store.SQLite {
		if got := count("SELECT COUNT(*) FROM network_index_saved_pending"); got != 0 {
			t.Fatalf("membership queue still has %d entries", got)
		}
	}
	// Remove sixteen members without adding any. SQLite takes the
	// batch path and PostgreSQL takes the membership transition trigger.
	replace(titles[36:], true)
	if got := count("SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=?", source); got != 4 {
		t.Fatalf("removal-only refresh kept %d memberships, want 4", got)
	}
	if got := count(links, "source:fixture"); got != 4 {
		t.Fatalf("removal-only refresh kept %d projected keyword members, want 4", got)
	}
	if got := count(savedGenres, "source:fixture"); got != 4 {
		t.Fatalf("removal-only refresh left saved genre count %d, want 4", got)
	}
	for _, title := range titles[20:36] {
		if got := count(linksFor, "source:fixture", title.Key); got != 0 {
			t.Fatalf("removed title %s still has %d projected keyword members", title.Key, got)
		}
	}
	// Re-import existing titles with changed facts while a source scope
	// still references them. The projection must discard the old genres.
	refreshed := slices.Clone(titles[36:])
	for i := range refreshed {
		refreshed[i].Studios = []string{"Summit Channel"}
		refreshed[i].Keywords = []string{"Underwater", "Reef"}
		refreshed[i].Genres = []string{"Documentary"}
		refreshed[i].Rating = 8
		refreshed[i].ContentRating = "TV-PG"
	}
	if err := c.UpsertDetailedTitles(ctx, refreshed); err != nil {
		t.Fatal(err)
	}
	if got := count(savedGenres, "source:fixture"); got != 0 {
		t.Fatalf("re-import left %d old genre memberships", got)
	}
	const updated = "SELECT COALESCE(SUM(titles),0) FROM network_index_keyword_genre_totals WHERE scope=? AND keyword='underwater' AND genre='documentary' AND studio='summit channel'"
	if got := count(updated, "source:fixture"); got != 4 {
		t.Fatalf("re-import projected %d updated source memberships, want 4", got)
	}
	if got := count(links+" AND score=8", "source:fixture"); got != 4 {
		t.Fatalf("re-import projected %d updated scores, want 4", got)
	}
	if dialect == store.Postgres {
		exec(`CREATE FUNCTION fixture_no_network_write() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'unexpected projection write to %', TG_TABLE_NAME; END $$`)
	}
	audited := []string{"network_index_members", "network_index_facets", "network_index_counts",
		"network_index_keyword_members", "network_index_keyword_counts", "network_index_keyword_genre_counts", "network_index_rule_facts"}
	if dialect == store.Postgres {
		audited = append(audited, "network_index_counts_pending", "network_index_keyword_genre_pending")
	}
	for _, table := range audited {
		if dialect == store.Postgres {
			exec("CREATE TRIGGER fixture_no_network_write BEFORE INSERT OR UPDATE OR DELETE ON " + table +
				" FOR EACH ROW EXECUTE FUNCTION fixture_no_network_write()")
		}
	}
	beforeNoOp := count(generation)
	if err := c.UpsertDetailedTitles(ctx, refreshed); err != nil {
		t.Fatal(err)
	}
	summaryOnly := slices.Clone(refreshed)
	for i := range summaryOnly {
		summaryOnly[i].Summary = "Updated overview without changing network metadata."
	}
	if err := c.UpsertDetailedTitles(ctx, summaryOnly); err != nil {
		t.Fatal(err)
	}
	if got := count(generation); got != beforeNoOp {
		t.Fatalf("identical and summary-only re-imports advanced the epoch from %d to %d", beforeNoOp, got)
	}
	if got := count("SELECT COUNT(*) FROM catalog_titles WHERE summary=?", summaryOnly[0].Summary); got != int64(len(summaryOnly)) {
		t.Fatalf("summary-only re-import stored %d updated summaries, want %d", got, len(summaryOnly))
	}
	for _, table := range audited {
		if dialect == store.Postgres {
			exec("DROP TRIGGER fixture_no_network_write ON " + table)
		}
	}
	if dialect == store.SQLite {
		exec("CREATE TRIGGER fixture_no_member_delete BEFORE DELETE ON network_index_members BEGIN SELECT RAISE(ABORT,'unexpected membership delete'); END")
		exec("CREATE TRIGGER fixture_no_member_insert BEFORE INSERT ON network_index_members BEGIN SELECT RAISE(ABORT,'unexpected membership insert'); END")
		for i := range refreshed {
			refreshed[i].Rating = 9
			refreshed[i].Genres = []string{"Mystery"}
			refreshed[i].Keywords = []string{"Underwater", "Coast"}
			refreshed[i].Runtime = 42 * time.Minute
		}
		if err := c.UpsertDetailedTitles(ctx, refreshed); err != nil {
			t.Fatal(err)
		}
		if got := count(updated, "source:fixture"); got != 0 {
			t.Fatalf("genre-only projection retained %d documentary counts", got)
		}
		if got := count("SELECT COALESCE(SUM(titles),0) FROM network_index_keyword_genre_totals WHERE scope=? AND keyword='underwater' AND genre='mystery'", "source:fixture"); got != 4 {
			t.Fatalf("genre-only projection updated %d mystery counts, want 4", got)
		}
		if got := count(links+" AND score=9", "source:fixture"); got != 4 {
			t.Fatalf("score-only projection updated %d saved scores, want 4", got)
		}
		exec("DROP TRIGGER fixture_no_member_delete")
		exec("DROP TRIGGER fixture_no_member_insert")
	}
	replace(nil, true)
	if got := count(links, "source:fixture"); got != 0 {
		t.Fatalf("empty replacement left %d links", got)
	}
}

func TestFreshSQLiteImportProjectsSavedKeywordsBeforeFoldBackfill(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite fold indexes are installed by its background backfill")
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var lazyIndexes int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='index'
		AND name IN ('catalog_keywords_keyword_fold','catalog_keywords_keyword_unfolded')`).Scan(&lazyIndexes); err != nil || lazyIndexes != 0 {
		t.Fatalf("fresh store has %d lazy keyword indexes, want 0, err=%v", lazyIndexes, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO libraries(id,key,name,source,media_type,rules,visibility_default,created_at,updated_at)
	 VALUES(1234,'fixture','Fixture','custom','show',?,'hide',1,1)`,
		`[{"action":"show","mediaType":"show","match":"all","rules":[{"field":"keyword","op":"in","value":["underwater","ñoño"]}]}]`); err != nil {
		t.Fatal(err)
	}
	var titles []core.Title
	for n := int64(1); n <= 8; n++ {
		titles = append(titles, core.Title{
			Key: core.ShowKey(n), Type: core.TypeShow, Title: "Fixture", Released: time.Unix(100, 0),
			Studios: []string{"Harbor TV"}, Keywords: []string{"Underwater", "ÑoÑo", "ñoño"},
		})
	}
	if err := c.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	for _, keyword := range []string{"underwater", "ñoño"} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM network_index_keyword_members
			WHERE keyword=? AND scope='nonmanual' AND studio='harbor tv'`, keyword).Scan(&count); err != nil || count != len(titles) {
			t.Fatalf("projected %d members for %q, want %d, err=%v", count, keyword, len(titles), err)
		}
	}
}
