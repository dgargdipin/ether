package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// The aired stage of the library tallies.
//
// A library under the date fallback's "has aired" gate (GateShowAired)
// admits a series released before the gate's premiere window once it has
// aired: once catalog_show_aired's aired_at has passed (show_aired.go).
// aired_at is the one definition of that fact; the episode summary's
// first_air was the instant of one of its inputs (the first regular
// episode) and is retired here. Counting a gated series library from the
// tally and correcting over every series not yet aired made that
// correction every announced series.
//
// A settled tally series (released at or before the horizon H,
// tally_pending.go) that has not aired by H is unaired: it has a row in
// catalog_tally_unaired (its key, and due, its aired_at, or never), and
// besides its rows in the tallies it adds the same rows under the type
// 'show_unaired', and its episode weight under 'episode_unaired'. A gated
// read takes those from the series rows, so it counts settled aired series
// only. Whether a series is unaired is judged from its own row, its aired_at
// and H, never from the pending set, so these triggers and the pending
// set's run in any order: each takes out what the row's marker added and
// adds back what the row now earns.
//
//   - The title triggers restage a series row that changes; the genre,
//     country and studio triggers follow a marked series' pairs; the
//     catalog_show_aired triggers restage a series whose aired_at changes
//     (at commit, where that table is kept); the episode summary trigger
//     follows a marked series' weight.
//   - The settle pass (settleTallyPending) unmarks the series that aired by
//     now, and marks the series it settles that have not aired.
//
// A gated read corrects over the unaired rows due by now, the series that
// aired in the last hour or after H's lag, and the series released within
// the gate's premiere window. None of them grows with the library.
//
// Version 1 creates the table and the triggers and stops computing first_air.
// Version 2 marks the settled series that have not aired, in chunks after
// the server listens. Until it is recorded, gated reads correct over every
// series not yet aired, as before (tallyUnairedReady).
const (
	tallyUnairedComponent   = "catalog_tally_unaired"
	tallyUnairedWriters     = 1
	tallyUnairedBackfill    = 2
	tallyUnairedKeyedAiring = 4 // version 3 installs pending title work
	// tallyUnairedNever is due for a series without an airing fact.
	tallyUnairedNever int64 = math.MaxInt64
	// tallyUnairedType and episodeUnairedType are the tally types the
	// unaired series add their rows under.
	tallyUnairedType   = "show_unaired"
	episodeUnairedType = "episode_unaired"
)

var tallyUnairedNeverSQL = strconv.FormatInt(tallyUnairedNever, 10)

// unairedAiredOf is aired_at of the series alias.
func unairedAiredOf(a string) string {
	return `(SELECT sa.aired_at FROM catalog_show_aired sa WHERE sa.key=` + a + `key)`
}

// unairedQualifies is "the row alias is a settled tally series that has not
// aired by H", with aired its aired_at.
func unairedQualifies(a, aired string) string {
	return a + `type='show' AND ` + tallyMemberSQL(a) + ` AND ` + a + `released_ts<=` + tallyHorizonSQL +
		` AND (` + aired + ` IS NULL OR ` + aired + `>` + tallyHorizonSQL + `)`
}

func unairedDue(aired string) string {
	return `COALESCE(` + aired + `,` + tallyUnairedNeverSQL + `)`
}

// unairedKnownSQL is "the series alias has a catalog_show_aired row". A
// new series has none until the write commits, and catalog_show_aired's
// insert then restages it: its title insert marks nothing. One deleted
// and inserted again in the same transaction keeps its row, unchanged.
func unairedKnownSQL(a string) string {
	return `EXISTS (SELECT 1 FROM catalog_show_aired sk WHERE sk.key=` + a + `key)`
}

// unairedMarkedSQL is "the series alias is marked unaired".
func unairedMarkedSQL(a string) string {
	return `EXISTS (SELECT 1 FROM catalog_tally_unaired tu WHERE tu.key=` + a + `key)`
}

// unairedTitleRows adds sign × the unaired rows of the series alias where
// cond holds: its tally rows under tallyUnairedType, and its episode weight.
func unairedTitleRows(a, sign, cond string) string {
	rows := strings.ReplaceAll(tallyTitleRows(a, sign, cond), "SELECT "+a+"type,", "SELECT '"+tallyUnairedType+"',")
	return rows + "\n" + unairedEpisodeRow(a+"key", sign, cond)
}

// unairedEpisodeRow adds sign × the episode weight of the series key.
func unairedEpisodeRow(key, sign, cond string) string {
	return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT '` + episodeUnairedType + `','',0,` + sign + `*p.known*p.included
 FROM catalog_episode_library_parent p WHERE p.show_key=` + key + ` AND p.known*p.included<>0 AND ` + cond + `;`
}

// unairedPairRow adds sign × a genre, country or studio row's unaired row
// when its series is marked.
func unairedPairRow(table, col, a, sign string) string {
	cond := tallyMemberSQL("t.") + ` AND ` + unairedMarkedSQL("t.")
	if table == "catalog_genres" {
		return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT '` + tallyUnairedType + `',` + a + `genre,t.content_rating_rank,` + sign +
			` FROM catalog_titles t WHERE t.key=` + a + `key AND ` + a + `genre<>'' AND ` + cond + `;`
	}
	return `INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT '` + tallyUnairedType + `','` + col + `',` + a + col + `,t.content_rating_rank,` + sign +
		` FROM catalog_titles t WHERE t.key=` + a + `key AND ` + a + col + `<>'' AND ` + cond + `;`
}

// unairedKeyRows adds sign × the unaired rows of the series keys selects.
func unairedKeyRows(keys, sign string) []string {
	var out []string
	for _, q := range tallyKeyRows(keys, sign) {
		out = append(out, strings.Replace(q, "SELECT t.type,", "SELECT '"+tallyUnairedType+"',", 1))
	}
	return append(out, `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d)
 SELECT '`+episodeUnairedType+`','',0,`+sign+`*SUM(p.known*p.included) FROM catalog_episode_library_parent p
 WHERE p.show_key IN (`+keys+`) HAVING SUM(p.known*p.included)<>0`)
}

const tallyUnairedUpdateColumns = `key,type,browsable,adult,release_known,released_ts,content_rating_rank,year,sort_title`

const tallyUnairedChanged = `OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.browsable IS NOT NEW.browsable OR OLD.adult IS NOT NEW.adult
 OR OLD.release_known IS NOT NEW.release_known OR OLD.released_ts IS NOT NEW.released_ts OR OLD.content_rating_rank IS NOT NEW.content_rating_rank
 OR OLD.year IS NOT NEW.year OR OLD.sort_title IS NOT NEW.sort_title`

// The episode summary no longer keeps first_air: aired_at answers "has
// this series aired", and nothing reads first_air.
const tallyUnairedEpisodeSourceView = `CREATE VIEW catalog_episode_library_source AS
 SELECT a.show_key,a.known,CAST(NULL AS BIGINT) AS first_air,
 CASE WHEN t.type='show' AND t.browsable=1 AND t.adult=0 AND t.release_known=1
  AND NOT EXISTS (SELECT 1 FROM catalog_tally_pending tp WHERE tp.key=t.key) THEN 1 ELSE 0 END AS included
 FROM catalog_show_episodes a LEFT JOIN catalog_titles t ON t.key=a.show_key;`

// Episode writes reach the parent summary through catalog_show_episodes.
// The title triggers only need to maintain the weight's inclusion when a
// series changes. The old episode triggers also refreshed first_air.
const episodeParentShowFields = "key,type,browsable,adult,released_ts"

const episodeParentShowChanged = `old.key IS DISTINCT FROM new.key OR old.type IS DISTINCT FROM new.type
 OR old.browsable IS DISTINCT FROM new.browsable OR old.adult IS DISTINCT FROM new.adult
 OR (old.released_ts=0) IS DISTINCT FROM (new.released_ts=0)`

const episodeParentQueue = "catalog_episode_library_parent_pending"

var episodeParentWork = store.SQLiteKeyWork{
	Name:    "episode library parent counts",
	Queue:   episodeParentQueue,
	Columns: []string{"key"},
	Tables:  []string{"catalog_titles", "catalog_show_episodes"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		keys := "SELECT key FROM " + store.SQLiteKeyQueued(episodeParentQueue) + " WHERE id<=?1"
		if _, err := conn.Exec(ctx, "DELETE FROM catalog_episode_library_parent WHERE show_key IN ("+keys+
			") AND NOT EXISTS (SELECT 1 FROM catalog_show_episodes a WHERE a.show_key=catalog_episode_library_parent.show_key)", high); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, episodeParentRefresh("show_key IN ("+keys+")"), high)
		return err
	},
}

func sqliteEpisodeParentShowTriggers() string {
	w := episodeParentWork
	return w.Schema() + `
DROP TRIGGER catalog_episode_library_title_insert;
DROP TRIGGER catalog_episode_library_title_delete;
DROP TRIGGER catalog_episode_library_title_update;
DROP TRIGGER catalog_episode_library_weight_insert;
DROP TRIGGER catalog_episode_library_weight_update;
DROP TRIGGER catalog_episode_library_weight_delete;
CREATE TRIGGER catalog_episode_library_weight_insert AFTER INSERT ON catalog_show_episodes
 BEGIN ` + w.Enqueue("new.show_key") + ` END;
CREATE TRIGGER catalog_episode_library_weight_update AFTER UPDATE OF known ON catalog_show_episodes
 WHEN old.known IS NOT new.known BEGIN ` + w.Enqueue("new.show_key") + ` END;
CREATE TRIGGER catalog_episode_library_weight_delete AFTER DELETE ON catalog_show_episodes
 BEGIN ` + w.Enqueue("old.show_key") + ` END;
CREATE TRIGGER catalog_episode_library_title_insert AFTER INSERT ON catalog_titles WHEN new.type='show'
 BEGIN ` + w.Enqueue("new.key") + ` END;
CREATE TRIGGER catalog_episode_library_title_delete AFTER DELETE ON catalog_titles WHEN old.type='show'
 BEGIN ` + w.Enqueue("old.key") + ` END;
CREATE TRIGGER catalog_episode_library_title_update AFTER UPDATE OF ` + episodeParentShowFields + ` ON catalog_titles
 WHEN (old.type='show' OR new.type='show') AND (` + episodeParentShowChanged + `) BEGIN ` +
		w.EnqueueWhen("old.key<>new.key", "old.key") + w.Enqueue("new.key") + ` END;
`
}

func postgresEpisodeParentShowTriggers() string {
	return `
DROP TRIGGER catalog_episode_library_title_insert_delete ON catalog_titles;
DROP TRIGGER catalog_episode_library_title_update ON catalog_titles;
CREATE OR REPLACE FUNCTION catalog_episode_library_title_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  ` + episodeParentRefresh("show_key=new.key") + `
 ELSIF TG_OP='DELETE' THEN
  ` + episodeParentRefresh("show_key=old.key") + `
 ELSE
  ` + episodeParentRefresh("show_key IN (old.key,new.key)") + `
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_title_insert AFTER INSERT ON catalog_titles
 FOR EACH ROW WHEN (new.type='show') EXECUTE FUNCTION catalog_episode_library_title_change();
CREATE TRIGGER catalog_episode_library_title_delete AFTER DELETE ON catalog_titles
 FOR EACH ROW WHEN (old.type='show') EXECUTE FUNCTION catalog_episode_library_title_change();
CREATE TRIGGER catalog_episode_library_title_update AFTER UPDATE OF ` + episodeParentShowFields + ` ON catalog_titles
 FOR EACH ROW WHEN ((old.type='show' OR new.type='show') AND (` + episodeParentShowChanged + `))
 EXECUTE FUNCTION catalog_episode_library_title_change();
`
}

const tallyUnairedTable = `CREATE TABLE catalog_tally_unaired(key BIGINT PRIMARY KEY, due BIGINT NOT NULL);
CREATE INDEX catalog_tally_unaired_due ON catalog_tally_unaired(due,key);
`

const unairedTitleQueue = "catalog_tally_unaired_title_delta"

// Keep the title's dimensions at the moment its marker enters or leaves.
// A later write in the same transaction can already have changed its pairs
// or episode weight. Expand the captured values at commit so those seven
// tally writes do not compile into a catalogue title upsert.
var unairedTitleWork = store.SQLiteKeyWork{
	Name:    "unaired title tally changes",
	Queue:   unairedTitleQueue,
	Columns: []string{"event"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		prefix := `WITH changes AS MATERIALIZED (
 SELECT * FROM ` + unairedTitleQueue + ` WHERE event IN (SELECT event FROM ` + store.SQLiteKeyQueued(unairedTitleQueue) + ` WHERE id<=?1)
 ) `
		if _, err := conn.Exec(ctx, prefix+`INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d)
 SELECT 'show_unaired','',rating_rank,sign FROM changes
 UNION ALL SELECT 'show_unaired',g.value,c.rating_rank,c.sign FROM changes c CROSS JOIN json_each(c.genres) g
 UNION ALL SELECT 'episode_unaired','',0,sign*episodes FROM changes WHERE episodes<>0`, high); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, prefix+`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
 SELECT 'show_unaired','first',bucket,rating_rank,sign FROM changes
 UNION ALL SELECT 'show_unaired','year',CAST(year AS TEXT),rating_rank,sign FROM changes WHERE year>0
 UNION ALL SELECT 'show_unaired','country',g.value,c.rating_rank,c.sign FROM changes c CROSS JOIN json_each(c.countries) g
 UNION ALL SELECT 'show_unaired','studio',g.value,c.rating_rank,c.sign FROM changes c CROSS JOIN json_each(c.studios) g`, high)
		return err
	},
}

const unairedTitleQueueSchema = `CREATE TABLE ` + unairedTitleQueue + `(
 event INTEGER PRIMARY KEY, rating_rank INTEGER NOT NULL, year INTEGER NOT NULL, bucket TEXT NOT NULL,
 sign INTEGER NOT NULL, episodes INTEGER NOT NULL, genres TEXT NOT NULL, countries TEXT NOT NULL, studios TEXT NOT NULL);
`

func sqliteTallyUnairedSchema() string {
	pairs := ""
	for _, p := range [][2]string{{"catalog_genres", "genre"}, {"catalog_countries", "country"}, {"catalog_studios", "studio"}} {
		table, col := p[0], p[1]
		name := "catalog_tally_unaired_" + col
		pairs += `
CREATE TRIGGER ` + name + `_insert AFTER INSERT ON ` + table + ` BEGIN ` + unairedPairRow(table, col, "NEW.", "1") + ` END;
CREATE TRIGGER ` + name + `_delete AFTER DELETE ON ` + table + ` BEGIN ` + unairedPairRow(table, col, "OLD.", "-1") + ` END;
CREATE TRIGGER ` + name + `_update AFTER UPDATE OF key,` + col + ` ON ` + table + ` WHEN OLD.key IS NOT NEW.key OR OLD.` + col + ` IS NOT NEW.` + col + `
 BEGIN ` + unairedPairRow(table, col, "OLD.", "-1") + ` ` + unairedPairRow(table, col, "NEW.", "1") + ` END;`
	}
	newAired := unairedAiredOf("NEW.")
	oldMarked := unairedMarkedSQL("OLD.")
	newQualifies := unairedQualifies("NEW.", newAired)
	return tallyUnairedTable + `DROP VIEW catalog_episode_library_source;
` + tallyUnairedEpisodeSourceView + sqliteEpisodeParentShowTriggers() + unairedTitleQueueSchema + `
CREATE VIEW catalog_tally_unaired_change AS SELECT key,due,0 AS removing FROM catalog_tally_unaired WHERE false;
CREATE TRIGGER catalog_tally_unaired_change INSTEAD OF INSERT ON catalog_tally_unaired_change BEGIN
 INSERT INTO ` + unairedTitleQueue + `(rating_rank,year,bucket,sign,episodes,genres,countries,studios)
 SELECT t.content_rating_rank,t.year,` + jumpBucketSQL("t.") + `,1-2*NEW.removing,
  COALESCE((SELECT p.known*p.included FROM catalog_episode_library_parent p WHERE p.show_key=t.key),0),
  (SELECT json_group_array(g.genre) FROM catalog_genres g WHERE g.key=t.key AND g.genre<>''),
  (SELECT json_group_array(c.country) FROM catalog_countries c WHERE c.key=t.key AND c.country<>''),
  (SELECT json_group_array(s.studio) FROM catalog_studios s WHERE s.key=t.key AND s.studio<>'')
 FROM catalog_titles t WHERE t.key=NEW.key;
 DELETE FROM catalog_tally_unaired WHERE key=NEW.key AND NEW.removing=1;
 INSERT INTO catalog_tally_unaired(key,due) SELECT NEW.key,NEW.due WHERE NEW.removing=0;
END;
CREATE TRIGGER catalog_tally_unaired_title_insert AFTER INSERT ON catalog_titles WHEN NEW.type='show' AND ` + unairedKnownSQL("NEW.") + ` AND ` + newQualifies + ` BEGIN
 INSERT INTO catalog_tally_unaired_change(key,due,removing) VALUES(NEW.key,` + unairedDue(newAired) + `,0);
END;
CREATE TRIGGER catalog_tally_unaired_title_delete BEFORE DELETE ON catalog_titles WHEN OLD.type='show' AND ` + oldMarked + ` BEGIN
 INSERT INTO catalog_tally_unaired_change(key,removing) VALUES(OLD.key,1);
END;
CREATE TRIGGER catalog_tally_unaired_title_before_update BEFORE UPDATE OF ` + tallyUnairedUpdateColumns + ` ON catalog_titles
WHEN OLD.type='show' AND (` + tallyUnairedChanged + `) AND ` + oldMarked + ` BEGIN
 INSERT INTO catalog_tally_unaired_change(key,removing) VALUES(OLD.key,1);
END;
CREATE TRIGGER catalog_tally_unaired_title_update AFTER UPDATE OF ` + tallyUnairedUpdateColumns + ` ON catalog_titles
WHEN NEW.type='show' AND (` + tallyUnairedChanged + `) AND ` + newQualifies + ` BEGIN
 INSERT INTO catalog_tally_unaired_change(key,due,removing) VALUES(NEW.key,` + unairedDue(newAired) + `,0);
END;
` + sqliteUnairedAiredTriggers() + `CREATE TRIGGER catalog_tally_unaired_parent_insert AFTER INSERT ON catalog_episode_library_parent
WHEN NEW.known*NEW.included<>0 AND EXISTS (SELECT 1 FROM catalog_tally_unaired WHERE key=NEW.show_key) BEGIN
 INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) VALUES('` + episodeUnairedType + `','',0,NEW.known*NEW.included);
END;
CREATE TRIGGER catalog_tally_unaired_parent_delete AFTER DELETE ON catalog_episode_library_parent
WHEN OLD.known*OLD.included<>0 AND EXISTS (SELECT 1 FROM catalog_tally_unaired WHERE key=OLD.show_key) BEGIN
 INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) VALUES('` + episodeUnairedType + `','',0,-OLD.known*OLD.included);
END;
CREATE TRIGGER catalog_tally_unaired_parent_update AFTER UPDATE ON catalog_episode_library_parent
WHEN OLD.known*OLD.included<>NEW.known*NEW.included AND EXISTS (SELECT 1 FROM catalog_tally_unaired WHERE key=NEW.show_key) BEGIN
 INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) VALUES('` + episodeUnairedType + `','',0,NEW.known*NEW.included-OLD.known*OLD.included);
END;` + pairs
}

func sqliteUnairedAiredTriggers() string {
	return `CREATE TRIGGER catalog_tally_unaired_aired_insert AFTER INSERT ON catalog_show_aired BEGIN ` + sqliteUnairedRestage("NEW.key", "NEW.aired_at") + ` END;
CREATE TRIGGER catalog_tally_unaired_aired_update AFTER UPDATE OF aired_at ON catalog_show_aired WHEN OLD.aired_at IS NOT NEW.aired_at
 BEGIN ` + sqliteUnairedRestage("NEW.key", "NEW.aired_at") + ` END;
CREATE TRIGGER catalog_tally_unaired_aired_delete AFTER DELETE ON catalog_show_aired BEGIN ` + sqliteUnairedRestage("OLD.key", "NULL") + ` END;
`
}

// Each trigger has exactly one show key. Without statistics, SQLite can
// walk a type or year index to satisfy GROUP BY for each show. Keep the
// title lookup on its INTEGER PRIMARY KEY and the facet joins behind it.
// Multi-key offline tally passes keep their own plans.
func sqliteKeyedAiringTriggers() string {
	rewrite := strings.NewReplacer(
		"FROM catalog_titles t JOIN ", "FROM catalog_titles t NOT INDEXED CROSS JOIN ",
		"FROM catalog_titles t WHERE ", "FROM catalog_titles t NOT INDEXED WHERE ",
	)
	return `DROP TRIGGER IF EXISTS catalog_tally_unaired_aired_insert;
DROP TRIGGER IF EXISTS catalog_tally_unaired_aired_update;
DROP TRIGGER IF EXISTS catalog_tally_unaired_aired_delete;
` + rewrite.Replace(sqliteUnairedAiredTriggers())
}

// sqliteUnairedRestage restages the series key from its title row, with
// aired its aired_at: a marked series that no longer qualifies is unmarked,
// one that still does keeps its rows and takes the new due, and an unmarked
// one that qualifies is marked.
func sqliteUnairedRestage(key, aired string) string {
	qualifies := `EXISTS (SELECT 1 FROM catalog_titles q WHERE q.key=` + key + ` AND ` + unairedQualifies("q.", aired) + `)`
	marked := `EXISTS (SELECT 1 FROM catalog_tally_unaired WHERE key=` + key + `)`
	var b strings.Builder
	for _, q := range unairedKeyRows(`SELECT key FROM catalog_titles WHERE key=`+key+` AND `+marked+` AND NOT `+qualifies, "-1") {
		b.WriteString(q + ";\n")
	}
	b.WriteString(`DELETE FROM catalog_tally_unaired WHERE key=` + key + ` AND NOT ` + qualifies + ";\n")
	b.WriteString(`UPDATE catalog_tally_unaired SET due=` + unairedDue(aired) + ` WHERE key=` + key + ";\n")
	for _, q := range unairedKeyRows(`SELECT key FROM catalog_titles WHERE key=`+key+` AND NOT `+marked+` AND `+qualifies, "1") {
		b.WriteString(q + ";\n")
	}
	b.WriteString(`INSERT INTO catalog_tally_unaired(key,due) SELECT ` + key + `,` + unairedDue(aired) + ` WHERE NOT ` + marked + ` AND ` + qualifies + ";\n")
	return b.String()
}

func postgresTallyUnairedSchema() string {
	pairs := ""
	for _, p := range [][2]string{{"catalog_genres", "genre"}, {"catalog_countries", "country"}, {"catalog_studios", "studio"}} {
		table, col := p[0], p[1]
		name := "catalog_tally_unaired_" + col
		pairs += `
CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP<>'INSERT' THEN PERFORM 1 FROM catalog_titles WHERE key=OLD.key FOR SHARE; ` + unairedPairRow(table, col, "OLD.", "-1") + ` END IF;
IF TG_OP<>'DELETE' THEN PERFORM 1 FROM catalog_titles WHERE key=NEW.key FOR SHARE; ` + unairedPairRow(table, col, "NEW.", "1") + ` END IF;
RETURN NULL; END $$;
CREATE TRIGGER ` + name + ` AFTER INSERT OR DELETE ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION ` + name + `();
CREATE TRIGGER ` + name + `_update AFTER UPDATE OF key,` + col + ` ON ` + table + `
 FOR EACH ROW WHEN (OLD.key IS DISTINCT FROM NEW.key OR OLD.` + col + ` IS DISTINCT FROM NEW.` + col + `) EXECUTE FUNCTION ` + name + `();`
	}
	newAired := unairedAiredOf("NEW.")
	return tallyUnairedTable + `CREATE OR REPLACE ` + strings.TrimPrefix(tallyUnairedEpisodeSourceView, "CREATE ") + postgresEpisodeParentShowTriggers() + `
CREATE TABLE catalog_tally_unaired_pending(id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,key BIGINT NOT NULL);
CREATE FUNCTION catalog_tally_unaired_title() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN
  IF EXISTS (SELECT 1 FROM catalog_tally_unaired WHERE key=OLD.key) THEN
   ` + unairedTitleRows("OLD.", "-1", "TRUE") + `
   DELETE FROM catalog_tally_unaired WHERE key=OLD.key;
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  IF (TG_OP='UPDATE' OR ` + unairedKnownSQL("NEW.") + `) AND ` + unairedQualifies("NEW.", newAired) + ` THEN
   ` + unairedTitleRows("NEW.", "1", "TRUE") + `
   INSERT INTO catalog_tally_unaired(key,due) VALUES(NEW.key,` + unairedDue(newAired) + `);
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_tally_unaired_title_insert AFTER INSERT ON catalog_titles
 FOR EACH ROW WHEN (NEW.type='show' AND NEW.browsable=1 AND NEW.adult=0) EXECUTE FUNCTION catalog_tally_unaired_title();
CREATE TRIGGER catalog_tally_unaired_title_delete AFTER DELETE ON catalog_titles
 FOR EACH ROW WHEN (OLD.type='show') EXECUTE FUNCTION catalog_tally_unaired_title();
CREATE TRIGGER catalog_tally_unaired_title_update AFTER UPDATE OF ` + tallyUnairedUpdateColumns + ` ON catalog_titles
 FOR EACH ROW WHEN ((` + pgDistinct(tallyUnairedChanged) + `) AND (OLD.type='show' OR NEW.type='show'))
 EXECUTE FUNCTION catalog_tally_unaired_title();
-- A deferred airing refresh already holds the airing lock. A show writer
-- can hold the title row while waiting on that lock. Queue this key when the
-- title row is busy, so the deferred refresh never closes that lock cycle.
CREATE FUNCTION catalog_tally_unaired_restage(series_key BIGINT, series_aired BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 ` + sqliteUnairedRestage("series_key", "series_aired") + `
END $$;
CREATE FUNCTION catalog_tally_unaired_aired() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE series_key BIGINT; series_aired BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN series_key:=OLD.key; series_aired:=NULL; ELSE series_key:=NEW.key; series_aired:=NEW.aired_at; END IF;
 PERFORM 1 FROM catalog_titles WHERE key=series_key FOR SHARE SKIP LOCKED;
 IF FOUND THEN
  PERFORM catalog_tally_unaired_restage(series_key,series_aired);
 ELSIF EXISTS (SELECT 1 FROM catalog_titles WHERE key=series_key) THEN
  INSERT INTO catalog_tally_unaired_pending(key) VALUES(series_key);
  PERFORM catalog_queue_commit(current_schema());
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_tally_unaired_aired AFTER INSERT OR DELETE ON catalog_show_aired
 FOR EACH ROW EXECUTE FUNCTION catalog_tally_unaired_aired();
CREATE TRIGGER catalog_tally_unaired_aired_update AFTER UPDATE OF aired_at ON catalog_show_aired
 FOR EACH ROW WHEN (OLD.aired_at IS DISTINCT FROM NEW.aired_at) EXECUTE FUNCTION catalog_tally_unaired_aired();
CREATE FUNCTION catalog_tally_unaired_parent() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE change BIGINT := 0; k BIGINT;
BEGIN
 IF TG_OP<>'INSERT' THEN change:=change-OLD.known*OLD.included; k:=OLD.show_key; END IF;
 IF TG_OP<>'DELETE' THEN change:=change+NEW.known*NEW.included; k:=NEW.show_key; END IF;
 IF change<>0 AND EXISTS (SELECT 1 FROM catalog_tally_unaired WHERE key=k) THEN
  INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) VALUES('` + episodeUnairedType + `','',0,change);
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_tally_unaired_parent AFTER INSERT OR UPDATE OR DELETE ON catalog_episode_library_parent
 FOR EACH ROW EXECUTE FUNCTION catalog_tally_unaired_parent();` + pairs
}

func init() {
	store.RegisterAfterVersion(tallyUnairedComponent, tallyUnairedWriters, tallyPendingComponent, tallyPendingWriters)
	store.RegisterAfterVersion(tallyUnairedComponent, tallyUnairedWriters, showAiredComponent, showAiredVersion)
	store.RegisterAfterVersion(tallyUnairedComponent, tallyUnairedWriters, "catalog_episode_library_count", 2)
	store.Register(tallyUnairedComponent, tallyUnairedWriters, sqliteTallyUnairedSchema())
	store.RegisterDialect(tallyUnairedComponent, tallyUnairedWriters, store.Postgres, postgresTallyUnairedSchema())
	store.Register(tallyUnairedComponent, tallyUnairedBackfill, "")
	store.RegisterSQLiteChunks(tallyUnairedComponent, tallyUnairedBackfill, markUnairedChunks(store.SQLite))
	store.RegisterPostgresChunks(tallyUnairedComponent, tallyUnairedBackfill, markUnairedChunks(store.Postgres))
	store.Register(tallyUnairedComponent, tallyUnairedKeyedAiring, sqliteKeyedAiringTriggers())
	store.RegisterDialect(tallyUnairedComponent, tallyUnairedKeyedAiring, store.Postgres, "SELECT 1;")
	store.RegisterLocalTable("catalog_tally_unaired")
	store.RegisterLocalTable("catalog_tally_unaired_pending")
	store.RegisterLocalTable(episodeParentQueue)
	store.RegisterLocalTable(unairedTitleQueue)
	episodeParentWork.Register()
	unairedTitleWork.Register()
	pending, repair := store.SQLiteKeyWorkRepair(episodeParentWork, unairedTitleWork)
	store.RegisterSQLiteRepair(tallyUnairedComponent, tallyUnairedWriters, pending, repair)
	// After the tallies, the pending set and catalog_show_aired are
	// rebuilt from the restored titles, mark the unaired series.
	store.RegisterRestore(tallyUnairedComponent, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			return stageUnairedOffline(ctx, tx, store.RestoreDialect(ctx))
		}, nil
	}, "catalog_tally_unaired", "catalog_tally_unaired_pending", episodeParentQueue, unairedTitleQueue)
}

func tallyUnairedTableExists(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, d store.Dialect) (bool, error) {
	q := `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='catalog_tally_unaired'`
	if d == store.Postgres {
		q = `SELECT COUNT(*) FROM pg_catalog.pg_tables WHERE schemaname=current_schema() AND tablename='catalog_tally_unaired'`
	}
	var n int
	err := tx.QueryRowContext(ctx, q).Scan(&n)
	return n > 0, err
}

// clearUnairedOffline empties the unaired set without touching the
// tallies, for a rebuild about to recount them: the recount has no unaired
// rows, as the set it starts from.
func clearUnairedOffline(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	if ok, err := tallyUnairedTableExists(ctx, tx, d); err != nil || !ok {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM catalog_tally_unaired`)
	return err
}

// stageUnairedOffline marks every settled series that has not aired by H,
// for a rebuild that has counted the tallies, staged the pending set and
// rebuilt catalog_show_aired: the series marked meanwhile (by the
// catalog_show_aired triggers) give their rows back, and the set is marked
// afresh in one statement each.
func stageUnairedOffline(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	if ok, err := tallyUnairedTableExists(ctx, tx, d); err != nil || !ok {
		return err
	}
	stmts := unairedKeyRows(`SELECT key FROM catalog_tally_unaired`, "-1")
	stmts = append(stmts,
		`DELETE FROM catalog_tally_unaired`,
		`INSERT INTO catalog_tally_unaired(key,due) SELECT t.key,`+unairedDue(unairedAiredOf("t."))+` FROM catalog_titles t
 WHERE t.type='show' AND `+unairedQualifies("t.", unairedAiredOf("t."))+` AND NOT `+tallyPendingSQL("t."),
	)
	stmts = append(stmts, unairedKeyRows(`SELECT key FROM catalog_tally_unaired`, "1")...)
	if d == store.Postgres {
		stmts = append(stmts, "DELETE FROM catalog_tally_unaired_pending")
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// markUnaired marks the keys (settled series, under their locks) that have
// not aired by H and are not marked.
func markUnaired(ctx context.Context, tx *sql.Tx, keys []int64) error {
	if len(keys) == 0 {
		return nil
	}
	in, args := int64List(keys)
	var marked []int64
	if err := scanKeys(ctx, tx, &marked, `SELECT t.key FROM catalog_titles t WHERE t.key IN (`+in+`) AND `+
		unairedQualifies("t.", unairedAiredOf("t."))+` AND NOT `+unairedMarkedSQL("t.")+` AND NOT `+tallyPendingSQL("t."), args...); err != nil || len(marked) == 0 {
		return err
	}
	in, args = int64List(marked)
	for _, q := range unairedKeyRows(in, "1") {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_tally_unaired(key,due) SELECT t.key,`+unairedDue(unairedAiredOf("t."))+` FROM catalog_titles t WHERE t.key IN (`+in+`)`, args...)
	return err
}

// unmarkAired unmarks the keys (marked series, under their locks) that have
// aired by H.
func unmarkAired(ctx context.Context, tx *sql.Tx, keys []int64) (int, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	in, args := int64List(keys)
	var aired []int64
	if err := scanKeys(ctx, tx, &aired, `SELECT u.key FROM catalog_tally_unaired u WHERE u.key IN (`+in+`) AND NOT EXISTS (
		SELECT 1 FROM catalog_titles t WHERE t.key=u.key AND `+unairedQualifies("t.", unairedAiredOf("t."))+`)`, args...); err != nil || len(aired) == 0 {
		return 0, err
	}
	in, args = int64List(aired)
	for _, q := range unairedKeyRows(in, "-1") {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return 0, err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM catalog_tally_unaired WHERE key IN (`+in+`)`, args...)
	return len(aired), err
}

// markUnairedChunks is version 2: mark the settled series that have not
// aired by H, from catalog_show_aired's indexes, at most tallyPendingBatch
// series a transaction: first those without an airing fact, by key, then
// those airing after H, by (aired_at, key). The cursor is
// "never|key" or "later|aired_at|key".
func markUnairedChunks(dialect store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "never|" + strconv.FormatInt(math.MinInt64, 10), false, nil
		}
		parts := strings.Split(cursor, "|")
		var keys []int64
		var next string
		switch {
		case parts[0] == "never" && len(parts) == 2:
			after, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				return "", false, err
			}
			if err := scanKeys(ctx, tx, &keys, `SELECT key FROM catalog_show_aired WHERE aired_at IS NULL AND key>? ORDER BY key LIMIT ?`, after, tallyPendingBatch); err != nil {
				return "", false, err
			}
			if len(keys) == 0 {
				return "later|" + strconv.FormatInt(math.MinInt64, 10) + "|" + strconv.FormatInt(math.MinInt64, 10), false, nil
			}
			next = "never|" + strconv.FormatInt(keys[len(keys)-1], 10)
		case parts[0] == "later" && len(parts) == 3:
			at, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				return "", false, err
			}
			after, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil {
				return "", false, err
			}
			rows, err := tx.QueryContext(ctx, `SELECT aired_at,key FROM catalog_show_aired WHERE aired_at>`+tallyHorizonSQL+`
 AND (aired_at,key)>(?,?) ORDER BY aired_at,key LIMIT ?`, at, after, tallyPendingBatch)
			if err != nil {
				return "", false, err
			}
			var lastAt int64
			for rows.Next() {
				var k int64
				if err := rows.Scan(&lastAt, &k); err != nil {
					rows.Close()
					return "", false, err
				}
				keys = append(keys, k)
			}
			if err := rows.Err(); err != nil {
				return "", false, err
			}
			if len(keys) == 0 {
				return "", true, nil
			}
			next = "later|" + strconv.FormatInt(lastAt, 10) + "|" + strconv.FormatInt(keys[len(keys)-1], 10)
		default:
			return "", false, fmt.Errorf("catalog: tally unaired cursor %q", cursor)
		}
		held := keys
		if dialect == store.Postgres {
			// Wait for the first title before holding any title lock. The
			// migration runner requires progress on every committed chunk.
			if _, err := tx.ExecContext(ctx, `SELECT key FROM catalog_titles WHERE key=? FOR UPDATE`, keys[0]); err != nil {
				return "", false, err
			}
			// Mark only up to the first series a writer holds: the cursor
			// stops before it, and a later chunk takes it.
			locked, err := lockTitles(ctx, tx, keys)
			if err != nil {
				return "", false, err
			}
			held = keys[:1]
			for _, k := range keys[1:] {
				if !locked[k] {
					break
				}
				held = append(held, k)
			}
			if len(held) < len(keys) {
				last := held[len(held)-1]
				if parts[0] == "never" {
					next = "never|" + strconv.FormatInt(last, 10)
				} else {
					var at int64
					if err := tx.QueryRowContext(ctx, `SELECT aired_at FROM catalog_show_aired WHERE key=?`, last).Scan(&at); err != nil {
						return "", false, err
					}
					next = "later|" + strconv.FormatInt(at, 10) + "|" + strconv.FormatInt(last, 10)
				}
			}
		}
		return next, false, markUnaired(ctx, tx, held)
	}
}

// tallyUnairedReady reports whether every unaired series is marked
// (version 2): only then may a gated read take the unaired rows from the
// series rows and re-check just the bounded arms.
func (c *Catalog) tallyUnairedReady(ctx context.Context) bool {
	return c.tallyUnairedApplied(ctx, tallyUnairedBackfill)
}

// tallyUnairedLive reports whether the triggers keep the unaired set
// (version 1): the settle pass must then keep it too.
func (c *Catalog) tallyUnairedLive(ctx context.Context) bool {
	return c.tallyUnairedApplied(ctx, tallyUnairedWriters)
}

func (c *Catalog) tallyUnairedApplied(ctx context.Context, version int) bool {
	done := &c.tallyUnairedLiveDone
	if version == tallyUnairedBackfill {
		done = &c.tallyUnairedReadyDone
	}
	if done.Load() {
		return true
	}
	ready, _ := reqmemo.Do(ctx, "catalog:tally-unaired:"+strconv.Itoa(version), func() (bool, error) {
		applied, err := store.Applied(ctx, c.db, tallyUnairedComponent, version)
		if err != nil || !applied {
			return false, nil
		}
		done.Store(true)
		return true, nil
	})
	return ready
}

// settleUnaired unmarks the series due by now that have aired by H, at
// most tallyPendingBatch a transaction, skipping on PostgreSQL the series
// a writer holds: how many it unmarked, and the earliest due left (0 for
// none).
func (c *Catalog) settleUnaired(ctx context.Context, d store.Dialect, now int64) (unmarked int, next int64, err error) {
	if d == store.Postgres {
		unmarked, err = c.foldUnairedRestages(ctx)
		if err != nil {
			return unmarked, 0, err
		}
	}
	afterDue, afterKey := int64(math.MinInt64), int64(math.MinInt64)
	for ctx.Err() == nil {
		n, candidates, lastDue, lastKey, err := c.settleUnairedChunk(ctx, d, now, afterDue, afterKey)
		if err != nil {
			return unmarked, 0, err
		}
		unmarked += n
		if candidates < tallyPendingBatch {
			break
		}
		afterDue, afterKey = lastDue, lastKey
	}
	var earliest sql.NullInt64
	if err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT MIN(due) FROM catalog_tally_unaired WHERE due<`+tallyUnairedNeverSQL).Scan(&earliest); err != nil {
		return unmarked, 0, err
	}
	return unmarked, earliest.Int64, ctx.Err()
}

// foldUnairedRestages works only the airing changes that could not take the
// title lock at commit. Reads correct those keys until the fold claims them.
func (c *Catalog) foldUnairedRestages(ctx context.Context) (int, error) {
	const candidates = `SELECT id,key FROM catalog_tally_unaired_pending WHERE id>? ORDER BY id LIMIT ?`
	const claim = `WITH candidates AS MATERIALIZED (` + candidates + `),
 locked AS MATERIALIZED (
   SELECT t.key FROM catalog_titles t WHERE t.key IN (SELECT key FROM candidates)
   ORDER BY t.key FOR UPDATE SKIP LOCKED
 ), taken AS (
   DELETE FROM catalog_tally_unaired_pending p USING candidates c WHERE p.id=c.id
   AND (p.key IN (SELECT key FROM locked) OR NOT EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.key))
   RETURNING p.key
 ), restaged AS MATERIALIZED (
   SELECT catalog_tally_unaired_restage(t.key,(SELECT a.aired_at FROM catalog_show_aired a WHERE a.key=t.key))
   FROM (SELECT DISTINCT key FROM taken) t WHERE t.key IN (SELECT key FROM locked)
 )
 SELECT COALESCE((SELECT MAX(id) FROM candidates),0),(SELECT COUNT(*) FROM candidates),(SELECT COUNT(*) FROM restaged)`
	var after int64
	var total int
	for {
		var candidates, changed int
		if err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, claim, after, tallyPendingBatch).Scan(&after, &candidates, &changed); err != nil {
			return total, err
		}
		total += changed
		if candidates < tallyPendingBatch {
			return total, nil
		}
	}
}

func (c *Catalog) settleUnairedChunk(ctx context.Context, d store.Dialect, now, afterDue, afterKey int64) (unmarked, candidates int, lastDue, lastKey int64, err error) {
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT due,key FROM catalog_tally_unaired WHERE due<=? AND (due,key)>(?,?) ORDER BY due,key LIMIT ?`,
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
	if err := rows.Err(); err != nil {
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
	n, err := unmarkAired(ctx, tx, held)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return n, len(keys), lastDue, lastKey, tx.Commit()
}

// airedArms are a gated read's correction for the "has aired" gate: the
// series released within the gate's premiere window, which it judges by
// episode, and the series whose aired_at the tally may disagree with.
//
// Once every unaired series is marked (s.unaired), those are the marked
// series due by the read's clock and the series that aired after
// airedCutoff, an hour before it, up to H; none of them grows with the
// library. Before, they are every series airing after airedCutoff or
// without an airing fact.
func (c *Catalog) airedArms(s tallyShape, f core.Filter) ([]string, []any) {
	now := c.now().Unix()
	gNow := gateNowTS(f, now)
	airedCutoff := min(now, gNow) - int64(time.Hour/time.Second)
	if !s.unaired {
		return []string{`SELECT key FROM catalog_titles WHERE type='show' AND released_ts>?`,
				`SELECT key FROM catalog_show_aired WHERE aired_at>?`,
				`SELECT key FROM catalog_show_aired WHERE aired_at IS NULL`},
			[]any{f.ShowGateCutoff, airedCutoff}
	}
	// A series released after now is pending, kept out of the tally and
	// failing the gate; one released by now within the window is re-checked.
	clock := max(now, gNow)
	arms := []string{
		`SELECT key FROM catalog_titles WHERE type='show' AND released_ts>? AND released_ts<=?`,
		`SELECT key FROM catalog_tally_unaired WHERE due<=?`,
		`SELECT key FROM catalog_show_aired WHERE aired_at>? AND aired_at<=` + tallyHorizonSQL,
	}
	if store.DialectOf(c.db) == store.Postgres {
		arms = append(arms, `SELECT key FROM catalog_tally_unaired_pending`)
	}
	return arms, []any{
		f.ShowGateCutoff, clock, clock, airedCutoff,
	}
}
