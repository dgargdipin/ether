package perfharness

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

// Scale sizes a synthetic library. Every title is browsable, detailed and
// fresh, so a request never needs TMDB: the fixture measures Ether, not a
// provider.
type Scale struct {
	Movies            int
	Shows             int
	SeasonsPerShow    int
	EpisodesPerSeason int
	// EpisodeShows is how many series have their episodes stored (0: all).
	// The catalogue stores a series' seasons with its details and its
	// episodes only once a season is opened, so on a full mirror they are
	// the household's series, not the catalogue's.
	EpisodeShows int
	// Viewers beyond the owner, each with HistoryPerViewer watched titles
	// and InProgressPerViewer partly watched ones.
	Viewers             int
	HistoryPerViewer    int
	InProgressPerViewer int
	// PluginItems seeds one plugin library with this many flat, playable
	// items. The perf harness browses it through the console and the plugin
	// item store at the scale's size, so a request path that scales with a
	// plugin library fails the browse class bounds (§12 row F).
	PluginItems int
	// SweepFactor scales historical activity and the entire fixture's
	// activity by the same factor. The default fixture keeps its household.
	SweepFactor int

	sharedMovies, sharedShows int
}

// WithSharedCatalogue gives two scale fixtures the same household and a
// common catalogue prefix while still generating the full library at each size.
func (s Scale) WithSharedCatalogue(common Scale) Scale {
	s.sharedMovies, s.sharedShows = common.Movies, common.Shows
	return s
}

func (s Scale) HasSharedCatalogue() bool { return s.sharedMovies > 0 && s.sharedShows > 0 }

// SharedFilmographyFacetID identifies a credited performer with a full
// first page in both fixtures. The rest of the credit vocabulary still grows.
func SharedFilmographyFacetID() string {
	return core.FacetID("person", strconv.FormatInt(sharedFilmographyPerson, 10))
}

const sharedFilmographyPerson = 2_100_000_000

// PairedPortraitEpisode is the same aired episode with the same credited
// portraits in each side of the scale fixture.
func PairedPortraitEpisode() core.RatingKey { return core.EpisodeKey(1, 1, 1) }

// Rows is the number of catalogue rows the scale produces.
func (s Scale) Rows() int {
	opened := s.Shows
	if s.EpisodeShows > 0 {
		opened = min(s.EpisodeShows, s.Shows)
	}
	return s.Movies + s.Shows*(1+s.SeasonsPerShow) + opened*s.SeasonsPerShow*s.EpisodesPerSeason
}

// Divide shrinks the library by n, keeping the household.
func (s Scale) Divide(n int) Scale {
	s.Movies, s.Shows = max(s.Movies/n, 1), max(s.Shows/n, 1)
	s.PluginItems = s.PluginItems / n
	return s
}

// Titles is the number of movies and series.
func (s Scale) Titles() int { return s.Movies + s.Shows }

// LargeScale is the CI gate's library: 500k+ catalogue rows and a
// household with deep watch history. Its plugin library holds a million
// items, the acceptance size for plugin-library browse (§12 row F).
var LargeScale = Scale{Movies: 250_000, Shows: 10_000, SeasonsPerShow: 4, EpisodesPerSeason: 6, Viewers: 2, HistoryPerViewer: 20_000, InProgressPerViewer: 40, PluginItems: 1_000_000}

// SmallScale is LargeScale's household over a tenth of its library; the
// gate compares the two, so only the library differs.
var SmallScale = LargeScale.Divide(10)

// XLargeScale is the nightly gate's library: a full TMDB mirror, 1.28M
// titles (1,073,442 movies and 205,326 series, TMDB's dated, non-adult
// counts), each series with two seasons stored and the episodes of 300
// opened series, as the long-tail universe (longtail.go) mirrors it. Its
// pair is XLargeScale.Divide(10).
var XLargeScale = Scale{Movies: 1_073_442, Shows: 205_326, SeasonsPerShow: 2, EpisodesPerSeason: 13, EpisodeShows: 300, Viewers: 2, HistoryPerViewer: 20_000, InProgressPerViewer: 40, PluginItems: 1_000_000}

// SweepAnchorMovie has a stable, credited detail page at both sweep sizes.
// The matrix reserves the first 100 movie IDs for upcoming titles.
const SweepAnchorMovie = 101

var fixtureGenres = []string{"Action", "Adventure", "Animation", "Comedy", "Crime", "Documentary", "Drama", "Family", "Fantasy", "History", "Horror", "Music", "Mystery", "Romance", "Science Fiction", "Thriller", "War", "Western", "TV Movie"}

var fixtureWords = []string{"Star", "Night", "River", "Empire", "Shadow", "Garden", "Signal", "Harbor", "Winter", "Glass", "Echo", "Stone", "Summer", "Silver", "Iron", "Paper", "Ghost", "Ocean", "Crown", "Wild"}

// Generate fills an empty, migrated database with a synthetic library and
// household at scale s. The output is deterministic for a given scale and
// now.
func Generate(ctx context.Context, db *sql.DB, s Scale, now time.Time) error {
	return generate(ctx, db, s, now, false, false)
}

// GeneratePostgresFixture writes the SQLite staging database for a disposable
// PostgreSQL fixture. PostgreSQL rebuilds the engine-local plugin number
// facets from the copied source rows.
func GeneratePostgresFixture(ctx context.Context, db *sql.DB, s Scale, now time.Time) error {
	return generate(ctx, db, s, now, false, true)
}

// fixtureTriggerTables are the tables whose per-row triggers (search
// indexes, person names, genre pairs, show dates, library tallies, policy
// generation) would dominate the load. Generate sets them aside and
// rebuilds what they maintain once, from the same rows; the history
// triggers stay on, they cost little.
var fixtureTriggerTables = []string{"catalog_titles", "catalog_genres", "catalog_countries", "catalog_credits", "catalog_person_names", "catalog_keywords", "catalog_alt_titles", "catalog_studios", "catalog_studio_names", "catalog_collections", "catalog_franchises", "catalog_home_release"}

// Network presence and section revisions count changes as they happen.
// Keep their triggers and the show-date updates that advance section revisions.
// Keep Plex Part anchor allocation in title insertion order, as in production.
func keepFixtureTrigger(name string) bool {
	return strings.HasPrefix(name, "a_network_") || strings.HasPrefix(name, "network_") ||
		strings.HasPrefix(name, "section_hubs_") || strings.HasPrefix(name, "catalog_show_added_") ||
		strings.HasPrefix(name, "catalog_plex_part_anchor_")
}

// generate is Generate; live keeps every trigger on instead, as production
// writes, so a test can prove the rebuild matches it.
func generate(ctx context.Context, db *sql.DB, s Scale, now time.Time, live, postgresStaging bool) error {
	g := &generator{ctx: ctx, db: db, now: now, sweep: s.SweepFactor > 0, used: map[int32]bool{}}
	seed := uint64(s.Rows())
	if s.SweepFactor > 0 || s.HasSharedCatalogue() {
		seed = 42
		g.creditRNG = rand.New(rand.NewPCG(42, 44))
	}
	g.resetRandom(seed)
	g.franchises = max(1, s.Movies/40)
	restore, reindex := func() error { return nil }, func() error { return nil }
	if !live {
		g.seenEmbyFacets = make(map[string]bool)
		g.recordSearchWrites = true
		var err error
		if restore, err = suspendSelectedTriggers(ctx, db, "tbl_name", fixtureTriggerTables, keepFixtureTrigger); err != nil {
			return err
		}
		// A bulk load: the secondary indexes are set aside and built once
		// from the loaded rows, which is several times faster than keeping
		// 37 indexes of catalog_titles in step row by row.
		if reindex, err = setAsideIndexes(ctx, db, fixtureTriggerTables...); err != nil {
			return err
		}
	}
	if err := g.titles(s); err != nil {
		return fmt.Errorf("titles: %w", err)
	}
	if s.HasSharedCatalogue() {
		if err := g.stockPortraitEpisode(); err != nil {
			return fmt.Errorf("paired episode: %w", err)
		}
	}
	if err := g.ratings(); err != nil {
		return fmt.Errorf("ratings: %w", err)
	}
	if !live {
		if err := reindex(); err != nil {
			return fmt.Errorf("indexes: %w", err)
		}
		if err := rebuildDerived(ctx, db, now, g.embyFacetRefs, postgresStaging); err != nil {
			return fmt.Errorf("rebuild: %w", err)
		}
		if err := restore(); err != nil {
			return err
		}
		if err := catalog.BackfillSQLiteStoredSearch(ctx, db, g.searchWrites); err != nil {
			return fmt.Errorf("stored search index: %w", err)
		}
		g.recordSearchWrites, g.searchWrites = false, nil
	}
	if err := g.hiddenShows(); err != nil {
		return fmt.Errorf("hidden shows: %w", err)
	}
	if err := g.fixtureViewers(s); err != nil {
		return fmt.Errorf("viewers: %w", err)
	}
	if s.PluginItems > 0 {
		if err := seedPluginLibrary(ctx, db, s.PluginItems, live, postgresStaging); err != nil {
			return fmt.Errorf("plugin library: %w", err)
		}
		// With its indexes and triggers back, write the search projection
		// and mark the index current, as a restore does, so the first start
		// does not rebuild the whole library behind the measurements.
		if err := pluginitems.BuildFixtureProjections(ctx, db); err != nil {
			return fmt.Errorf("plugin search projection: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// rebuildDerived rebuilds, from the stored rows, every table and column the
// suspended triggers keep; TestGenerateMatchesLiveTriggers proves the
// result is what the triggers write.
func rebuildDerived(ctx context.Context, db *sql.DB, now time.Time, embyFacetRefs []string, postgresStaging bool) error {
	// The live trigger uses SQLite's clock. Apply the fixture's requested
	// cutoff when it gives a different date.
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles AS t SET show_added_ts=x.ts
		FROM (SELECT s.key, COALESCE(a.ts, s.released_ts) AS ts FROM catalog_titles s
			LEFT JOIN (SELECT show_key, MAX(released_ts) AS ts FROM catalog_titles
				WHERE type='episode' AND release_known=1 AND released_ts<=? GROUP BY show_key) AS a ON a.show_key=s.key
			WHERE s.type='show') AS x
		WHERE t.key=x.key AND t.show_added_ts IS NOT x.ts`, now.Unix()); err != nil {
		return fmt.Errorf("apply fixture cutoff to show dates: %w", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return err
	}
	personSearchTerms := `UPDATE catalog_person_names SET search_terms=` + namematch.SQLiteIndexExpression("name")
	// The credit and title triggers also maintain the ranked person/title
	// pairs used to establish visibility in people search.
	personRank := []string{
		`DELETE FROM catalog_person_title_rank`,
		`INSERT INTO catalog_person_title_rank(person_tmdb,key,type,popularity)
		SELECT DISTINCT cr.person_tmdb,t.key,t.type,t.popularity
		FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
		WHERE cr.person_tmdb>0 AND t.adult=0`,
	}
	for _, q := range []string{
		// Per-series episode counts.
		`DELETE FROM catalog_show_episodes`,
		`INSERT INTO catalog_show_episodes(show_key, known)
		SELECT show_key, COUNT(*) FROM catalog_titles WHERE type='episode' AND adult=0 AND release_known=1 AND show_key<>0 GROUP BY show_key`,
		// Genre pairs (the console's genre domain).
		`DELETE FROM catalog_genre_pairs`,
		`INSERT INTO catalog_genre_pairs(a,b,key) SELECT a.genre,b.genre,a.key FROM catalog_genres a JOIN catalog_genres b ON b.key=a.key`,
		// Credited people and their search index.
		`DELETE FROM catalog_person_names`,
		`INSERT INTO catalog_person_names(person_tmdb,name,credits) SELECT person_tmdb, MAX(name), COUNT(*) FROM catalog_credits WHERE person_tmdb>0 GROUP BY person_tmdb`,
		personSearchTerms,
		`INSERT INTO catalog_person_names_fts(catalog_person_names_fts) VALUES('rebuild')`,
		personRank[0],
		personRank[1],
		`INSERT INTO catalog_alt_titles_fts(catalog_alt_titles_fts) VALUES('rebuild')`,
		// The studio vocabulary and its search index.
		`DELETE FROM catalog_studio_names`,
		`INSERT INTO catalog_studio_names(studio,titles) SELECT studio, COUNT(*) FROM catalog_studios GROUP BY studio`,
		`INSERT INTO catalog_studio_names_fts(catalog_studio_names_fts) VALUES('rebuild')`,
		`INSERT INTO catalog_titles_fts(catalog_titles_fts) VALUES('rebuild')`,
		// The popularity rank: the triggers keep only the live copy
		// (catalog 53), each movie and show ranked by its popularity.
		`DELETE FROM catalog_rank_a WHERE EXISTS (SELECT 1 FROM catalog_meta WHERE k='rank_side' AND v='a')`,
		`INSERT INTO catalog_rank_a(key, type, browsable, adult, release_known, released_ts, year, language, runtime_sec, status, rk)
		SELECT key, type, browsable, adult, CASE WHEN released_ts<>0 THEN 1 ELSE 0 END, released_ts, year, language, runtime_sec, status, -popularity FROM catalog_titles WHERE type IN ('movie','show') AND EXISTS (SELECT 1 FROM catalog_meta WHERE k='rank_side' AND v='a')`,
		`DELETE FROM catalog_rank_b WHERE EXISTS (SELECT 1 FROM catalog_meta WHERE k='rank_side' AND v='b')`,
		`INSERT INTO catalog_rank_b(key, type, browsable, adult, release_known, released_ts, year, language, runtime_sec, status, rk)
		SELECT key, type, browsable, adult, CASE WHEN released_ts<>0 THEN 1 ELSE 0 END, released_ts, year, language, runtime_sec, status, -popularity FROM catalog_titles WHERE type IN ('movie','show') AND EXISTS (SELECT 1 FROM catalog_meta WHERE k='rank_side' AND v='b')`,
		// Literal search: queue one full catch-up pass, as the migration
		// does for a populated catalogue.
		`INSERT OR REPLACE INTO catalog_short_bootstrap(kind,next_id) VALUES(0,-9223372036854775808),(1,-9223372036854775808)`,
		// Every catalogue write advances the viewer-policy generation.
		`UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`,
	} {
		// PostgreSQL generates search terms from the copied names. Keep
		// the staging FTS rebuilds so later fixture writes can update them.
		if postgresStaging && q == personSearchTerms {
			continue
		}
		// A SQLite library rebuilds the ranked pairs with its counts below
		// (RebuildLibraryCounts). Only the staging copy, whose counts leave
		// them out, builds them here; doing both built them twice.
		if !postgresStaging && slices.Contains(personRank, q) {
			continue
		}
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%.60s: %w", q, err)
		}
		// Each rebuild writes a WAL the size of its table.
		if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return err
		}
	}
	// Episodes' copy of their series' sort title.
	if err := catalog.RebuildEpisodeShowSort(ctx, db); err != nil {
		return fmt.Errorf("rebuild episode show sort: %w", err)
	}
	// Seasons' indexed latest-aired and premiere dates.
	if err := catalog.RebuildSeasonSort(ctx, db, now.Unix()); err != nil {
		return fmt.Errorf("rebuild season dates: %w", err)
	}
	if err := rebuildEmbyFacetIDs(ctx, db, embyFacetRefs); err != nil {
		return fmt.Errorf("rebuild Emby facet IDs: %w", err)
	}
	// The library totals, the dashboard tally and the per-series ratings.
	if postgresStaging {
		return catalog.RebuildPostgresStagingCounts(ctx, db, now)
	}
	return catalog.RebuildLibraryCounts(ctx, db, now)
}

func rebuildEmbyFacetIDs(ctx context.Context, db *sql.DB, refs []string) error {
	allocator, err := compactids.New(db)
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(refs, fixtureRows) {
		if _, err := allocator.CompactBatch(ctx, "emby", "facet-named", batch); err != nil {
			return err
		}
	}
	return nil
}

// setAsideIndexes drops the explicit indexes on tables (primary keys and
// unique constraints stay) and returns a function that recreates them.
// Keep catalog_titles_children for the live show-date triggers' episode lookup.
func setAsideIndexes(ctx context.Context, db *sql.DB, tables ...string) (func() error, error) {
	in := strings.TrimSuffix(strings.Repeat("?,", len(tables)), ",")
	args := make([]any, len(tables))
	for i, t := range tables {
		args[i] = t
	}
	rows, err := db.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='index' AND sql IS NOT NULL AND name<>'catalog_titles_children' AND tbl_name IN (`+in+`)`, args...)
	if err != nil {
		return nil, err
	}
	var names, defs []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			rows.Close()
			return nil, err
		}
		names, defs = append(names, name), append(defs, def)
	}
	rows.Close()
	for _, name := range names {
		if _, err := db.ExecContext(ctx, `DROP INDEX "`+name+`"`); err != nil {
			return nil, err
		}
	}
	return func() error {
		for _, def := range defs {
			if _, err := db.ExecContext(ctx, def); err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// suspendTriggers drops the triggers on tables and returns a function that
// recreates them.
func suspendTriggers(ctx context.Context, db *sql.DB, tables ...string) (func() error, error) {
	return suspendMatchingTriggers(ctx, db, "tbl_name", tables)
}

func suspendMatchingTriggers(ctx context.Context, db *sql.DB, selector string, values []string) (func() error, error) {
	return suspendSelectedTriggers(ctx, db, selector, values, nil)
}

// Selector is a column of sqlite_master chosen by the fixture writer.
func suspendSelectedTriggers(ctx context.Context, db *sql.DB, selector string, values []string, keep func(string) bool) (func() error, error) {
	in := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
	args := make([]any, len(values))
	for i, value := range values {
		args[i] = value
	}
	rows, err := db.QueryContext(ctx, "SELECT name, sql FROM sqlite_master WHERE type='trigger' AND "+selector+" IN ("+in+")", args...)
	if err != nil {
		return nil, err
	}
	var names, defs []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			rows.Close()
			return nil, err
		}
		if keep != nil && keep(name) {
			continue
		}
		names, defs = append(names, name), append(defs, def)
	}
	rows.Close()
	for _, name := range names {
		if _, err := db.ExecContext(ctx, `DROP TRIGGER "`+name+`"`); err != nil {
			return nil, err
		}
	}
	return func() error {
		for _, def := range defs {
			if _, err := db.ExecContext(ctx, def); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

type generator struct {
	ctx   context.Context
	db    *sql.DB
	rng   *rand.Rand
	now   time.Time
	sweep bool

	tx      *sql.Tx
	pending int
	flushes int
	batches map[string]*pendingInsert
	order   []*pendingInsert // batches in first-use order: titles first
	movies  []core.RatingKey
	shows   []core.RatingKey
	eps     []core.RatingKey
	showEps []int // where each opened series' episodes start in eps

	seenEmbyFacets map[string]bool // set only when the catalogue triggers are suspended
	embyFacetRefs  []string
	// Set while the search triggers are suspended.
	recordSearchWrites bool
	searchWrites       []catalog.StoredSearchWrite

	creditRNG     *rand.Rand
	sharedCredits int
	people        personDeck
	used          map[int32]bool // people already credited on the current title
	keywordPool   *rand.Zipf
	studioPool    *rand.Zipf
	franchises    int
	franchise     map[int]string
}

func (g *generator) resetRandom(seed uint64) {
	g.rng = rand.New(rand.NewPCG(42, seed))
	// TMDB's keyword and company vocabularies, as LongTailTMDB draws them.
	g.keywordPool = rand.NewZipf(g.rng, 1.05, 1, 30_000)
	g.studioPool = rand.NewZipf(g.rng, 1.05, 1, 40_000)
}

// Rows are written as multi-row INSERTs of fixtureRows rows, committed
// every fixtureBatch rows.
const (
	fixtureBatch = 20000
	fixtureRows  = 100
)

type pendingInsert struct {
	table, cols string
	width, rows int
	args        []any
}

// insert queues one row for table(cols); args must match cols.
func (g *generator) insert(table, cols string, args ...any) error {
	key := table + "(" + cols + ")"
	b := g.batches[key]
	if b == nil {
		if g.batches == nil {
			g.batches = map[string]*pendingInsert{}
		}
		b = &pendingInsert{table: table, cols: cols, width: len(args)}
		g.batches[key] = b
		g.order = append(g.order, b)
	}
	b.args = append(b.args, args...)
	b.rows++
	g.pending++
	if b.rows >= fixtureRows {
		if err := g.write(b); err != nil {
			return err
		}
	}
	if g.pending >= fixtureBatch {
		return g.flush()
	}
	return nil
}

func (g *generator) write(b *pendingInsert) error {
	if b.rows == 0 {
		return nil
	}
	if b.table != "catalog_titles" {
		// As the catalogue writes: a title before its detail rows.
		for _, t := range g.order {
			if t.table == "catalog_titles" && t != b {
				if err := g.write(t); err != nil {
					return err
				}
			}
		}
	}
	if g.tx == nil {
		tx, err := g.db.BeginTx(g.ctx, nil)
		if err != nil {
			return err
		}
		g.tx = tx
	}
	tuple := "(" + strings.TrimSuffix(strings.Repeat("?,", b.width), ",") + ")"
	q := "INSERT INTO " + b.table + "(" + b.cols + ") VALUES " + strings.TrimSuffix(strings.Repeat(tuple+",", b.rows), ",")
	if _, err := g.tx.ExecContext(g.ctx, q, b.args...); err != nil {
		g.tx.Rollback()
		g.tx = nil
		return err
	}
	if g.seenEmbyFacets != nil {
		g.recordEmbyFacets(b)
	}
	if g.recordSearchWrites {
		g.recordSearchWrite(b)
	}
	b.args, b.rows = b.args[:0], 0
	return nil
}

// Live triggers allocate on the first insert of each reference. Batches for
// different tables flush independently, so record the order here at the write.
func (g *generator) recordEmbyFacets(b *pendingInsert) {
	var prefixes []string
	switch b.table {
	case "catalog_genres":
		// SQLite runs the newer MusicGenre trigger before the Genre trigger
		// on each inserted row. Both draw from the same counter.
		prefixes = []string{"musicgenre:", "genre:"}
	case "catalog_studios":
		prefixes = []string{"studio:"}
	case "catalog_keywords":
		prefixes = []string{"tag:"}
	default:
		return
	}
	// These batches write (key, value) for each fact.
	for row := 0; row < b.rows; row++ {
		value := b.args[row*b.width+1].(string)
		if value == "" {
			continue
		}
		for _, prefix := range prefixes {
			ref := prefix + value
			if g.seenEmbyFacets[ref] {
				continue
			}
			g.seenEmbyFacets[ref] = true
			g.embyFacetRefs = append(g.embyFacetRefs, ref)
		}
	}
}

// The live search triggers number a title's names as its rows are
// written; record that order for the bulk backfill.
func (g *generator) recordSearchWrite(b *pendingInsert) {
	alternate := b.table == "catalog_alt_titles"
	if b.table != "catalog_titles" && !alternate {
		return
	}
	cols := strings.Split(b.cols, ",")
	keyCol, titleCol := slices.Index(cols, "key"), slices.Index(cols, "title")
	for row := 0; row < b.rows; row++ {
		vals := b.args[row*b.width : (row+1)*b.width]
		w := catalog.StoredSearchWrite{Key: core.RatingKey(vals[keyCol].(int64)), Alternate: alternate}
		if alternate {
			w.Title = vals[titleCol].(string)
		}
		g.searchWrites = append(g.searchWrites, w)
	}
}

func (g *generator) flush() error {
	g.pending = 0
	for _, b := range g.order {
		if err := g.write(b); err != nil {
			return err
		}
	}
	if g.tx == nil {
		return nil
	}
	err := g.tx.Commit()
	g.tx = nil
	if err != nil {
		return err
	}
	// store opens SQLite with automatic checkpoints off (the server runs a
	// background checkpointer); without one the WAL grows by gigabytes and
	// every later statement slows down.
	g.flushes++
	if g.flushes%5 == 0 {
		_, err = g.db.ExecContext(g.ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return err
}

const titleCols = `key,type,tmdb_id,imdb,tvdb,show_key,show_tmdb,show_title,season_title,season,episode,title,original_title,sort_title,tagline,summary,year,released_ts,primary_released_ts,last_air_ts,runtime_sec,status,language,content_rating,content_rating_source,rating,vote_count,popularity,poster,backdrop,logo,collection_id,collection_name,child_count,leaf_count,browsable,added_at,fetched_at,detail,detail_at,year_source`

// fixtureSyllables build made-up words, so a substring search matches about
// as sparsely as on a real catalogue; one title in fifty carries a common
// English word.
var fixtureSyllables = []string{"ka", "lo", "mi", "ren", "tas", "vo", "qui", "ber", "dan", "el", "fy", "gor", "hu", "ix", "jen", "kel", "mor", "nu", "ost", "pra", "ru", "sel", "tor", "ul", "vek", "wa", "xen", "yo", "zar", "bri"}

func (g *generator) word() string {
	var b strings.Builder
	for range 2 + g.rng.IntN(2) {
		b.WriteString(fixtureSyllables[g.rng.IntN(len(fixtureSyllables))])
	}
	w := b.String()
	return strings.ToUpper(w[:1]) + w[1:]
}

func (g *generator) name(n int) string {
	first := g.word()
	if g.rng.IntN(50) == 0 {
		first = fixtureWords[g.rng.IntN(len(fixtureWords))]
	}
	return first + " " + g.word() + fmt.Sprintf(" %d", n)
}

func (g *generator) released() time.Time {
	// Spread over 1950 to last month. One draw of a fraction, whatever the
	// span: Int64N(span) rejects and redraws a span-dependent share of
	// values, so the generation time would shift every later draw and the
	// same scale would build a different library on each run.
	span := g.now.AddDate(0, -1, 0).Sub(time.Date(1950, 1, 1, 0, 0, 0, 0, time.UTC))
	return time.Date(1950, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(g.rng.Float64() * float64(span)))
}

func (g *generator) titles(s Scale) error {
	fresh := g.now.Unix()
	commonMovies := s.Movies / max(s.SweepFactor, 1)
	commonShows := s.Shows / max(s.SweepFactor, 1)
	sweep := s.SweepFactor > 0
	// Keep the common title and date windows in front of the additional
	// catalogue. Search still sees the generated display names and facets.
	window := func(title string, added int64, n, common int) (string, int64) {
		sortTitle := strings.ToLower(title)
		if !sweep {
			return sortTitle, added
		}
		if n > common {
			sortTitle = "zzzz " + sortTitle
		}
		return sortTitle, fresh - int64(n)*60
	}
	for i := 1; i <= s.Movies; i++ {
		key := core.MovieKey(int64(i))
		title := g.name(i)
		rel := g.released()
		sh := g.shape(core.TypeMovie)
		if sweep && i == SweepAnchorMovie {
			sh.Cast, sh.Directors, sh.Writers, sh.Crew, sh.CrowdRecs = 8, 1, 2, 2, 12
			title = "Aaa Sweep Feature"
		}
		// Both gate scales need a full second Recently Added page, including
		// for the PG viewer. These movies reached digital just before the
		// fixture clock, in the same order in both libraries.
		stockRecent := s.HasSharedCatalogue() && i >= SweepAnchorMovie && i < SweepAnchorMovie+96
		homeReleased := rel.AddDate(0, 0, 42)
		if stockRecent {
			homeReleased = g.now.Add(-time.Duration(i-SweepAnchorMovie+1) * time.Minute)
			rel = homeReleased.AddDate(0, 0, -1)
		}
		sortTitle, added := window(title, rel.Unix(), i, commonMovies)
		if sweep && i == SweepAnchorMovie {
			sortTitle = "000 sweep feature"
		}
		tagline, logo := "", ""
		if sh.Tier >= 0.5 {
			tagline = "A synthetic tagline."
		}
		if sh.Logo {
			logo = "/l.png"
		}
		franchise, collection := 0, ""
		if sh.Collection {
			pool, first := g.franchises, 1
			if s.HasSharedCatalogue() {
				pool = max(1, s.sharedMovies/40)
				if i > s.sharedMovies {
					first, pool = pool+1, max(1, g.franchises-pool)
				}
			}
			if sweep {
				// A larger library holds more franchises, not larger
				// ones: the movies past the common library fill
				// franchises of their own, so every common franchise
				// keeps its members at each gate scale.
				common := max(1, commonMovies/40)
				first, pool = 1, common
				if i > commonMovies {
					first, pool = common+1, max(1, g.franchises-common)
				}
			}
			franchise = first + g.rng.IntN(pool)
			collection = g.franchiseName(franchise)
		}
		runtime := 5400 + g.rng.IntN(3600)
		rating := []string{"G", "PG", "PG-13", "R"}[g.rng.IntN(4)]
		if stockRecent {
			rating = "PG"
		}
		if err := g.insert("catalog_titles", titleCols, int64(key), "movie", i, fmt.Sprintf("tt%07d", i), 0, 0, 0, "", "", 0, 0, title, title, sortTitle, tagline, "A synthetic film.", rel.Year(), rel.Unix(), rel.Unix(), 0, runtime, "Released", "en",
			rating, "tmdb:US:3", sh.Rating, sh.Votes, sh.Popularity, "/p.jpg", "/b.jpg", logo, franchise, collection, 0, 0, 1, added, fresh, 1, fresh, "primary"); err != nil {
			return err
		}
		g.movies = append(g.movies, key)
		if err := g.details(key, sh, title); err != nil {
			return err
		}
		if s.HasSharedCatalogue() && i <= min(s.sharedMovies, 64) {
			if err := g.sharedFilmographyCredit(key); err != nil {
				return err
			}
		}
		if s.HasSharedCatalogue() && i == s.sharedMovies {
			g.sharedCredits = len(g.people.dealt)
		}
		// The home media release was checked. Most movies reached home
		// media six weeks after the cinema.
		if err := g.insert("catalog_home_release", "key,checked,earliest_ts,fallback_admitted,attempted_at", int64(key), 1, homeReleased.Unix(), 0, fresh); err != nil {
			return err
		}
	}
	if s.HasSharedCatalogue() {
		g.resetRandom(43)
	}
	for i := 1; i <= s.Shows; i++ {
		// One series' shape must not depend on whether earlier series
		// already have their episodes mirrored at this scale.
		if sweep {
			g.resetRandom(splitmix(uint64(i)))
		}
		id := int64(i)
		key := core.ShowKey(id)
		title := g.name(i)
		if (s.HasSharedCatalogue() || sweep) && i%8 == 1 {
			// The gate and the route sweep search for Star. Stock successful
			// series search pages at both sizes while the term's match set
			// still grows. Without this the small sweep fixture holds no
			// Star series and only the large one renders a series hub.
			title = fixtureWords[0] + " " + title
		}
		rel := g.released()
		sh := g.shape(core.TypeShow)
		sortTitle, added := window(title, rel.Unix(), i, commonShows)
		leaves := s.SeasonsPerShow * s.EpisodesPerSeason
		last := rel.AddDate(0, 0, 7*max(0, leaves-1))
		if err := g.insert("catalog_titles", titleCols, int64(key), "show", i, fmt.Sprintf("tt9%06d", i), 70000+i, 0, 0, "", "", 0, 0, title, title, sortTitle, "", "A synthetic series.", rel.Year(), rel.Unix(), 0, last.Unix(), 2700, "Ended", "en",
			[]string{"TV-G", "TV-PG", "TV-14", "TV-MA"}[g.rng.IntN(4)], "tmdb:US", sh.Rating, sh.Votes, sh.Popularity, "/p.jpg", "/b.jpg", "", 0, "", s.SeasonsPerShow, leaves, 1, added, fresh, 1, fresh, ""); err != nil {
			return err
		}
		g.shows = append(g.shows, key)
		if err := g.details(key, sh, title); err != nil {
			return err
		}
		if s.HasSharedCatalogue() && i <= min(s.sharedShows, 32) {
			if err := g.sharedFilmographyCredit(key); err != nil {
				return err
			}
		}
		day := rel
		opened := s.EpisodeShows == 0 || i <= s.EpisodeShows
		if opened {
			g.showEps = append(g.showEps, len(g.eps))
		}
		for season := 1; season <= s.SeasonsPerShow; season++ {
			skey := core.SeasonKey(id, season)
			stitle := fmt.Sprintf("Season %d", season)
			if err := g.insert("catalog_titles", titleCols, int64(skey), "season", i, "", 0, int64(key), id, title, stitle, season, 0, stitle, stitle, strings.ToLower(stitle), "", "", day.Year(), day.Unix(), 0, 0, 0, "", "en", "", "", 0, 0, 0, "/s.jpg", "", "", 0, "", s.EpisodesPerSeason, s.EpisodesPerSeason, 0, day.Unix(), fresh, 1, fresh, ""); err != nil {
				return err
			}
			for ep := 1; opened && ep <= s.EpisodesPerSeason; ep++ {
				ekey := core.EpisodeKey(id, season, ep)
				etitle := fmt.Sprintf("Episode %d", ep)
				episodeAdded := day.Unix()
				if sweep {
					ordinal := (i-1)*leaves + (season-1)*s.EpisodesPerSeason + ep
					episodeAdded = fresh - int64(ordinal)*60
				}
				if err := g.insert("catalog_titles", titleCols, int64(ekey), "episode", i, fmt.Sprintf("tt8%03d%02d%02d", i%1000, season, ep), 0, int64(key), id, title, stitle, season, ep, etitle, etitle, strings.ToLower(etitle), "", "", day.Year(), day.Unix(), 0, 0, 2700, "", "en", "", "", 0, 0, 0, "", "", "", 0, "", 0, 0, 0, episodeAdded, fresh, 1, fresh, ""); err != nil {
					return err
				}
				g.eps = append(g.eps, ekey)
				if err := g.details(ekey, g.shape(core.TypeEpisode), etitle); err != nil {
					return err
				}
				day = day.AddDate(0, 0, 7)
			}
		}
	}
	if err := g.franchiseRows(); err != nil {
		return err
	}
	return g.flush()
}

func (g *generator) stockPortraitEpisode() error {
	key := PairedPortraitEpisode()
	tx, err := g.db.BeginTx(g.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(g.ctx, `UPDATE catalog_titles SET content_rating='TV-PG' WHERE key=?`, int64(key.Parent().Parent())); err != nil {
		return err
	}
	if _, err := tx.ExecContext(g.ctx, `DELETE FROM catalog_credits WHERE key=?`, int64(key)); err != nil {
		return err
	}
	for n, name := range []string{"Fixture Guest Actor", "Fixture Lead Actor"} {
		if _, err := tx.ExecContext(g.ctx, `INSERT INTO catalog_credits (key,person_tmdb,name,role,kind,ord,thumb) VALUES (?,?,?,'Actor','cast',?,'/p.jpg')`,
			int64(key), int64(sharedFilmographyPerson+2+n), name, n); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (g *generator) sharedFilmographyCredit(key core.RatingKey) error {
	return g.insert("catalog_credits", "key,person_tmdb,name,role,kind,ord,thumb",
		int64(key), int64(sharedFilmographyPerson), "Fixture Performer", "Actor", "cast", 30, "")
}

// franchiseName names franchise id, as TMDB's collection does.
func (g *generator) franchiseName(id int) string {
	if g.franchise == nil {
		g.franchise = map[int]string{}
	}
	name, ok := g.franchise[id]
	if !ok {
		name = madeUpWord(splitmix(uint64(id))) + " Collection"
		g.franchise[id] = name
	}
	return name
}

// franchiseRows stores every franchise a movie belongs to, as the mirror's
// collection fetch does.
func (g *generator) franchiseRows() error {
	ids := make([]int, 0, len(g.franchise))
	for id := range g.franchise {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := g.insert("catalog_collections", "tmdb_id,name,summary,poster,backdrop,fetched_at", id, g.franchise[id], "A synthetic franchise.", "/c.jpg", "/cb.jpg", g.now.Unix()); err != nil {
			return err
		}
	}
	return nil
}

// The library gets larger while the household's history, favorites and
// playlists still reference the same catalogue IDs at each size.
func (g *generator) fixtureViewers(s Scale) error {
	if !s.HasSharedCatalogue() {
		return g.viewers(s)
	}
	g.resetRandom(45)
	g.movies = g.movies[:s.sharedMovies]
	g.shows = g.shows[:s.sharedShows]
	g.showEps = g.showEps[:min(len(g.showEps), s.sharedShows)]
	g.eps = g.eps[:len(g.showEps)*s.SeasonsPerShow*s.EpisodesPerSeason]
	return g.viewers(s)
}

func (g *generator) viewers(s Scale) error {
	now := g.now.Unix()
	for v := 0; v <= s.Viewers; v++ {
		owner := 0
		name := fmt.Sprintf("viewer%02d", v)
		if v == 0 {
			owner, name = 1, "owner"
		}
		if err := g.flush(); err != nil {
			return err
		}
		var id int64
		if err := g.db.QueryRowContext(g.ctx, `INSERT INTO auth_users(username,title,is_owner,origin,active,created_at,updated_at) VALUES(?,?,?,?,1,?,?) RETURNING id`, name, name, owner, "local", now, now).Scan(&id); err != nil {
			return err
		}
		if v == RestrictedViewer {
			if err := g.restrict(id, now, s.PluginItems > 0); err != nil {
				return err
			}
		}
		if err := g.recommendations(id); err != nil {
			return err
		}
		history := s
		if s.SweepFactor > 0 {
			history.HistoryPerViewer = sweepViewerShare(s.HistoryPerViewer, s, v)
			history.InProgressPerViewer = sweepViewerShare(s.InProgressPerViewer, s, v)
		}
		if err := g.history(id, history, v == 0 && s.SweepFactor > 0); err != nil {
			return err
		}
		if err := g.playlists(id, s, v == 0 && g.sweep); err != nil {
			return err
		}
		if err := g.favorites(id); err != nil {
			return err
		}
	}
	return g.flush()
}

// The sweep starts with an owner and two additional viewers. Keep one
// third of the activity on the account used to measure requests and
// distribute the remainder exactly over the other viewers.
func sweepViewerShare(base int, s Scale, viewer int) int {
	owner := base * s.SweepFactor
	if viewer == 0 {
		return owner
	}
	share := 2 * owner / s.Viewers
	if viewer <= 2*owner%s.Viewers {
		share++
	}
	return share
}

// recommendations gives both library scales the same household activity.
// Searches and title hydration must depend on observed exposure, not the
// number of movies in the fixture.
func (g *generator) recommendations(viewer int64) error {
	const titlesPerRow = 18
	movies := g.movies[:min(500, len(g.movies))]
	if len(movies) == 0 {
		return nil
	}
	kinds := []string{personalize.KindTop10, personalize.KindNewThisWeek, personalize.KindBecause, personalize.KindHiddenGems, personalize.KindTrending}
	apps := []string{"plex", "vela"}
	for offset := range 90 {
		when := g.now.AddDate(0, 0, -offset)
		day := when.Year()*10000 + int(when.Month())*100 + when.Day()
		starts, attributed := 3, 0
		for kindIndex, kind := range kinds {
			for appIndex, app := range apps {
				play, completed, watched := 0, 0, 0
				if (offset+kindIndex+appIndex+int(viewer))%5 == 0 {
					play, completed, watched = 1, offset%2, 40*60*1000
					attributed++
					starts++
				}
				if err := g.insert("personalize_recommendation_days", "day,kind,user_id,hub_id,app,title,position,play_id,completed,watched_ms",
					day, kind, viewer, "fixture."+kind, app, kind, kindIndex+1, play, completed, watched); err != nil {
					return err
				}
			}
			// The two apps delivered the same titles. Their play slots are
			// staggered so at most one of the two converted this day.
			for index := range min(titlesPerRow, len(movies)) {
				key := movies[(offset*titlesPerRow+kindIndex*37+index)%len(movies)]
				played := 0
				if index < len(apps) && (offset+kindIndex+index+int(viewer))%5 == 0 {
					played = 1
				}
				if err := g.insert("personalize_recommendation_titles", "kind,day,user_id,item_key,impressions,plays",
					kind, day, viewer, int64(key), len(apps), played); err != nil {
					return err
				}
			}
		}
		if err := g.insert("personalize_recommendation_starts", "day,user_id,starts,attributed", day, viewer, starts, attributed); err != nil {
			return err
		}
	}
	return nil
}

// ratings finishes what the catalogue derives: seasons and episodes take
// their series' rating, and every rated title stores its rank, which the
// rating-cap SQL compares.
func (g *generator) ratings() error {
	if err := g.flush(); err != nil {
		return err
	}
	if _, err := g.db.ExecContext(g.ctx, `UPDATE catalog_titles SET content_rating=(SELECT s.content_rating FROM catalog_titles s WHERE s.key=catalog_titles.show_key)
		WHERE type IN ('season','episode') AND content_rating=''`); err != nil {
		return err
	}
	// Every rated title's rank, in one pass over the titles.
	var cases strings.Builder
	var args []any
	for _, r := range []string{"G", "PG", "PG-13", "R", "TV-G", "TV-PG", "TV-14", "TV-MA"} {
		cases.WriteString(" WHEN ? THEN ?")
		args = append(args, r, int(contentrating.LevelOf(r)))
	}
	if _, err := g.db.ExecContext(g.ctx, `UPDATE catalog_titles SET content_rating_rank=CASE content_rating`+cases.String()+` END WHERE content_rating IN ('G','PG','PG-13','R','TV-G','TV-PG','TV-14','TV-MA')`, args...); err != nil {
		return err
	}
	return nil
}

// hiddenShowEvery is the share of shows the owner labels "Hidden", the label
// RestrictedViewer's television share filter excludes. It scales with the
// library, as the plugin library's "Featured Clips" share does.
const hiddenShowEvery = 125

// hiddenShows labels every hiddenShowEvery-th show, and at least one, with
// the owner tag the restricted share filter excludes. Owner tags keep their
// triggers on, as when the owner tags titles in the console.
func (g *generator) hiddenShows() error {
	if len(g.shows) == 0 {
		return nil
	}
	var values []string
	var args []any
	for i := hiddenShowEvery - 1; i < len(g.shows); i += hiddenShowEvery {
		values, args = append(values, "(?,'hidden')"), append(args, int64(g.shows[i]))
	}
	if len(values) == 0 {
		values, args = append(values, "(?,'hidden')"), append(args, int64(g.shows[len(g.shows)-1]))
	}
	_, err := g.db.ExecContext(g.ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES `+strings.Join(values, ","), args...)
	return err
}

// RestrictedViewer is the fixture viewer with a rating cap and a plex.tv
// share filter, so restricted listings are measured on a full library.
const RestrictedViewer = 2

func (g *generator) restrict(user, now int64, pluginShelves bool) error {
	if _, err := g.db.ExecContext(g.ctx, `UPDATE auth_users SET max_content_rating='TV-14' WHERE id=?`, user); err != nil {
		return err
	}
	movies := "contentRating!=NC-17"
	if pluginShelves {
		movies += "|label=Featured%20Clips"
	}
	payload := fmt.Sprintf(`{"filterMovies":%q,"filterTelevision":"contentRating!=TV-MA%%2CNC-17|label!=Hidden","hasSettings":true}`, movies)
	_, err := g.db.ExecContext(g.ctx, `INSERT INTO auth_plex_defaults(user_id,plex_id,payload,updated_at) VALUES(?,?,?,?)`, user, 9000+user, payload, now)
	return err
}

// A viewer's history is drawn from a taste of a fixed size, whatever the
// library's: up to 8000 movies and the episodes of up to 300 series. A
// heavy viewer watches a few hundred series, not a share of the catalogue,
// so the household stays the same when only the library grows.
const (
	tasteMovies = 8000
	tasteShows  = 300
)

func (g *generator) taste(s Scale) (movies, eps []core.RatingKey) {
	moviePool, showPool := len(g.movies), len(g.showEps)
	if s.SweepFactor > 0 {
		// Additional catalogue rows leave the shared household's tastes
		// intact. The number of events sampled from this pool still grows.
		moviePool = s.Movies / s.SweepFactor
		showPool = min(showPool, s.Shows/s.SweepFactor)
		if s.EpisodeShows > 0 {
			showPool = min(showPool, s.EpisodeShows/s.SweepFactor)
		}
	}
	for _, i := range g.rng.Perm(moviePool)[:min(tasteMovies, moviePool)] {
		movies = append(movies, g.movies[i])
	}
	if per := s.SeasonsPerShow * s.EpisodesPerSeason; per > 0 {
		for _, i := range g.rng.Perm(showPool)[:min(tasteShows, showPool)] {
			eps = append(eps, g.eps[g.showEps[i]:g.showEps[i]+per]...)
		}
	}
	return movies, eps
}

func (g *generator) history(user int64, s Scale, sweepOwner bool) error {
	if s.SweepFactor > 0 {
		// Restart the viewer's stream independently of how many movies,
		// episodes and other viewers the generator has already processed.
		g.resetRandom(splitmix(uint64(user)))
	}
	seen := map[core.RatingKey]bool{}
	var recent, progress []core.RatingKey
	commonEvents := s.HistoryPerViewer
	if sweepOwner {
		commonEvents /= s.SweepFactor
		// Give the measured viewer the same taste and recent history on
		// both catalogues. Additional events are older repeat plays, so
		// scaling event volume does not also change the viewer's Home rows.
		g.resetRandom(45)
		for n := range 48 {
			recent = append(recent, sweepMovieOrEpisodeKey(n, 200, 1))
			progress = append(progress, sweepMovieOrEpisodeKey(n, 300, 25))
			seen[progress[n]] = true
		}
	}
	movies, eps := g.taste(s)
	pick := func() core.RatingKey {
		if len(eps) > 0 && g.rng.IntN(2) == 0 {
			return eps[g.rng.IntN(len(eps))]
		}
		return movies[g.rng.IntN(len(movies))]
	}
	// State times are Unix nanoseconds, as internal/state writes them.
	now := g.now.UnixNano()
	span := int64(2 * 365 * 24 * time.Hour)
	var commonKeys []core.RatingKey
	for i := 0; i < s.HistoryPerViewer; i++ {
		key := pick()
		at := now - g.rng.Int64N(span)
		if sweepOwner {
			at -= int64(7 * 24 * time.Hour)
			if i < len(recent) {
				key = recent[i]
				at = now - int64(i+1)*int64(time.Hour)
			}
			if i < commonEvents {
				commonKeys = append(commonKeys, key)
			} else {
				key = commonKeys[(i-commonEvents)%len(commonKeys)]
				at -= span
			}
		}
		viewType := 1
		if s.SweepFactor > 0 && i%4 != 3 {
			viewType = 0 // ordinary completed playback
		}
		if err := g.insert("state_history", "user_id,rating_key,viewed_at,completed,view_type", user, int64(key), at, 1, viewType); err != nil {
			return err
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if err := g.insert("state_watch", "user_id,rating_key,duration_ns,view_count,counted,last_viewed_at,updated_at,watch_at", user, int64(key), int64(45*time.Minute), 1, 1, at, at, at); err != nil {
			return err
		}
	}
	if sweepOwner {
		for i, key := range progress {
			at := now - int64(i+1)*int64(time.Minute)
			if err := g.insert("state_watch", "user_id,rating_key,view_offset_ns,duration_ns,view_count,last_viewed_at,updated_at,watch_at", user, int64(key), int64(20*time.Minute), int64(45*time.Minute), 0, at, at, at); err != nil {
				return err
			}
		}
		return nil
	}
	for i := 0; i < s.InProgressPerViewer; i++ {
		key := pick()
		if seen[key] {
			continue
		}
		seen[key] = true
		at := now - g.rng.Int64N(int64(30*24*time.Hour))
		if err := g.insert("state_watch", "user_id,rating_key,view_offset_ns,duration_ns,view_count,last_viewed_at,updated_at,watch_at", user, int64(key), int64(20*time.Minute), int64(45*time.Minute), 0, at, at, at); err != nil {
			return err
		}
	}
	return nil
}

// Alternate movies and episodes across distinct series in the measured
// viewer's newest history and Continue Watching windows.
func sweepMovieOrEpisodeKey(n, movieStart, showStart int) core.RatingKey {
	if n%2 == 0 {
		return core.MovieKey(int64(movieStart + n/2))
	}
	return core.EpisodeKey(int64(showStart+n/2), 1, 1)
}

// favorites gives the viewer 50 favourite titles and 5 favourite people,
// newest first as favorites.Service orders them.
func (g *generator) favorites(user int64) error {
	var n int
	if err := g.db.QueryRowContext(g.ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name='favorites_items'`).Scan(&n); err != nil || n == 0 {
		return err // a test database without the favourites migration
	}
	now := g.now.UnixNano()
	people := g.people.dealt
	if g.sharedCredits > 0 {
		people = people[:g.sharedCredits]
	}
	seen := map[string]bool{}
	for i := range 55 {
		kind, subject, role := "title", "", ""
		if i < 50 {
			key := g.movies[g.rng.IntN(len(g.movies))]
			role = string(core.TypeMovie)
			if len(g.shows) > 0 && i%4 == 0 {
				key = g.shows[g.rng.IntN(len(g.shows))]
				role = string(core.TypeShow)
			}
			subject = key.String()
		} else if len(people) > 0 {
			kind, subject = "person", strconv.Itoa(int(people[g.rng.IntN(len(people))]))
		}
		if subject == "" || seen[kind+subject] {
			continue
		}
		seen[kind+subject] = true
		if err := g.insert("favorites_items", "viewer_id,kind,subject_id,added_at,sort_order,role", user, kind, subject, now-int64(i)*int64(time.Hour), 0, role); err != nil {
			return err
		}
	}
	return nil
}

// fixturePlaylists are each viewer's playlists by size: a short list, a
// marathon and one that holds a sizeable part of the library.
var fixturePlaylists = []int{40, 600, 3000}

func (g *generator) playlists(user int64, scale Scale, sweepOwner bool) error {
	now := g.now.UnixNano()
	rng, movies, episodes := g.rng, g.movies, g.eps
	if sweepOwner {
		rng = rand.New(rand.NewPCG(42, 45))
		movies = movies[SweepAnchorMovie-1 : scale.Movies/scale.SweepFactor]
		episodes = episodes[:len(episodes)/scale.SweepFactor]
	}
	for i, n := range fixturePlaylists {
		if err := g.flush(); err != nil {
			return err
		}
		var id int64
		if err := g.db.QueryRowContext(g.ctx, `INSERT INTO state_playlists(user_id,title,smart,updated_at,added_at,guid) VALUES(?,?,0,?,?,?) RETURNING id`,
			user, fmt.Sprintf("Playlist %d", i+1), now, now, fmt.Sprintf("perf-playlist-%d-%d", user, i)).Scan(&id); err != nil {
			return err
		}
		for pos := range n {
			key := movies[rng.IntN(len(movies))]
			if len(episodes) > 0 && pos%3 == 0 {
				key = episodes[rng.IntN(len(episodes))]
			}
			if err := g.insert("state_playlist_items", "playlist_id,position,rating_key", id, pos, int64(key)); err != nil {
				return err
			}
		}
	}
	return g.flush()
}
