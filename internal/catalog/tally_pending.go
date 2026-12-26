package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Release staging of the library tallies.
//
// The browse and facet tallies (browse_tally.go, facet_tally.go) and the
// episode total (show_episode_library_count.go) are kept by triggers that
// cannot see the clock, but a library listing admits a title only once it is
// released. Counting every member and correcting over every title not yet
// released made that correction the whole upcoming catalogue.
//
// A member released after the release horizon H is pending: it has a row in
// catalog_tally_pending (its key, and due, its release instant), and its
// contributions are taken back out of the tallies, so they count settled
// members only. The episode total includes a series only once it is
// settled. H only moves forward:
//
//   - A writer marks a member pending when its release is after H as the
//     writer reads it. A writer that read an older H marks more titles
//     pending, never fewer: such a "straggler" is due already and is
//     settled by the next pass.
//   - The catalogue's settle pass (settleTallyPending) moves H to now and
//     settles the pending rows due by then: it gives their contributions
//     back and drops their rows, at most tallyPendingBatch titles per
//     transaction, in (due, key) order. It runs after the tally fold moved
//     writes, from one timer at the next due instant, and at start-up; when
//     nothing is due nothing runs.
//   - On PostgreSQL the pass locks the titles it settles FOR UPDATE SKIP
//     LOCKED: a title written at that moment holds its row lock (the title
//     triggers run under it, the genre, country and studio triggers take it
//     FOR SHARE), so the write and the settle never interleave, and the pass
//     never waits. A skipped title stays pending, and the next pass takes
//     it.
//
// A read sums the tally rows and corrects over the titles whose admission
// can differ from settled membership: the pending rows due by now (an index
// range on (due, key): the releases since the last pass, stragglers and any
// title written so often that passes skip it), the settled titles released
// in the last hour or after H's lag (none while the clock is ahead of H),
// and the gate's evidence window. None of them grows with the library.
//
// Version 1 creates the tables and triggers. Version 2 marks the members
// already released after H, in chunks after the server listens; until it is
// recorded, reads correct over every title released after the cutoff, as
// before (tallyPendingReady).
const (
	tallyPendingComponent = "catalog_tally_pending"
	tallyPendingWriters   = 1
	tallyPendingBackfill  = 2
	// tallyPendingBatch bounds the titles one settle or backfill transaction
	// moves.
	tallyPendingBatch = 500
	// tallyPendingStall is how long a title may stay due before the settle
	// pass reports that it is not keeping up.
	tallyPendingStall = 10 * time.Minute
)

const tallyHorizonSQL = `(SELECT ts FROM catalog_tally_horizon WHERE id=1)`

func tallyPendingSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM catalog_tally_pending tp WHERE tp.key=` + alias + `key)`
}

// tallySettledSQL is "t is not pending", for a read's membership.
func tallySettledSQL(alias string) string {
	return `NOT ` + tallyPendingSQL(alias)
}

// tallyPendingCandidate is what of a member a PostgreSQL trigger's WHEN can
// check (no subqueries there): the rest is checked in the function.
func tallyPendingCandidate(alias string) string {
	return alias + "type IN ('movie','show') AND " + alias + "browsable=1 AND " + alias + "adult=0"
}

// pendingDueSQL is "the member alias is released after H".
func pendingDueSQL(alias string) string {
	return tallyMemberSQL(alias) + ` AND ` + alias + `released_ts>` + tallyHorizonSQL
}

// tallyTitleRows adds sign × every tally row of the title alias, where cond
// holds: the browse total and genre rows, and the jump-bar, year, country
// and studio rows.
func tallyTitleRows(a, sign, cond string) string {
	return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT ` + a + `type,'',` + a + `content_rating_rank,` + sign + ` WHERE ` + cond + `;
INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT ` + a + `type,genre,` + a + `content_rating_rank,` + sign + ` FROM catalog_genres WHERE key=` + a + `key AND genre<>'' AND ` + cond + `;
INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT ` + a + `type,'first',` + jumpBucketSQL(a) + `,` + a + `content_rating_rank,` + sign + ` WHERE ` + cond + `;
INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT ` + a + `type,'year',CAST(` + a + `year AS TEXT),` + a + `content_rating_rank,` + sign + ` WHERE ` + a + `year>0 AND ` + cond + `;
INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT ` + a + `type,'country',country,` + a + `content_rating_rank,` + sign + ` FROM catalog_countries WHERE key=` + a + `key AND country<>'' AND ` + cond + `;
INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT ` + a + `type,'studio',studio,` + a + `content_rating_rank,` + sign + ` FROM catalog_studios WHERE key=` + a + `key AND studio<>'' AND ` + cond + `;`
}

// franchiseKnownRow appends sign for alias's franchise to
// catalog_franchise_known_delta when it is a known franchise member and cond
// holds. A pending member is not a tally member, so a franchise's known
// count (franchise_known.go) leaves it out; the delta rows are what the
// pending set changes of it. They only append, so they do not depend on the
// order the franchise triggers and these run in, and a writer takes no
// franchise row for them.
func franchiseKnownRow(a, sign, cond string) string {
	return `INSERT INTO catalog_franchise_known_delta(collection_id,d) SELECT ` + a + `collection_id,` + sign + `
 WHERE ` + franchiseMember(strings.TrimSuffix(a, ".")) + ` AND ` + a + `release_known=1 AND ` + cond + `;`
}

// franchiseKnownKeys appends sign × the known franchise members among the
// titles keys selects, one delta row per franchise.
func franchiseKnownKeys(keys, sign string) string {
	return `INSERT INTO catalog_franchise_known_delta(collection_id,d)
 SELECT t.collection_id,` + sign + `*COUNT(*) FROM catalog_titles t WHERE t.key IN (` + keys + `) AND ` + franchiseMember("t") + ` AND t.release_known=1
 GROUP BY t.collection_id`
}

// tallyPairRow adds sign × a genre, country or studio row's tally row when
// its title is pending.
func tallyPairRow(table, col, a, sign string) string {
	if table == "catalog_genres" {
		return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT t.type,` + a + `genre,t.content_rating_rank,` + sign +
			` FROM catalog_titles t WHERE t.key=` + a + `key AND ` + a + `genre<>'' AND ` + tallyMemberSQL("t.") + ` AND ` + tallyPendingSQL("t.") + `;`
	}
	return `INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT t.type,'` + col + `',` + a + col + `,t.content_rating_rank,` + sign +
		` FROM catalog_titles t WHERE t.key=` + a + `key AND ` + a + col + `<>'' AND ` + tallyMemberSQL("t.") + ` AND ` + tallyPendingSQL("t.") + `;`
}

// tallyKeyRows adds sign × the tally rows of the member titles keys selects,
// one delta row per tally row.
func tallyKeyRows(keys, sign string) []string {
	titles := ` FROM catalog_titles t`
	in := ` t.key IN (` + keys + `) AND ` + tallyMemberSQL("t.")
	return []string{
		`INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d)
 SELECT t.type,'',t.content_rating_rank,` + sign + `*COUNT(*)` + titles + ` WHERE` + in + ` GROUP BY t.type,t.content_rating_rank`,
		`INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d)
 SELECT t.type,g.genre,t.content_rating_rank,` + sign + `*COUNT(*)` + titles + ` JOIN catalog_genres g ON g.key=t.key WHERE g.genre<>'' AND` + in + ` GROUP BY t.type,g.genre,t.content_rating_rank`,
		`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
 SELECT t.type,'first',` + jumpBucketSQL("t.") + `,t.content_rating_rank,` + sign + `*COUNT(*)` + titles + ` WHERE` + in + ` GROUP BY t.type,3,t.content_rating_rank`,
		`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
 SELECT t.type,'year',CAST(t.year AS TEXT),t.content_rating_rank,` + sign + `*COUNT(*)` + titles + ` WHERE t.year>0 AND` + in + ` GROUP BY t.type,t.year,t.content_rating_rank`,
		`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
 SELECT t.type,'country',co.country,t.content_rating_rank,` + sign + `*COUNT(*)` + titles + ` JOIN catalog_countries co ON co.key=t.key WHERE co.country<>'' AND` + in + ` GROUP BY t.type,co.country,t.content_rating_rank`,
		`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
 SELECT t.type,'studio',st.studio,t.content_rating_rank,` + sign + `*COUNT(*)` + titles + ` JOIN catalog_studios st ON st.key=t.key WHERE st.studio<>'' AND` + in + ` GROUP BY t.type,st.studio,t.content_rating_rank`,
	}
}

// The episode summary counts a series once it is settled.
const tallyEpisodeSourceView = `CREATE VIEW catalog_episode_library_source AS
 SELECT a.show_key,a.known,
 (SELECT e.released_ts FROM catalog_titles e WHERE e.show_key=a.show_key
  AND e.type='episode' AND e.season>0 AND e.release_known=1 AND e.adult=0
  ORDER BY e.released_ts LIMIT 1) AS first_air,
 CASE WHEN t.type='show' AND t.browsable=1 AND t.adult=0 AND t.release_known=1
  AND NOT EXISTS (SELECT 1 FROM catalog_tally_pending tp WHERE tp.key=t.key) THEN 1 ELSE 0 END AS included
 FROM catalog_show_episodes a LEFT JOIN catalog_titles t ON t.key=a.show_key;`

// A pending member's collection is its franchise's (franchiseKnownRow).
const tallyPendingUpdateColumns = `key,type,browsable,adult,release_known,released_ts,content_rating_rank,year,sort_title,collection_id`

const tallyPendingChanged = `OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.browsable IS NOT NEW.browsable OR OLD.adult IS NOT NEW.adult
 OR OLD.release_known IS NOT NEW.release_known OR OLD.released_ts IS NOT NEW.released_ts OR OLD.content_rating_rank IS NOT NEW.content_rating_rank
 OR OLD.year IS NOT NEW.year OR OLD.sort_title IS NOT NEW.sort_title OR OLD.collection_id IS NOT NEW.collection_id`

func sqliteTallyPendingSchema(horizon string) string {
	pairs := ""
	for _, p := range [][2]string{{"catalog_genres", "genre"}, {"catalog_countries", "country"}, {"catalog_studios", "studio"}} {
		table, col := p[0], p[1]
		name := "catalog_tally_pending_" + col
		pairs += `
CREATE TRIGGER ` + name + `_insert AFTER INSERT ON ` + table + ` BEGIN ` + tallyPairRow(table, col, "NEW.", "-1") + ` END;
CREATE TRIGGER ` + name + `_delete AFTER DELETE ON ` + table + ` BEGIN ` + tallyPairRow(table, col, "OLD.", "1") + ` END;
CREATE TRIGGER ` + name + `_update AFTER UPDATE OF key,` + col + ` ON ` + table + ` WHEN OLD.key IS NOT NEW.key OR OLD.` + col + ` IS NOT NEW.` + col + `
 BEGIN ` + tallyPairRow(table, col, "OLD.", "1") + ` ` + tallyPairRow(table, col, "NEW.", "-1") + ` END;`
	}
	return `
CREATE TABLE catalog_tally_horizon(id INTEGER PRIMARY KEY, ts INTEGER NOT NULL);
INSERT INTO catalog_tally_horizon(id,ts) VALUES(1,` + horizon + `);
CREATE TABLE catalog_tally_pending(key INTEGER PRIMARY KEY, due INTEGER NOT NULL);
CREATE INDEX catalog_tally_pending_due ON catalog_tally_pending(due,key);
CREATE TABLE catalog_franchise_known_delta(id INTEGER PRIMARY KEY, collection_id INTEGER NOT NULL, d INTEGER NOT NULL);
CREATE INDEX catalog_franchise_known_delta_collection ON catalog_franchise_known_delta(collection_id);
DROP VIEW catalog_episode_library_source;
` + tallyEpisodeSourceView + sqliteTallyPendingTitleTriggers(
		tallyTitleRows,
		episodeParentRefresh("NEW.type='show' AND show_key=NEW.key"),
		episodeParentRefresh("(OLD.type='show' OR NEW.type='show') AND show_key IN (OLD.key,NEW.key)"),
	) + pairs
}

func sqliteTallyPendingTitleTriggers(titleRows func(alias, sign, condition string) string, parentInsert, parentUpdate string) string {
	return `
CREATE TRIGGER catalog_tally_pending_title_insert AFTER INSERT ON catalog_titles WHEN ` + pendingDueSQL("NEW.") + ` BEGIN
 INSERT INTO catalog_tally_pending(key,due) VALUES(NEW.key,NEW.released_ts);
 ` + titleRows("NEW.", "-1", "1") + `
 ` + franchiseKnownRow("NEW.", "-1", "1") + `
 ` + parentInsert + `
END;
CREATE TRIGGER catalog_tally_pending_title_delete AFTER DELETE ON catalog_titles WHEN ` + tallyPendingSQL("OLD.") + ` BEGIN
 ` + titleRows("OLD.", "1", "1") + `
 ` + franchiseKnownRow("OLD.", "1", "1") + `
 DELETE FROM catalog_tally_pending WHERE key=OLD.key;
END;
CREATE TRIGGER catalog_tally_pending_title_update AFTER UPDATE OF ` + tallyPendingUpdateColumns + ` ON catalog_titles
WHEN (` + tallyPendingChanged + `) AND (` + tallyPendingSQL("OLD.") + ` OR ` + pendingDueSQL("NEW.") + `) BEGIN
 ` + titleRows("OLD.", "1", tallyPendingSQL("OLD.")) + `
 ` + franchiseKnownRow("OLD.", "1", tallyPendingSQL("OLD.")) + `
 DELETE FROM catalog_tally_pending WHERE key=OLD.key;
 INSERT INTO catalog_tally_pending(key,due) SELECT NEW.key,NEW.released_ts WHERE ` + pendingDueSQL("NEW.") + `;
 ` + titleRows("NEW.", "-1", tallyPendingSQL("NEW.")) + `
 ` + franchiseKnownRow("NEW.", "-1", tallyPendingSQL("NEW.")) + `
 ` + parentUpdate + `
END;`
}

func postgresTallyPendingSchema(horizon string) string {
	pairs := ""
	for _, p := range [][2]string{{"catalog_genres", "genre"}, {"catalog_countries", "country"}, {"catalog_studios", "studio"}} {
		table, col := p[0], p[1]
		name := "catalog_tally_pending_" + col
		pairs += `
CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP<>'INSERT' THEN PERFORM 1 FROM catalog_titles WHERE key=OLD.key FOR SHARE; ` + tallyPairRow(table, col, "OLD.", "1") + ` END IF;
IF TG_OP<>'DELETE' THEN PERFORM 1 FROM catalog_titles WHERE key=NEW.key FOR SHARE; ` + tallyPairRow(table, col, "NEW.", "-1") + ` END IF;
RETURN NULL; END $$;
CREATE TRIGGER ` + name + ` AFTER INSERT OR DELETE ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION ` + name + `();
CREATE TRIGGER ` + name + `_update AFTER UPDATE OF key,` + col + ` ON ` + table + `
 FOR EACH ROW WHEN (OLD.key IS DISTINCT FROM NEW.key OR OLD.` + col + ` IS DISTINCT FROM NEW.` + col + `) EXECUTE FUNCTION ` + name + `();`
	}
	return `
CREATE TABLE catalog_tally_horizon(id BIGINT PRIMARY KEY, ts BIGINT NOT NULL);
INSERT INTO catalog_tally_horizon(id,ts) VALUES(1,` + horizon + `);
CREATE TABLE catalog_tally_pending(key BIGINT PRIMARY KEY, due BIGINT NOT NULL);
CREATE INDEX catalog_tally_pending_due ON catalog_tally_pending(due,key);
CREATE TABLE catalog_franchise_known_delta(id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, collection_id BIGINT NOT NULL, d BIGINT NOT NULL);
CREATE INDEX catalog_franchise_known_delta_collection ON catalog_franchise_known_delta(collection_id);
CREATE OR REPLACE ` + strings.TrimPrefix(tallyEpisodeSourceView, "CREATE ") + `
CREATE FUNCTION catalog_tally_pending_title() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE was BOOLEAN := FALSE; now_pending BOOLEAN := FALSE;
BEGIN
 IF TG_OP<>'INSERT' THEN
  IF EXISTS (SELECT 1 FROM catalog_tally_pending WHERE key=OLD.key) THEN
   was := TRUE;
   ` + tallyTitleRows("OLD.", "1", "TRUE") + `
   ` + franchiseKnownRow("OLD.", "1", "TRUE") + `
   DELETE FROM catalog_tally_pending WHERE key=OLD.key;
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  IF ` + pendingDueSQL("NEW.") + ` THEN
   now_pending := TRUE;
   INSERT INTO catalog_tally_pending(key,due) VALUES(NEW.key,NEW.released_ts);
   ` + tallyTitleRows("NEW.", "-1", "TRUE") + `
   ` + franchiseKnownRow("NEW.", "-1", "TRUE") + `
  END IF;
 END IF;
 IF TG_OP='INSERT' THEN
  IF now_pending AND NEW.type='show' THEN
   ` + episodeParentRefresh("show_key=NEW.key") + `
  END IF;
 ELSIF TG_OP='UPDATE' THEN
  IF (was OR now_pending) AND (OLD.type='show' OR NEW.type='show') THEN
   ` + episodeParentRefresh("show_key IN (OLD.key,NEW.key)") + `
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_tally_pending_title_insert AFTER INSERT ON catalog_titles
 FOR EACH ROW WHEN (` + tallyPendingCandidate("NEW.") + `) EXECUTE FUNCTION catalog_tally_pending_title();
CREATE TRIGGER catalog_tally_pending_title_delete AFTER DELETE ON catalog_titles
 FOR EACH ROW WHEN (OLD.type IN ('movie','show')) EXECUTE FUNCTION catalog_tally_pending_title();
CREATE TRIGGER catalog_tally_pending_title_update AFTER UPDATE OF ` + tallyPendingUpdateColumns + ` ON catalog_titles
 FOR EACH ROW WHEN ((` + pgDistinct(tallyPendingChanged) + `) AND (OLD.type IN ('movie','show') OR NEW.type IN ('movie','show')))
 EXECUTE FUNCTION catalog_tally_pending_title();` + pairs
}

func init() {
	store.RegisterAfter(tallyPendingComponent, "catalog", "catalog_episode_library_count")
	// Version 1 is schema only: the tables, the triggers and H, the
	// database's clock when it is installed.
	store.Register(tallyPendingComponent, tallyPendingWriters, sqliteTallyPendingSchema(`CAST(strftime('%s','now') AS INTEGER)`))
	store.RegisterDialect(tallyPendingComponent, tallyPendingWriters, store.Postgres, postgresTallyPendingSchema(`CAST(EXTRACT(EPOCH FROM clock_timestamp()) AS BIGINT)`))
	store.Register(tallyPendingComponent, tallyPendingBackfill, "")
	store.RegisterSQLiteChunks(tallyPendingComponent, tallyPendingBackfill, markPendingChunks(store.SQLite))
	store.RegisterPostgresChunks(tallyPendingComponent, tallyPendingBackfill, markPendingChunks(store.Postgres))
	store.RegisterLocalTable("catalog_tally_horizon")
	store.RegisterLocalTable("catalog_tally_pending")
	store.RegisterLocalTable("catalog_franchise_known_delta")
	// After the tallies and the episode summary are rebuilt from the
	// restored titles (their hooks sort first), stage the pending members.
	store.RegisterRestore(tallyPendingComponent, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			return stagePendingOffline(ctx, tx, store.RestoreDialect(ctx), store.RestoreNow(ctx).Unix())
		}, nil
	}, "catalog_tally_horizon", "catalog_tally_pending", "catalog_franchise_known_delta")
}

// stagePendingOffline marks every member released after horizon pending in
// one statement each, for a rebuild that has just counted every member.
func stagePendingOffline(ctx context.Context, tx *sql.Tx, d store.Dialect, horizon int64) error {
	if ok, err := tallyPendingTableExists(ctx, tx, d); err != nil || !ok {
		return err
	}
	// The franchise deltas restart as the staged set's: a known count
	// recounted before this counted the staged members, and one recounted
	// after it subtracts the deltas (franchise_known.go).
	stmts := []string{
		`DELETE FROM catalog_tally_pending`,
		`DELETE FROM catalog_franchise_known_delta`,
		`UPDATE catalog_tally_horizon SET ts=` + strconv.FormatInt(horizon, 10) + ` WHERE id=1`,
		`INSERT INTO catalog_tally_pending(key,due) SELECT t.key,t.released_ts FROM catalog_titles t WHERE ` + pendingDueSQL("t."),
	}
	stmts = append(stmts, tallyKeyRows(`SELECT key FROM catalog_tally_pending`, "-1")...)
	stmts = append(stmts, franchiseKnownKeys(`SELECT key FROM catalog_tally_pending`, "-1"))
	stmts = append(stmts, episodeParentRefresh(`show_key IN (SELECT key FROM catalog_tally_pending)`))
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func tallyPendingTableExists(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, d store.Dialect) (bool, error) {
	var n int
	q := `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='catalog_tally_pending'`
	if d == store.Postgres {
		q = `SELECT COUNT(*) FROM pg_catalog.pg_tables WHERE schemaname=current_schema() AND tablename='catalog_tally_pending'`
	}
	err := tx.QueryRowContext(ctx, q).Scan(&n)
	return n > 0, err
}

// markPendingChunks is version 2: mark the members released after H that
// the triggers have not seen, newest release first, at most
// tallyPendingBatch titles a transaction. The cursor is the last title
// marked, "type|released_ts|key".
func markPendingChunks(dialect store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	types := []string{"movie", "show"}
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "start", false, nil
		}
		typ, ts, key := types[0], int64(math.MaxInt64), int64(math.MinInt64)
		if cursor != "start" {
			parts := strings.Split(cursor, "|")
			if len(parts) != 3 {
				return "", false, fmt.Errorf("catalog: tally pending cursor %q", cursor)
			}
			typ = parts[0]
			var err error
			if ts, err = strconv.ParseInt(parts[1], 10, 64); err != nil {
				return "", false, err
			}
			if key, err = strconv.ParseInt(parts[2], 10, 64); err != nil {
				return "", false, err
			}
		}
		// The type's titles released after H, by the shelf order index
		// (type, released_ts DESC, key), after the cursor.
		rows, err := tx.QueryContext(ctx, `SELECT key,released_ts FROM catalog_titles WHERE type=? AND released_ts>`+tallyHorizonSQL+`
 AND (released_ts<? OR (released_ts=? AND key>?)) ORDER BY released_ts DESC,key LIMIT ?`, typ, ts, ts, key, tallyPendingBatch)
		if err != nil {
			return "", false, err
		}
		var keys []int64
		var stamps []int64
		for rows.Next() {
			var k, r int64
			if err := rows.Scan(&k, &r); err != nil {
				rows.Close()
				return "", false, err
			}
			keys, stamps = append(keys, k), append(stamps, r)
		}
		if err := rows.Close(); err != nil {
			return "", false, err
		}
		if len(keys) == 0 {
			for i, t := range types {
				if t == typ && i+1 < len(types) {
					return types[i+1] + "|" + strconv.FormatInt(math.MaxInt64, 10) + "|" + strconv.FormatInt(math.MinInt64, 10), false, nil
				}
			}
			return "", true, nil
		}
		held := keys
		if dialect == store.Postgres {
			// Mark only the titles no writer holds, up to the first one a
			// writer holds: the cursor stops before it, and a later chunk
			// takes it.
			locked, err := lockTitles(ctx, tx, keys)
			if err != nil {
				return "", false, err
			}
			held = held[:0:0]
			for _, k := range keys {
				if !locked[k] {
					break
				}
				held = append(held, k)
			}
			if len(held) == 0 {
				return cursor, false, nil
			}
		}
		last := len(held) - 1
		in, args := int64List(held)
		var marked []int64
		if err := scanKeys(ctx, tx, &marked, `SELECT t.key FROM catalog_titles t WHERE t.key IN (`+in+`) AND `+pendingDueSQL("t.")+` AND `+tallySettledSQL("t."), args...); err != nil {
			return "", false, err
		}
		if err := stagePending(ctx, tx, marked); err != nil {
			return "", false, err
		}
		return typ + "|" + strconv.FormatInt(stamps[last], 10) + "|" + strconv.FormatInt(held[last], 10), false, nil
	}
}

// stagePending marks keys (settled members) pending and takes their tally
// rows back out.
func stagePending(ctx context.Context, tx *sql.Tx, keys []int64) error {
	if len(keys) == 0 {
		return nil
	}
	in, args := int64List(keys)
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_tally_pending(key,due) SELECT key,released_ts FROM catalog_titles WHERE key IN (`+in+`)`, args...); err != nil {
		return err
	}
	return restageTallyRows(ctx, tx, in, args, "-1")
}

// settlePending gives keys' (pending members') tally rows back and drops
// their pending rows.
func settlePending(ctx context.Context, tx *sql.Tx, keys []int64) error {
	if len(keys) == 0 {
		return nil
	}
	in, args := int64List(keys)
	if err := restageTallyRows(ctx, tx, in, args, "1"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_tally_pending WHERE key IN (`+in+`)`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, episodeParentRefresh(`show_key IN (`+in+`)`), args...)
	return err
}

func restageTallyRows(ctx context.Context, tx *sql.Tx, in string, args []any, sign string) error {
	for _, q := range append(tallyKeyRows(in, sign), franchiseKnownKeys(in, sign)) {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	if sign == "-1" {
		_, err := tx.ExecContext(ctx, episodeParentRefresh(`show_key IN (`+in+`)`), args...)
		return err
	}
	return nil
}

// lockTitles locks the titles of keys no writer holds and reports which.
func lockTitles(ctx context.Context, tx *sql.Tx, keys []int64) (map[int64]bool, error) {
	in, args := int64List(keys)
	var locked []int64
	if err := scanKeys(ctx, tx, &locked, `SELECT key FROM catalog_titles WHERE key IN (`+in+`) ORDER BY key FOR UPDATE SKIP LOCKED`, args...); err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(locked))
	for _, k := range locked {
		out[k] = true
	}
	return out, nil
}

func int64List(keys []int64) (string, []any) {
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	return placeholders(len(keys)), args
}

func scanKeys(ctx context.Context, tx *sql.Tx, out *[]int64, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return err
		}
		*out = append(*out, k)
	}
	return rows.Err()
}

// tallyPendingLive reports whether the pending rows are kept (version 1):
// a read's settled membership must then exclude them.
func (c *Catalog) tallyPendingLive(ctx context.Context) bool {
	return c.tallyPendingApplied(ctx, tallyPendingWriters)
}

// tallyPendingReady reports whether every member released after H is
// pending (version 2): a read's correction then needs only the pending rows
// due by now.
func (c *Catalog) tallyPendingReady(ctx context.Context) bool {
	return c.tallyPendingApplied(ctx, tallyPendingBackfill)
}

func (c *Catalog) tallyPendingApplied(ctx context.Context, version int) bool {
	done := &c.tallyPendingLiveDone
	if version == tallyPendingBackfill {
		done = &c.tallyPendingReadyDone
	}
	if done.Load() {
		return true
	}
	ready, _ := reqmemo.Do(ctx, "catalog:tally-pending:"+strconv.Itoa(version), func() (bool, error) {
		applied, err := store.Applied(ctx, c.db, tallyPendingComponent, version)
		if err != nil || !applied {
			return false, nil
		}
		done.Store(true)
		return true, nil
	})
	return ready
}

// SetTallyPendingHealth receives the settle pass's problem ("" when it is
// keeping up), for the server's health.
func (c *Catalog) SetTallyPendingHealth(report func(problem string)) {
	c.tallyPendingHealth.Store(&report)
}

// nextTallyWork checks the heads of both due indexes in one snapshot.
// PostgreSQL can also have deferred airing changes without a due marker.
func (c *Catalog) nextTallyWork(ctx context.Context, d store.Dialect) (sql.NullInt64, bool, error) {
	query := `SELECT MIN(due) AS due FROM catalog_tally_pending`
	restages := "FALSE"
	if c.tallyUnairedLive(ctx) {
		query += ` UNION ALL SELECT MIN(due) FROM catalog_tally_unaired WHERE due<` + tallyUnairedNeverSQL
		if d == store.Postgres {
			restages = `EXISTS (SELECT 1 FROM catalog_tally_unaired_pending)`
		}
	}
	var due sql.NullInt64
	var queued bool
	err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT MIN(head.due), `+restages+` FROM (`+query+`) head`).Scan(&due, &queued)
	return due, queued, err
}

// settleTallyPending advances H when there is work and settles rows due
// by now, tallyPendingBatch titles a transaction, in (due, key) order from
// the earliest. It returns the earliest due still pending (0 when none).
func (c *Catalog) settleTallyPending(ctx context.Context) (settled int, next int64, err error) {
	if !c.tallyPendingLive(ctx) {
		return 0, 0, nil
	}
	d := store.DialectOf(c.db)
	now := c.now().Unix()
	// A quiet restart only needs to arm the next timer. Keeping the old
	// horizon is safe: a later write can only mark more titles pending,
	// and its wake will settle any already due.
	due, queued, err := c.nextTallyWork(ctx, d)
	if err != nil {
		return 0, 0, err
	}
	if !queued && (!due.Valid || due.Int64 > now) {
		c.reportTallyPending(now, due)
		return 0, due.Int64, ctx.Err()
	}
	if _, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `UPDATE catalog_tally_horizon SET ts=? WHERE id=1 AND ts<?`, now, now); err != nil {
		return 0, 0, err
	}
	afterDue, afterKey := int64(math.MinInt64), int64(math.MinInt64)
	for ctx.Err() == nil {
		n, candidates, lastDue, lastKey, err := c.settlePendingChunk(ctx, d, now, afterDue, afterKey)
		if err != nil {
			return settled, 0, err
		}
		settled += n
		if candidates < tallyPendingBatch {
			break
		}
		afterDue, afterKey = lastDue, lastKey
	}
	var earliest sql.NullInt64
	if err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT MIN(due) FROM catalog_tally_pending`).Scan(&earliest); err != nil {
		return settled, 0, err
	}
	c.reportTallyPending(now, earliest)
	next = earliest.Int64
	if c.tallyUnairedLive(ctx) {
		// The series that aired by now leave the aired stage
		// (tally_unaired.go); the next airing is a release too.
		unmarked, aired, err := c.settleUnaired(ctx, d, now)
		settled += unmarked
		if err != nil {
			return settled, 0, err
		}
		if aired != 0 && (next == 0 || aired < next) {
			next = aired
		}
	}
	return settled, next, ctx.Err()
}

// settlePendingChunk settles up to tallyPendingBatch pending rows due by
// now after (afterDue, afterKey), skipping on PostgreSQL the titles a
// writer holds.
func (c *Catalog) settlePendingChunk(ctx context.Context, d store.Dialect, now, afterDue, afterKey int64) (settled, candidates int, lastDue, lastKey int64, err error) {
	unairedLive := c.tallyUnairedLive(ctx)
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer tx.Rollback()
	// A range of the (due,key) index from the cursor: the rows before it
	// are settled, and the rows due later are never read.
	rows, err := tx.QueryContext(ctx, `SELECT due,key FROM catalog_tally_pending WHERE due<=? AND (due,key)>(?,?) ORDER BY due,key LIMIT ?`,
		now, afterDue, afterKey, tallyPendingBatch)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var keys []int64
	for rows.Next() {
		if err := rows.Scan(&lastDue, &lastKey); err != nil {
			rows.Close()
			return 0, 0, 0, 0, err
		}
		keys = append(keys, lastKey)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, 0, 0, err
	}
	if len(keys) == 0 {
		return 0, 0, 0, 0, nil
	}
	held := keys
	if d == store.Postgres {
		locked, err := lockTitles(ctx, tx, keys)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		held = nil
		for _, k := range keys {
			if locked[k] {
				held = append(held, k)
			}
		}
	}
	var due []int64
	if len(held) > 0 {
		// Read again under the locks: a write committed since the
		// candidates were read may have moved or settled a title.
		in, args := int64List(held)
		if err := scanKeys(ctx, tx, &due, `SELECT key FROM catalog_tally_pending WHERE key IN (`+in+`) AND due<=?`, append(args, now)...); err != nil {
			return 0, 0, 0, 0, err
		}
	}
	if err := settlePending(ctx, tx, due); err != nil {
		return 0, 0, 0, 0, err
	}
	if unairedLive {
		// A settled series that has not aired enters the aired stage.
		if err := markUnaired(ctx, tx, due); err != nil {
			return 0, 0, 0, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, 0, err
	}
	return len(due), len(keys), lastDue, lastKey, nil
}

func (c *Catalog) reportTallyPending(now int64, earliest sql.NullInt64) {
	p := c.tallyPendingHealth.Load()
	if p == nil || *p == nil {
		return
	}
	problem := ""
	if earliest.Valid && earliest.Int64 <= now-int64(tallyPendingStall/time.Second) {
		problem = fmt.Sprintf("library totals have not caught up with releases since %s", time.Unix(earliest.Int64, 0).UTC().Format(time.RFC3339))
	}
	if was := c.tallyPendingProblem.Load(); (was == nil && problem == "") || (was != nil && *was == problem) {
		return
	}
	c.tallyPendingProblem.Store(&problem)
	(*p)(problem)
}

// pendingArms are a read's correction for the release cut once every member
// released after H is pending: the pending rows due by now, and the settled
// titles released in the last hour or after H's lag. upcomingMovies keeps
// every pending movie (they are admitted).
func (c *Catalog) pendingArms(types []string, upcomingMovies bool) ([]string, []any) {
	now := c.now()
	arms := []string{`SELECT key FROM catalog_tally_pending WHERE due<=?`}
	args := []any{now.Unix()}
	if upcomingMovies && hasType(types, "movie") {
		// Admitted upcoming movies are the pending movies released after
		// now (step 3 counts them in their own rows).
		arms = append(arms, `SELECT tp.key FROM catalog_tally_pending tp WHERE tp.due>? AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=tp.key AND t.type='movie')`)
		args = append(args, now.Unix())
	}
	arms = append(arms, `SELECT key FROM catalog_titles WHERE type IN (`+placeholders(len(types))+`) AND released_ts>? AND released_ts<=`+tallyHorizonSQL)
	for _, typ := range types {
		args = append(args, typ)
	}
	args = append(args, now.Add(-time.Hour).Unix())
	return arms, args
}

func hasType(types []string, typ string) bool {
	for _, t := range types {
		if t == typ {
			return true
		}
	}
	return false
}
