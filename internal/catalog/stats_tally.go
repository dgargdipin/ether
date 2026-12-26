package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The owner dashboard shows how many movies, series, seasons, episodes and
// franchises the mirror holds, how many movies and series are browsable,
// how far the home-release check has got and how many movie years are still
// to correct. Counted directly, each walked every title of its type (the
// home-release split also joined every movie to its check): seconds on a
// large library, for every cache miss of every dashboard.
//
// catalog_stats_tally keeps those numbers instead, per (kind, browsable,
// home, year_pending):
//
//   - kind is the title's type, or statsCollectionsKind for a franchise row
//     of catalog_collections;
//   - browsable is the title's stored flag (0 for a franchise);
//   - home is, for a movie that is not adult and has a known release, its
//     home-release check state (catalog_home_release.checked, 0 without a
//     row), and -1 for everything else;
//   - year_pending is 1 for a movie whose year is still to correct
//     (year_source='').
//
// Writers emit signed deltas in the writing transaction. SQLite folds
// them immediately; PostgreSQL appends them for the background fold to
// avoid contention on the shared tally rows. A read sums the tally and
// any pending deltas in one statement.
//
// Only the home-release split reads the clock (a movie counts once it is
// released by now). The tally holds every known release; the read takes
// back, in the same statement, the movies dated after now, a short range of
// catalog_plex_shelf_order (type, released_ts) that follows upcoming
// releases, not the library.

// statsCollectionsKind is the tally kind of catalog_collections rows. No
// title type contains a space.
const statsCollectionsKind = "franchise row"

// statsHomeEligible is the home-release check's population: movies that are
// not adult and have a known release. alias is "NEW.", "OLD." or "t.".
func statsHomeEligible(a string) string {
	return a + "type='movie' AND " + a + "adult=0 AND " + a + "release_known=1"
}

// statsHomeSQL is a title's home dimension.
func statsHomeSQL(a string) string {
	return `CASE WHEN ` + statsHomeEligible(a) + ` THEN COALESCE((SELECT h.checked FROM catalog_home_release h WHERE h.key=` + a + `key),0) ELSE -1 END`
}

// statsYearSQL is a title's year_pending dimension.
func statsYearSQL(a string) string {
	return `CASE WHEN ` + a + `type='movie' AND ` + a + `year_source='' THEN 1 ELSE 0 END`
}

// SQLite already serializes writers, so fold every committed delta in its
// originating transaction. PostgreSQL keeps its append-only write path to
// avoid having unrelated catalogue writers contend on a handful of rows.
func init() {
	const component = "catalog_stats_sqlite_fold"
	store.RegisterAfter(component, "catalog")
	const fold = `
CREATE TRIGGER catalog_stats_tally_sqlite_fold AFTER INSERT ON catalog_stats_tally_delta BEGIN
 INSERT INTO catalog_stats_tally(kind,browsable,home,year_pending,n)
 VALUES(NEW.kind,NEW.browsable,NEW.home,NEW.year_pending,NEW.d)
 ON CONFLICT(kind,browsable,home,year_pending) DO UPDATE SET n=catalog_stats_tally.n+excluded.n;
 DELETE FROM catalog_stats_tally
 WHERE kind=NEW.kind AND browsable=NEW.browsable AND home=NEW.home AND year_pending=NEW.year_pending AND n=0;
 DELETE FROM catalog_stats_tally_delta WHERE id=NEW.id;
END;`
	// Deltas written before the fold trigger are folded after the server
	// listens, in chunks. Readers sum the tally and the deltas, so they read
	// the same numbers before, during and after.
	store.Register(component, 1, fold+store.BackfillPending(component+"_backfill"))
	store.RegisterDialect(component, 1, store.Postgres, "")
	store.RegisterBackfill(component+"_backfill", component, 1, foldStatsDeltas, nil)
	// Existing SQLite databases can have empty buckets but no pending
	// deltas, so the background fold would never visit those buckets.
	store.Register(component, 2, `
DELETE FROM catalog_stats_tally WHERE n=0;
DROP TRIGGER catalog_stats_tally_sqlite_fold;
`+fold)
	store.RegisterDialect(component, 2, store.Postgres, "")
}

// statsDeltaRows is the most deltas one chunk folds.
const statsDeltaRows = 5000

func foldStatsDeltas(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "catalog_stats_tally_delta", "", "id", cursor, statsDeltaRows)
	if err != nil {
		return "", false, err
	}
	for _, statement := range []string{
		`INSERT INTO catalog_stats_tally(kind,browsable,home,year_pending,n)
 SELECT kind,browsable,home,year_pending,SUM(d) FROM catalog_stats_tally_delta WHERE ` + r.Where + `
 GROUP BY kind,browsable,home,year_pending
 ON CONFLICT(kind,browsable,home,year_pending) DO UPDATE SET n=catalog_stats_tally.n+excluded.n`,
		`DELETE FROM catalog_stats_tally_delta WHERE ` + r.Where,
	} {
		if _, err := tx.ExecContext(ctx, statement, r.Args...); err != nil {
			return "", false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_stats_tally WHERE n=0`); err != nil {
		return "", false, err
	}
	return r.Next, r.Last, nil
}

func statsBackfill(d store.Dialect) string {
	from, home := "catalog_titles t", statsHomeSQL("t.")
	if d == store.Postgres {
		from += " LEFT JOIN catalog_home_release h ON h.key=t.key AND (" + statsHomeEligible("t.") + ")"
		home = "CASE WHEN " + statsHomeEligible("t.") + " THEN COALESCE(h.checked,0) ELSE -1 END"
	}
	return `
INSERT INTO catalog_stats_tally(kind,browsable,home,year_pending,n)
 SELECT kind,browsable,home,year_pending,COUNT(*) FROM (SELECT t.type AS kind,t.browsable AS browsable,` + home + ` AS home,` + statsYearSQL("t.") + ` AS year_pending FROM ` + from + `) m
 GROUP BY kind,browsable,home,year_pending
 UNION ALL
 SELECT '` + statsCollectionsKind + `',0,-1,0,COUNT(*) FROM catalog_collections HAVING COUNT(*)>0;`
}

var statsTallyBackfill = statsBackfill(store.SQLite)

// A check row moves its movie between unchecked and checked tally buckets.
func statsHomeDelta(alias, sign string) string {
	// LIMIT preserves the keyed lookup ahead of the cross join in SQLite.
	return `INSERT INTO catalog_stats_tally_delta(kind,browsable,home,year_pending,d)
 SELECT t.type,t.browsable,v.home,` + statsYearSQL("t.") + `,v.d FROM (SELECT key,type,browsable,adult,release_known,year_source FROM catalog_titles WHERE key=` + alias + `key LIMIT 1) t,
 (SELECT ` + alias + `checked AS home,` + sign + ` AS d UNION ALL SELECT 0,-(` + sign + `)) v
 WHERE ` + alias + `checked<>0 AND ` + statsHomeEligible("t.") + `;`
}

func init() {
	const component = "catalog_stats_home_lookup"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
DROP TRIGGER catalog_stats_tally_home_insert;
DROP TRIGGER catalog_stats_tally_home_delete;
DROP TRIGGER catalog_stats_tally_home_update;
CREATE TRIGGER catalog_stats_tally_home_insert AFTER INSERT ON catalog_home_release WHEN NEW.checked<>0 BEGIN `+statsHomeDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_stats_tally_home_delete AFTER DELETE ON catalog_home_release WHEN OLD.checked<>0 BEGIN `+statsHomeDelta("OLD.", "-1")+` END;
CREATE TRIGGER catalog_stats_tally_home_update AFTER UPDATE OF key,checked ON catalog_home_release
WHEN OLD.key IS NOT NEW.key OR OLD.checked IS NOT NEW.checked BEGIN `+statsHomeDelta("OLD.", "-1")+statsHomeDelta("NEW.", "1")+` END;`)
	store.RegisterDialect(component, 1, store.Postgres, "SELECT 1;")
}

func statsTitleDelta(alias, sign string) string {
	return `INSERT INTO catalog_stats_tally_delta(kind,browsable,home,year_pending,d) VALUES(` + alias + `type,` + alias + `browsable,` + statsHomeSQL(alias) + `,` + statsYearSQL(alias) + `,` + sign + `);`
}

func init() {
	collectionDelta := func(sign string) string {
		return `INSERT INTO catalog_stats_tally_delta(kind,browsable,home,year_pending,d) VALUES('` + statsCollectionsKind + `',0,-1,0,` + sign + `);`
	}
	titleColumns := `key,type,browsable,adult,released_ts,year_source`
	titleChanged := `OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.browsable IS NOT NEW.browsable OR OLD.adult IS NOT NEW.adult OR OLD.release_known IS NOT NEW.release_known OR (OLD.year_source='') IS NOT (NEW.year_source='')`
	homeChanged := `OLD.key IS NOT NEW.key OR OLD.checked IS NOT NEW.checked`
	store.Register("catalog", 46, `CREATE TABLE catalog_stats_tally(kind TEXT NOT NULL, browsable INTEGER NOT NULL, home INTEGER NOT NULL, year_pending INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(kind,browsable,home,year_pending));
CREATE TABLE catalog_stats_tally_delta(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, browsable INTEGER NOT NULL, home INTEGER NOT NULL, year_pending INTEGER NOT NULL, d INTEGER NOT NULL);`+statsTallyBackfill+`
CREATE TRIGGER catalog_stats_tally_title_insert AFTER INSERT ON catalog_titles BEGIN `+statsTitleDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_stats_tally_title_delete AFTER DELETE ON catalog_titles BEGIN `+statsTitleDelta("OLD.", "-1")+` END;
CREATE TRIGGER catalog_stats_tally_title_update AFTER UPDATE OF `+titleColumns+` ON catalog_titles
WHEN `+titleChanged+` BEGIN `+statsTitleDelta("OLD.", "-1")+` `+statsTitleDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_stats_tally_home_insert AFTER INSERT ON catalog_home_release WHEN NEW.checked<>0 BEGIN `+statsHomeDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_stats_tally_home_delete AFTER DELETE ON catalog_home_release WHEN OLD.checked<>0 BEGIN `+statsHomeDelta("OLD.", "-1")+` END;
CREATE TRIGGER catalog_stats_tally_home_update AFTER UPDATE OF key,checked ON catalog_home_release
WHEN `+homeChanged+` BEGIN `+statsHomeDelta("OLD.", "-1")+` `+statsHomeDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_stats_tally_collection_insert AFTER INSERT ON catalog_collections BEGIN `+collectionDelta("1")+` END;
CREATE TRIGGER catalog_stats_tally_collection_delete AFTER DELETE ON catalog_collections BEGIN `+collectionDelta("-1")+` END;`)
	// As for catalog_browse_tally's genres: a check-row trigger first takes
	// a share lock on its title, so it waits for a title write in flight and
	// then reads the committed row, and a later title write waits for the
	// check row's commit before its own trigger reads the check. (Check rows
	// are only written for stored titles, so a title and its check are never
	// both first inserted by concurrent transactions.) The migration
	// excludes old-version writers until the backfill and the triggers are
	// visible together.
	store.RegisterDialect("catalog", 46, store.Postgres, `LOCK TABLE catalog_titles, catalog_home_release, catalog_collections IN SHARE ROW EXCLUSIVE MODE;
CREATE TABLE catalog_stats_tally(kind TEXT NOT NULL, browsable BIGINT NOT NULL, home BIGINT NOT NULL, year_pending BIGINT NOT NULL, n BIGINT NOT NULL, PRIMARY KEY(kind,browsable,home,year_pending));
CREATE TABLE catalog_stats_tally_delta(id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, kind TEXT NOT NULL, browsable BIGINT NOT NULL, home BIGINT NOT NULL, year_pending BIGINT NOT NULL, d BIGINT NOT NULL);`+statsTallyBackfill+`
CREATE FUNCTION catalog_stats_tally_title() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP<>'INSERT' THEN `+statsTitleDelta("OLD.", "-1")+` END IF;
IF TG_OP<>'DELETE' THEN `+statsTitleDelta("NEW.", "1")+` END IF;
RETURN NULL; END $$;
CREATE FUNCTION catalog_stats_tally_home() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP<>'INSERT' AND OLD.checked<>0 THEN PERFORM 1 FROM catalog_titles WHERE key=OLD.key FOR SHARE; `+statsHomeDelta("OLD.", "-1")+` END IF;
IF TG_OP<>'DELETE' AND NEW.checked<>0 THEN PERFORM 1 FROM catalog_titles WHERE key=NEW.key FOR SHARE; `+statsHomeDelta("NEW.", "1")+` END IF;
RETURN NULL; END $$;
CREATE FUNCTION catalog_stats_tally_collection() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP='INSERT' THEN `+collectionDelta("1")+` ELSE `+collectionDelta("-1")+` END IF;
RETURN NULL; END $$;
CREATE TRIGGER catalog_stats_tally_title AFTER INSERT OR DELETE ON catalog_titles FOR EACH ROW EXECUTE FUNCTION catalog_stats_tally_title();
CREATE TRIGGER catalog_stats_tally_title_update AFTER UPDATE OF `+titleColumns+` ON catalog_titles
 FOR EACH ROW WHEN (`+pgDistinct(titleChanged)+`) EXECUTE FUNCTION catalog_stats_tally_title();
CREATE TRIGGER catalog_stats_tally_home AFTER INSERT OR DELETE ON catalog_home_release FOR EACH ROW EXECUTE FUNCTION catalog_stats_tally_home();
CREATE TRIGGER catalog_stats_tally_home_update AFTER UPDATE OF key,checked ON catalog_home_release
 FOR EACH ROW WHEN (`+pgDistinct(homeChanged)+`) EXECUTE FUNCTION catalog_stats_tally_home();
CREATE TRIGGER catalog_stats_tally_collection AFTER INSERT OR DELETE ON catalog_collections FOR EACH ROW EXECUTE FUNCTION catalog_stats_tally_collection();`)
	// A logical restore rebuilds the tally from the restored rows, as it
	// does catalog_browse_tally.
	store.RegisterLocalTable("catalog_stats_tally")
	store.RegisterLocalTable("catalog_stats_tally_delta")
	store.RegisterRestore("catalog_stats_tally", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		var revision int64
		if store.RestoreDialect(ctx) == store.SQLite {
			if err := tx.QueryRowContext(ctx, "SELECT revision FROM catalog_stats_revision WHERE id=1").Scan(&revision); err != nil {
				return nil, err
			}
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				// The catalogue commit restore hook publishes the invalidation.
				_, err := tx.ExecContext(ctx, "TRUNCATE catalog_stats_tally, catalog_stats_tally_delta;"+statsBackfill(store.Postgres))
				return err
			}
			if err := rebuildStatsTally(ctx, tx); err != nil {
				return err
			}
			// The rebuild runs with triggers enabled. Publish one revision
			// advance from the pre-restore value when the transaction commits.
			_, err := tx.ExecContext(ctx, "UPDATE catalog_stats_revision SET revision=? WHERE id=1", revision+1)
			return err
		}, nil
	}, "catalog_stats_tally", "catalog_stats_tally_delta", "catalog_stats_revision")
}

func rebuildStatsTally(ctx context.Context, db execer) error {
	for _, q := range []string{`DELETE FROM catalog_stats_tally_delta`, `DELETE FROM catalog_stats_tally`} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	for _, q := range strings.Split(strings.TrimSpace(statsTallyBackfill), ";") {
		if q = strings.TrimSpace(q); q == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// statsSumSQL sums the tally and its pending deltas per dimension.
const statsSumSQL = `SELECT kind,browsable,home,year_pending,CAST(SUM(n) AS BIGINT) AS n FROM (SELECT kind,browsable,home,year_pending,n FROM catalog_stats_tally UNION ALL SELECT kind,browsable,home,year_pending,d FROM catalog_stats_tally_delta) s GROUP BY kind,browsable,home,year_pending`

// BrowsableSourceCounts reads the stored counts used by the catalogue source
// picker without reading sync state or inspecting upcoming release dates.
func (c *Catalog) BrowsableSourceCounts(ctx context.Context) (movies, shows int, err error) {
	query := `SELECT CAST(COALESCE(SUM(CASE WHEN kind='movie' THEN n ELSE 0 END),0) AS BIGINT),
		CAST(COALESCE(SUM(CASE WHEN kind='show' THEN n ELSE 0 END),0) AS BIGINT)
		FROM catalog_stats_tally WHERE browsable=1 AND kind IN ('movie','show')`
	if store.DialectOf(c.db) == store.Postgres {
		query = `SELECT CAST(COALESCE(SUM(CASE WHEN kind='movie' THEN n ELSE 0 END),0) AS BIGINT),
			CAST(COALESCE(SUM(CASE WHEN kind='show' THEN n ELSE 0 END),0) AS BIGINT)
			FROM (
				SELECT kind,n FROM catalog_stats_tally WHERE browsable=1 AND kind IN ('movie','show')
				UNION ALL
				SELECT kind,d FROM catalog_stats_tally_delta WHERE browsable=1 AND kind IN ('movie','show')
			) AS counts`
	}
	err = c.db.QueryRowContext(ctx, query).Scan(&movies, &shows)
	if err == nil {
		return movies, shows, nil
	}
	c.cacheMu.RLock()
	fallback := c.statsCache
	c.cacheMu.RUnlock()
	if fallback.ready {
		return fallback.stats.BrowsableMovies, fallback.stats.BrowsableShows, nil
	}
	return 0, 0, err
}

type dashboardTallies struct {
	stats       Stats
	generation  tallySnapshotGeneration
	from, next  int64
	yearPending int
	ready       bool
}

// tallyStats holds dashboard counts until the next committed generation or
// the next stored movie release, whichever comes first.
func (c *Catalog) tallyStats(ctx context.Context, s *Stats) (int, error) {
	now := c.now().Unix()
	generation, cacheable, err := c.readTallySnapshotGeneration(ctx)
	if err != nil {
		return 0, err
	}
	c.cacheMu.RLock()
	cached := c.dashboardTallies
	c.cacheMu.RUnlock()
	if cacheable && cached.ready && cached.generation == generation && now >= cached.from && (cached.next == 0 || now < cached.next) {
		*s = cached.stats
		return cached.yearPending, nil
	}
	stats, pending, next, err := c.readDashboardTallies(ctx, now)
	if err != nil {
		return 0, err
	}
	c.cacheMu.Lock()
	if cacheable && c.writeGen.Load() == generation.local {
		c.dashboardTallies = dashboardTallies{stats, generation, now, next, pending, true}
	}
	c.cacheMu.Unlock()
	*s = stats
	return pending, nil
}

func (c *Catalog) readDashboardTallies(ctx context.Context, now int64) (s Stats, yearPending int, next int64, err error) {
	rows, err := c.db.QueryContext(ctx, `SELECT 0,kind,browsable,home,year_pending,n,CAST(0 AS BIGINT) FROM (`+statsSumSQL+`) tally
UNION ALL
SELECT 1,'movie',0,COALESCE(h.checked,0),0,COUNT(*),MIN(t.released_ts) FROM catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key
 WHERE t.type='movie' AND t.released_ts>? AND t.adult=0 GROUP BY COALESCE(h.checked,0)`, now)
	if err != nil {
		return s, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var unreleased int
		var kind string
		var browsable, home, pending, n, nextRelease int64
		if err := rows.Scan(&unreleased, &kind, &browsable, &home, &pending, &n, &nextRelease); err != nil {
			return s, 0, 0, err
		}
		count := int(n)
		if unreleased == 1 {
			if next == 0 || nextRelease < next {
				next = nextRelease
			}
			// Counted in the tally's home split, not yet released.
			switch home {
			case 1:
				s.HomeReleaseChecked -= count
			case 0:
				s.HomeReleasePending -= count
			}
			continue
		}
		switch kind {
		case "movie":
			s.Movies += count
			if browsable == 1 {
				s.BrowsableMovies += count
			}
		case "show":
			s.Shows += count
			if browsable == 1 {
				s.BrowsableShows += count
			}
		case "season":
			s.Seasons += count
		case "episode":
			s.Episodes += count
		case statsCollectionsKind:
			s.Collections += count
		}
		switch home {
		case 1:
			s.HomeReleaseChecked += count
		case 0:
			s.HomeReleasePending += count
		}
		if pending == 1 {
			yearPending += count
		}
	}
	return s, yearPending, next, rows.Err()
}

// MirrorCounts reads the indexed episode and franchise totals from
// catalog_stats_tally without scanning catalog_titles.
func (c *Catalog) MirrorCounts(ctx context.Context) (episodes, collections int, err error) {
	kinds, err := c.tallyKinds(ctx)
	return kinds["episode"], kinds[statsCollectionsKind], err
}
