package pluginitems

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

const collectionAdmission = "plugin_collection_rank_admission"
const rankRating = "rating_key,rating_level,score_band"

func init() {
	store.RegisterAfter("pluginitems", "state")
	store.Register("pluginitems", 49, "SELECT 1;")
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			for _, name := range strings.Split(rankRating, ",") {
				if !hasColumnTx(ctx, tx, dialect, "plugin_collection_rank_rows", name) {
					if _, err := tx.ExecContext(ctx, "ALTER TABLE plugin_collection_rank_rows ADD COLUMN "+name+" BIGINT NOT NULL DEFAULT 0"); err != nil {
						return err
					}
				}
			}
			if _, err := tx.ExecContext(ctx, collectionRankAdmissionDDL(dialect)+collectionRankSchema(dialect, true)); err != nil {
				return err
			}
			if err := state.InstallCompletionProjectionTx(ctx, tx, dialect, "plugin_collection_rank", collectionWatchChange(dialect, "NEW", 1), collectionWatchChange(dialect, "OLD", -1), collectionRankWatchKey); err != nil {
				return err
			}
			return seedCollectionRanks(ctx, tx, dialect, true)
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 49, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 49, apply)
		}
	}
	store.RegisterLocalTable(collectionAdmission)
	// The owning watch rows drive both operations through their triggers.
	// Deleting the buckets before state purges would subtract twice.
	store.RegisterViewerMerge("pluginitems", []string{collectionAdmission}, func(context.Context, *sql.Tx, int64, int64) error { return nil })
	store.RegisterViewerPurge("pluginitems", []string{collectionAdmission}, func(context.Context, *sql.Tx, int64) error { return nil })
}

func collectionRankWatchKey(row string) string {
	partLo, _ := core.PluginPartKey(core.PluginKey(1), 0)
	partHi := int64(partLo) + (core.PluginPartMaxSeq-1)*core.PluginPartStride
	return fmt.Sprintf("(%[1]s.rating_key>%[2]d AND %[1]s.rating_key<%[3]d) OR (%[1]s.rating_key>=%[4]d AND %[1]s.rating_key<%[5]d)",
		row, core.PluginKeyOffset, core.PluginKeyOffset+core.PluginKeyMaxSeq, partLo, partHi)
}

func collectionRankAdmissionDDL(dialect store.Dialect) string {
	collation := "BINARY"
	if dialect == store.Postgres {
		collation = `"C"`
	}
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS plugin_collection_rank_admission (
 collection_id BIGINT NOT NULL,library_id BIGINT NOT NULL,scope TEXT NOT NULL,ordering TEXT NOT NULL,
 prefix TEXT COLLATE %s NOT NULL,user_id BIGINT NOT NULL,rating_level BIGINT NOT NULL,score_band BIGINT NOT NULL,total BIGINT NOT NULL,
 PRIMARY KEY(collection_id,library_id,scope,ordering,prefix,user_id,rating_level,score_band)
);
CREATE INDEX IF NOT EXISTS plugin_collection_rank_key ON plugin_collection_rank_rows(rating_key);
CREATE INDEX IF NOT EXISTS plugin_collection_admission_empty ON plugin_collection_rank_admission(collection_id,library_id,scope,ordering) WHERE total=0;
`, collation)
}

func admissionPartKey(part, seq string) string {
	return fmt.Sprintf("CASE WHEN %s>0 THEN %s ELSE %d+%s END", part, part, core.PluginKeyOffset, seq)
}

func collectionRankRatingCols(source string) string {
	return "," + admissionPartKey(source+".part_key", "i.seq") + "," + source + ".rating_level," + source + ".score_band"
}

func collectionRankRatingJoin(source string) string {
	return " JOIN plugin_items i ON i.item_ref=" + source + ".source_ref"
}

func admissionPath(dialect store.Dialect, seed string) string {
	root := "CAST('' AS TEXT)"
	if dialect == store.Postgres {
		root += ` COLLATE "C"`
	}
	return `WITH RECURSIVE arank AS (` + seed + `), path(collection_id,library_id,scope,ordering,sort_key,rating_level,score_band,user_id,prefix) AS (
 SELECT collection_id,library_id,scope,ordering,sort_key,rating_level,score_band,user_id,` + root + ` FROM arank
 UNION ALL SELECT p.collection_id,p.library_id,p.scope,p.ordering,p.sort_key,p.rating_level,p.score_band,p.user_id,substr(p.sort_key,1,length(p.prefix)+1)
 FROM path p JOIN plugin_collection_rank_buckets b ON ` + collectionRankMatch("p", "b") + ` AND b.prefix=p.prefix AND b.split=1
 )`
}

func admissionInput(alias, viewer string) string {
	return alias + ".collection_id," + alias + ".library_id," + alias + ".scope," + alias + ".ordering," + alias + ".sort_key," + alias + ".rating_level," + alias + ".score_band," + viewer + " AS user_id"
}

func admissionDelta(dialect store.Dialect, input string, delta int) string {
	return fmt.Sprintf(`INSERT INTO plugin_collection_rank_admission %s
 SELECT collection_id,library_id,scope,ordering,prefix,user_id,rating_level,score_band,COUNT(*)*(%d) AS total FROM path
 WHERE TRUE GROUP BY collection_id,library_id,scope,ordering,prefix,user_id,rating_level,score_band
 ON CONFLICT(collection_id,library_id,scope,ordering,prefix,user_id,rating_level,score_band)
 DO UPDATE SET total=plugin_collection_rank_admission.total+excluded.total;`, admissionPath(dialect, input), delta)
}

func collectionWatchChange(dialect store.Dialect, row string, delta int) string {
	key := row + ".rating_key"
	input := `SELECT ` + admissionInput("r", row+".user_id") + ` FROM plugin_collection_rank_rows r WHERE r.rating_key=` + key
	// The completion row and ordered rows may be written concurrently.
	// Take the same per-title lock from both sides before handling a delta.
	lock := ""
	if dialect == store.Postgres {
		lock = "PERFORM pg_advisory_xact_lock(" + key + "); UPDATE plugin_collection_rank_buckets b SET total=b.total WHERE b.prefix='' AND EXISTS(SELECT 1 FROM plugin_collection_rank_rows r WHERE r.rating_key=" + key + " AND " + collectionRankMatch("b", "r") + ");"
	}
	keyGroups := `SELECT ` + collectionRankGroup + ` FROM plugin_collection_rank_rows WHERE rating_key=` + key
	return lock + admissionDelta(dialect, input, delta) + `DELETE FROM plugin_collection_rank_admission WHERE total=0 AND user_id=` + row + `.user_id AND (` + collectionRankGroup + `) IN (` + keyGroups + `);`
}

func rankRowAdmission(dialect store.Dialect, row string, delta int, groupLock string) string {
	lock := ""
	if dialect == store.Postgres {
		lock = "PERFORM pg_advisory_xact_lock(" + row + ".rating_key);"
	}
	prefix := row + "."
	seed := `SELECT ` + admissionInput(row, "0") + ` UNION ALL SELECT ` + admissionInput(row, "w.user_id") +
		` FROM (` + state.CompletedWatchRowsSQL + `) w WHERE w.rating_key=` + prefix + `rating_key`
	return lock + groupLock + admissionDelta(dialect, seed, delta)
}

func rankSplitAdmission() string {
	base := ` FROM plugin_collection_rank_rows r WHERE ` + collectionRankMatch("r", "NEW") + ` AND r.sort_key>=NEW.prefix AND r.sort_key<NEW.prefix||'~'`
	return `INSERT INTO plugin_collection_rank_admission
 WITH leaf AS MATERIALIZED (SELECT r.*` + base + `), arank AS (
 SELECT ` + admissionInput("r", "0") + ` FROM leaf r UNION ALL SELECT ` + admissionInput("r", "w.user_id") + `
 FROM leaf r JOIN (` + state.CompletedWatchRowsSQL + `) w ON w.rating_key=r.rating_key
 )
 SELECT c.collection_id,c.library_id,c.scope,c.ordering,c.prefix,a.user_id,a.rating_level,a.score_band,COUNT(*)
 FROM arank a JOIN plugin_collection_rank_buckets c ON ` + collectionRankMatch("a", "c") + `
 AND c.prefix>NEW.prefix AND c.prefix<NEW.prefix||'~' AND c.prefix=substr(a.sort_key,1,length(c.prefix))
 GROUP BY c.collection_id,c.library_id,c.scope,c.ordering,c.prefix,a.user_id,a.rating_level,a.score_band;`
}

func rebuildRankWatchAdmission(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	const scope = "collection_id IN (SELECT collection_id FROM plugin_collection_rank_builds)"
	input := `SELECT ` + admissionInput("r", "w.user_id") + `
 FROM (` + state.CompletedWatchRowsSQL + `) w CROSS JOIN plugin_collection_rank_rows r WHERE w.rating_key=r.rating_key AND r.` + scope
	_, err := tx.ExecContext(ctx, admissionDelta(dialect, input, 1))
	return err
}
