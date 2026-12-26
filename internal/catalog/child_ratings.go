package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const unratedChild = "type IN ('season','episode') AND content_rating='' AND enforcement_rating='' AND content_rating_source<>'manual'"
const noChildRatingOverride = "NOT EXISTS (SELECT 1 FROM catalog_title_overrides o WHERE o.key=catalog_titles.key AND o.field='contentRating')"
const inheritRank = "(SELECT p.content_rating_rank FROM catalog_titles p WHERE p.key=catalog_titles.show_key AND p.type='show')"

// The providers copy the series certificate into their converted children.
// Advance those copies when all five facts match the previous parent.
// Keep independently rated and owner-edited children.
const copiedParentRating = `show_key=OLD.key AND type IN ('season','episode') AND manual_type=''
 AND content_rating_source<>'manual'
 AND (OLD.content_rating<>'' OR OLD.enforcement_rating<>'')
 AND content_rating=OLD.content_rating AND content_rating_rank=OLD.content_rating_rank
 AND content_rating_source=OLD.content_rating_source AND enforcement_rating=OLD.enforcement_rating AND certifications=OLD.certifications
 AND ` + noChildRatingOverride

const inheritedParentRatingUpdate = `
UPDATE catalog_titles SET content_rating=NEW.content_rating,content_rating_rank=NEW.content_rating_rank,
 content_rating_source=NEW.content_rating_source,enforcement_rating=NEW.enforcement_rating,certifications=NEW.certifications
 WHERE ` + copiedParentRating + `;`

const clearDeletedParentRating = `
UPDATE catalog_titles SET content_rating_rank=0
 WHERE show_key=OLD.key AND ` + unratedChild + ` AND ` + noChildRatingOverride + ` AND content_rating_rank<>0;
UPDATE catalog_titles SET content_rating='',content_rating_rank=0,content_rating_source='',enforcement_rating='',certifications=''
 WHERE ` + copiedParentRating + `;`

const parentRatingCols = "content_rating,content_rating_rank,content_rating_source,enforcement_rating,certifications"
const parentRatingChanged = `OLD.content_rating IS DISTINCT FROM NEW.content_rating
 OR OLD.content_rating_rank IS DISTINCT FROM NEW.content_rating_rank
 OR OLD.content_rating_source IS DISTINCT FROM NEW.content_rating_source
 OR OLD.enforcement_rating IS DISTINCT FROM NEW.enforcement_rating OR OLD.certifications IS DISTINCT FROM NEW.certifications`

const (
	childRatingComponent = "catalog_child_rating_projection"
	childRatingVersion   = 1
	// childRatingVersionWriterInherit moves SQLite inheritance on insert
	// from triggers into the catalogue writers.
	childRatingVersionWriterInherit = 2
	// childRatingVersionQueue makes the SQLite UPDATE triggers queue their
	// copies for the commit (child_rating_queue.go).
	childRatingVersionQueue = 3
)

// Projection version 1 installed the triggers and backfilled the then-current
// scale (3). Record that scale separately, and index ranks that prove the
// stored data has since drifted (for example after a rollback).
const (
	ratingScaleComponent    = "catalog_rating_rank_scale"
	ratingScaleV3           = 3
	ratingScaleV3Drift      = "content_rating_rank < 0 OR content_rating_rank > 6"
	ratingScaleV3DriftIndex = "catalog_titles_rating_scale_3_drift"
)

func init() {
	store.RegisterAfter(childRatingComponent, "catalog")
	store.Register(childRatingComponent, childRatingVersion, "")
	store.RegisterAfterVersion(ratingScaleComponent, ratingScaleV3, childRatingComponent, childRatingVersion)
	store.Register(ratingScaleComponent, ratingScaleV3, `CREATE INDEX IF NOT EXISTS `+ratingScaleV3DriftIndex+
		` ON catalog_titles(key) WHERE `+ratingScaleV3Drift)
	registerChunks := func(pg bool) func(context.Context, *sql.Tx, string) (string, bool, error) {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			if cursor == "" {
				ddl := sqliteChildRatingTriggers()
				if pg {
					ddl = postgresChildRatingTriggers()
				}
				_, err := tx.ExecContext(ctx, ddl)
				return "start", false, err
			}
			if cursor == "start" {
				cursor = ""
			}
			return migrateChildRatingChunk(ctx, tx, cursor)
		}
	}
	store.RegisterSQLiteChunks(childRatingComponent, childRatingVersion, registerChunks(false))
	store.RegisterPostgresChunks(childRatingComponent, childRatingVersion, registerChunks(true))
	// Version 2 drops the SQLite INSERT triggers. Their UPDATE of
	// catalog_titles compiled every rank-watching UPDATE trigger into each
	// title INSERT; the writers now inherit ratings set-based instead.
	store.Register(childRatingComponent, childRatingVersionWriterInherit, "")
	store.RegisterSQLiteApply(childRatingComponent, childRatingVersionWriterInherit, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, sqliteChildRatingTriggers())
		return err
	})
	// Version 3 replaces the bodies of the SQLite UPDATE and DELETE
	// triggers. All were UPDATEs of catalog_titles, which SQLite compiled,
	// with every trigger they can fire, into each title upsert and delete.
	// They now record the change, and the copies run once for the write
	// before it commits.
	store.Register(childRatingComponent, childRatingVersionQueue, "")
	store.RegisterSQLiteApply(childRatingComponent, childRatingVersionQueue, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, sqliteChildRatingTriggers())
		return err
	})
	store.RegisterSQLiteRepair(childRatingComponent, childRatingVersionQueue,
		sqliteRatingPendingAny, repairSQLiteRatingQueueBatch)
	// The queue holds only changes whose copies have not committed.
	store.RegisterLocalTable("catalog_rating_pending")
	store.RegisterRestore(childRatingComponent, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, childRatingComponent) < childRatingVersion {
			return migrateChildRatingsTx, nil
		}
		// The source ranked every title and kept the ranks with its writes,
		// so the dump carries them. Only a rank marker an older binary left
		// on another scale means they were ranked differently: one row.
		return func(ctx context.Context, tx *sql.Tx) error {
			var marker string
			err := tx.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, ratingRankedKey).Scan(&marker)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && marker == ratingLevels) {
				return nil
			}
			if err != nil {
				return err
			}
			return migrateChildRatingsTx(ctx, tx)
		}, nil
	})
}

func migrateChildRatingsTx(ctx context.Context, tx *sql.Tx) error {
	for cursor := ""; ; {
		next, done, err := migrateChildRatingChunk(ctx, tx, cursor)
		if err != nil || done {
			return err
		}
		cursor = next
	}
}

func sqliteChildRatingTriggers() string {
	const childWhen = "NEW.type IN ('season','episode') AND NEW.content_rating='' AND NEW.enforcement_rating='' AND NEW.content_rating_source<>'manual'"
	const childChanged = `OLD.type IS NOT NEW.type OR OLD.show_key IS NOT NEW.show_key
 OR OLD.content_rating IS NOT NEW.content_rating OR OLD.enforcement_rating IS NOT NEW.enforcement_rating
 OR OLD.content_rating_source IS NOT NEW.content_rating_source OR OLD.content_rating_rank IS NOT NEW.content_rating_rank`
	// A row the statement already gave its series' rank needs no copy.
	// Every catalogue write does, so nearly none queue.
	const childDue = `NEW.content_rating_rank IS NOT COALESCE((SELECT p.content_rating_rank FROM catalog_titles p
 WHERE p.key=NEW.show_key AND p.type='show'),0)`
	// No INSERT trigger: SQLite compiles every trigger an UPDATE of
	// catalog_titles can fire into the program of each statement that can
	// fire this one, so an INSERT trigger here put the whole rank-watching
	// UPDATE cascade into every title INSERT and upsert. Inserted rows take
	// their inherited rank from sqliteInheritRatings in the same transaction.
	//
	// For the same reason the UPDATE and DELETE triggers write no title
	// themselves. They queue the change (a deleted series as a series whose
	// facts are gone), and drainSQLiteRatingQueue makes the copies before
	// the write commits. As trigger steps the copies could not name the
	// index that finds a series' seasons and episodes either: SQLite allows
	// no INDEXED BY on an UPDATE inside a trigger.
	return sqliteRatingPendingSchema + `
DROP TRIGGER IF EXISTS catalog_child_rating_insert;
DROP TRIGGER IF EXISTS catalog_child_rating_update;
DROP TRIGGER IF EXISTS catalog_parent_rating_insert;
DROP TRIGGER IF EXISTS catalog_parent_rating_update;
DROP TRIGGER IF EXISTS catalog_parent_rating_delete;
CREATE TRIGGER catalog_child_rating_update AFTER UPDATE OF type,show_key,content_rating,enforcement_rating,content_rating_source,content_rating_rank ON catalog_titles
 WHEN ` + childWhen + ` AND (` + childChanged + `) AND ` + childDue + ` BEGIN
 ` + sqliteQueueRating("0", "NEW.key", "'',0,'','',''") + `
END;
CREATE TRIGGER catalog_parent_rating_update AFTER UPDATE OF ` + parentRatingCols + ` ON catalog_titles
 WHEN NEW.type='show' AND (` + parentRatingChanged + `) BEGIN
 ` + sqliteQueueRating("1", "NEW.key", "OLD.content_rating,OLD.content_rating_rank,OLD.content_rating_source,OLD.enforcement_rating,OLD.certifications") + `
END;
CREATE TRIGGER catalog_parent_rating_delete AFTER DELETE ON catalog_titles WHEN OLD.type='show' BEGIN
 ` + sqliteQueueRating("1", "OLD.key", "OLD.content_rating,OLD.content_rating_rank,OLD.content_rating_source,OLD.enforcement_rating,OLD.certifications") + `
END;`
}

// sqliteInheritRatings gives unrated seasons and episodes (?, a JSON array
// of keys from sqliteInheritRatingsPending) their series' rating rank. It
// is the set-based form of the former INSERT triggers and runs as its own
// statement, so title INSERTs do not carry the UPDATE cascade. Rows already
// holding the inherited rank are not rewritten.
const sqliteInheritRatings = `UPDATE catalog_titles SET content_rating_rank=COALESCE(` + inheritRank + `,0)
 WHERE key IN (SELECT j.value FROM json_each(?) j) AND ` + sqliteInheritRatingsDue

// sqliteInheritRatingsPending lists the rows sqliteInheritRatings must
// change among the seasons and episodes a SQLite write inserted or rewrote
// (?1, a JSON array of keys) and the children of shows it inserted (?2).
// Most writes change none (an unrated series, or children already holding
// its rank); listing first keeps the UPDATE, which carries the
// catalog_titles UPDATE triggers, out of each title write's prepared
// statements. The written keys drive the lookup (CROSS JOIN keeps that
// order): as a key IN (...) filter the planner scanned every unrated
// season and episode, with two correlated lookups each, on every write.
const sqliteInheritRatingsPending = `SELECT catalog_titles.key FROM (SELECT j.value AS k FROM json_each(?) j
  UNION ALL SELECT c.key FROM json_each(?) s CROSS JOIN catalog_titles c WHERE c.show_key=s.value AND c.type IN ('season','episode')) w
 CROSS JOIN catalog_titles WHERE catalog_titles.key=w.k AND ` + sqliteInheritRatingsDue

const sqliteInheritRatingsDue = unratedChild + ` AND ` + noChildRatingOverride + ` AND content_rating_rank IS NOT COALESCE(` + inheritRank + `,0)`

// sqliteRatingWrite collects the keys one SQLite catalogue write must pass
// to sqliteInheritRatings.
type sqliteRatingWrite struct {
	children []int64
	shows    []int64
}

// newSQLiteShows reports which of the show keys about to be written are not
// stored yet. A show that already exists keeps its children's ranks through
// catalog_parent_rating_update when its rating changes.
func newSQLiteShows(ctx context.Context, tx *sql.Tx, titles []core.Title) ([]int64, error) {
	var shows []int64
	for _, t := range titles {
		if t.Type == core.TypeShow {
			shows = append(shows, int64(t.Key))
		}
	}
	if len(shows) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT j.value FROM json_each(?) j
 WHERE NOT EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=j.value)`, int64JSON(shows))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	shows = shows[:0]
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		shows = append(shows, key)
	}
	return shows, rows.Err()
}

// titleUpsertRankArg is content_rating_rank's position in the arguments of
// titleUpsertSQL (see prepareTitleUpsert).
const titleUpsertRankArg = 24

// inheritNewSQLiteChildRank gives a new unrated season or episode its
// series' rank in the INSERT itself, as the former INSERT trigger did.
// Leaving it to sqliteInheritRatings would put that UPDATE, with every
// catalog_titles UPDATE trigger it carries, beside the title upsert in
// each new episode's write, which no longer fits the statement cache. An
// existing row takes its rank from the upsert's conflict clause.
func inheritNewSQLiteChildRank(ctx context.Context, tx *sql.Tx, t core.Title, args []any) error {
	if (t.Type != core.TypeSeason && t.Type != core.TypeEpisode) || t.ContentRating != "" || t.EnforcementRating != "" || t.ContentRatingSource == "manual" {
		return nil
	}
	var stored, overridden bool
	var rank int
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles WHERE key=?),
 COALESCE((SELECT content_rating_rank FROM catalog_titles WHERE key=? AND type='show'),0),
 EXISTS(SELECT 1 FROM catalog_title_overrides WHERE key=? AND field='contentRating')`,
		int64(t.Key), int64(t.ShowKey), int64(t.Key)).Scan(&stored, &rank, &overridden)
	if err != nil {
		return err
	}
	if !stored && !overridden {
		args[titleUpsertRankArg] = rank
	}
	return nil
}

func (w *sqliteRatingWrite) add(t core.Title) {
	if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
		w.children = append(w.children, int64(t.Key))
	}
}

func (w sqliteRatingWrite) apply(ctx context.Context, tx *sql.Tx) error {
	if len(w.children) == 0 && len(w.shows) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, sqliteInheritRatingsPending, int64JSON(w.children), int64JSON(w.shows))
	if err != nil {
		return err
	}
	var pending []int64
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(pending) == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, sqliteInheritRatings, int64JSON(pending))
	return err
}

func int64JSON(keys []int64) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, key := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(key, 10))
	}
	b.WriteByte(']')
	return b.String()
}

func postgresChildRatingTriggers() string {
	return `
DROP TRIGGER IF EXISTS catalog_child_rating_write ON catalog_titles;
DROP TRIGGER IF EXISTS catalog_parent_rating_write ON catalog_titles;
DROP TRIGGER IF EXISTS catalog_parent_rating_delete ON catalog_titles;
CREATE OR REPLACE FUNCTION catalog_set_child_rating_rank() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS (SELECT 1 FROM catalog_title_overrides o WHERE o.key=NEW.key AND o.field='contentRating') THEN RETURN NEW; END IF;
 NEW.content_rating_rank := COALESCE((SELECT p.content_rating_rank FROM catalog_titles p WHERE p.key=NEW.show_key AND p.type='show'),0);
 RETURN NEW;
END $$;
CREATE TRIGGER catalog_child_rating_write BEFORE INSERT OR UPDATE OF type,show_key,content_rating,enforcement_rating,content_rating_source,content_rating_rank ON catalog_titles
 FOR EACH ROW WHEN (NEW.type IN ('season','episode') AND NEW.content_rating='' AND NEW.enforcement_rating='' AND NEW.content_rating_source<>'manual')
 EXECUTE FUNCTION catalog_set_child_rating_rank();
CREATE OR REPLACE FUNCTION catalog_refresh_child_rating_rank() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  ` + clearDeletedParentRating + `
  RETURN NULL;
 ELSIF TG_OP='UPDATE' THEN
  IF NOT (` + parentRatingChanged + `) THEN RETURN NULL; END IF;
  ` + inheritedParentRatingUpdate + `
 ELSIF NEW.content_rating_rank=0 THEN RETURN NULL;
 END IF;
 UPDATE catalog_titles SET content_rating_rank=NEW.content_rating_rank
 WHERE show_key=NEW.key AND ` + unratedChild + ` AND ` + noChildRatingOverride + ` AND content_rating_rank IS DISTINCT FROM NEW.content_rating_rank;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_parent_rating_write AFTER INSERT OR UPDATE OF ` + parentRatingCols + ` ON catalog_titles
 FOR EACH ROW WHEN (NEW.type='show') EXECUTE FUNCTION catalog_refresh_child_rating_rank();
CREATE TRIGGER catalog_parent_rating_delete AFTER DELETE ON catalog_titles
 FOR EACH ROW WHEN (OLD.type='show') EXECUTE FUNCTION catalog_refresh_child_rating_rank();`
}

// Both engines commit each bounded keyset and its migration cursor together.
func migrateChildRatingChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var rankVersion string
	if err := tx.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, ratingRankedKey).Scan(&rankVersion); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return cursor, false, err
	}
	var after []any
	where := ""
	if cursor != "" {
		key, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return cursor, false, err
		}
		where = " WHERE key>?"
		after = append(after, key)
	}
	rows, err := tx.QueryContext(ctx, `SELECT key,type,content_rating,enforcement_rating,content_rating_rank
 FROM catalog_titles`+where+` ORDER BY key LIMIT ?`, append(after, store.ChunkRows(ctx, ratingRankBatchSize))...)
	if err != nil {
		return cursor, false, err
	}
	type titleRank struct {
		key                        int64
		kind, display, enforcement string
		rank                       int
	}
	var page []titleRank
	for rows.Next() {
		var row titleRank
		if err := rows.Scan(&row.key, &row.kind, &row.display, &row.enforcement, &row.rank); err != nil {
			rows.Close()
			return cursor, false, err
		}
		page = append(page, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return cursor, false, err
	}
	if len(page) == 0 {
		// The migration receipt records completion. Update a marker left by
		// an older binary for rollback compatibility, but never seed one.
		if rankVersion != ratingLevels {
			_, err = tx.ExecContext(ctx, `UPDATE catalog_meta SET v=? WHERE k=?`, ratingLevels, ratingRankedKey)
		}
		return cursor, err == nil, err
	}
	var values []string
	var args []any
	for _, row := range page {
		if (row.kind == "season" || row.kind == "episode") && row.display == "" && row.enforcement == "" {
			values = append(values, "(CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS INTEGER),1)")
			args = append(args, row.key, row.display, row.enforcement, 0)
		} else if rank := titleRatingRank(row.display, row.enforcement); rankVersion != ratingLevels && rank != row.rank {
			values = append(values, "(CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS INTEGER),0)")
			args = append(args, row.key, row.display, row.enforcement, rank)
		}
	}
	if len(values) > 0 {
		const target = "CASE WHEN page.inherit=0 THEN page.rank WHEN " + unratedChild + " AND " + noChildRatingOverride +
			" THEN COALESCE(" + inheritRank + ",0) ELSE 0 END"
		if _, err := tx.ExecContext(ctx, `WITH page(key,display,enforcement,rank,inherit) AS (VALUES `+strings.Join(values, ",")+`)
 UPDATE catalog_titles SET content_rating_rank=`+target+`
 FROM page WHERE catalog_titles.key=page.key AND content_rating=page.display AND enforcement_rating=page.enforcement
 AND content_rating_rank IS DISTINCT FROM `+target, args...); err != nil {
			return cursor, false, err
		}
	}
	return strconv.FormatInt(page[len(page)-1].key, 10), false, nil
}
