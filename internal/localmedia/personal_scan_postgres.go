package localmedia

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const personalBatchSetting = "ether.local_personal_batch"

func personalPostgresBatchMigration() string {
	const immediate = "current_setting('" + personalBatchSetting + "',true) IS DISTINCT FROM 'on'"
	const deferred = "NOT (" + immediate + ")"
	const searchChanged = "OLD.sort_asc<>NEW.sort_asc OR OLD.folded<>NEW.folded OR OLD.library_id<>NEW.library_id"
	const runtimeChanged = "OLD.personal_runtime<>NEW.personal_runtime"

	// Keep the original triggers for individual edits, restores, and
	// migrations. Only a PostgreSQL scan transaction uses the staging tables.
	gate := func(table, suffix, event, when string) string {
		name := table + "_" + suffix
		return fmt.Sprintf("DROP TRIGGER %[1]s ON %[2]s; CREATE TRIGGER %[1]s AFTER %[3]s ON %[2]s "+
			"FOR EACH ROW WHEN (%[4]s) EXECUTE FUNCTION %[1]s();", name, table, event, when)
	}
	var schema string
	for kind, src := range []struct{ table, id string }{
		{"local_personal_folders", "id"}, {"local_personal", "file_id"},
	} {
		schema += gate(src.table, "add_entries", "INSERT", immediate)
		schema += gate(src.table, "remove_entries", "DELETE", immediate)
		schema += gate(src.table, "replace_entries", "UPDATE", immediate)
		for _, event := range []struct{ op, suffix, row string }{
			{"INSERT", "stage_insert", "NEW"}, {"UPDATE", "stage_update", "NEW"}, {"DELETE", "stage_delete", "OLD"},
		} {
			body := fmt.Sprintf("INSERT INTO pg_temp.personal_scan_ids VALUES(%d,%s.%s) ON CONFLICT DO NOTHING;",
				kind, event.row, src.id)
			schema += personalRankTriggerWhen(store.Postgres, src.table, event.op, event.suffix, deferred, body)
		}
	}
	schema += gate(personalEntriesTable, "add_count", "INSERT", immediate)
	schema += gate(personalEntriesTable, "remove_count", "DELETE", immediate)
	schema += gate(personalEntriesTable, "rank", "INSERT", immediate)
	schema += gate(personalEntriesTable, "unrank", "DELETE", immediate)
	schema += gate(personalEntriesTable, "secondary_sort", "INSERT", immediate)
	schema += gate(personalSearchTable, "secondary_sort", "INSERT", immediate)
	schema += gate(personalSearchTable, "secondary_sort_update", "UPDATE", immediate+" AND ("+searchChanged+")")
	schema += gate("local_files", "secondary_duration", "UPDATE OF personal_runtime", immediate+" AND ("+runtimeChanged+")")
	schema += personalRankTriggerWhen(store.Postgres, "local_files", "UPDATE OF personal_runtime", "stage_duration",
		deferred+" AND ("+runtimeChanged+")", `
		INSERT INTO pg_temp.personal_scan_ids
		SELECT 1,file_id FROM local_personal WHERE file_id=NEW.id ON CONFLICT DO NOTHING;`)
	remove := "(" + immediate + " OR OLD.kind>1) AND OLD.ranked=1"
	schema += gate(personalRankRows, "00_remove_favorite", "DELETE", remove+" AND OLD.ordering<>2")
	schema += gate(personalRankRows, "remove_rank", "DELETE", remove)
	schema += gate(personalRankRows, "global_console_remove", "DELETE",
		immediate+" AND OLD.library_id>0 AND OLD.kind=1 AND OLD.scope='' AND OLD.ordering=2 AND OLD.ranked=1")
	schema += gate(personalRankCounts, "split", "UPDATE OF total",
		fmt.Sprintf("(%s OR NEW.kind>1) AND NEW.total>%d AND NEW.split=0", immediate, personalRankSpan))

	return schema
}

func startPersonalPostgresBatch(ctx context.Context, tx *sql.Tx) (context.Context, personalSearchBatch, error) {
	_, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_ids(
			kind INTEGER NOT NULL, entry_id BIGINT NOT NULL, PRIMARY KEY(kind,entry_id)
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_entries(
			LIKE local_personal_entries INCLUDING INDEXES
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_rows(
			LIKE local_personal_rank_rows INCLUDING INDEXES
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_changes(
			LIKE local_personal_rank_rows, delta INTEGER NOT NULL
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_paths(
			library_id BIGINT, scope TEXT, kind INTEGER, coverage INTEGER, ordering INTEGER,
			entry_id BIGINT, delta INTEGER, prefix TEXT COLLATE "C", parent TEXT COLLATE "C"
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_delta(
			library_id BIGINT, scope TEXT, kind INTEGER, coverage INTEGER, ordering INTEGER,
			prefix TEXT COLLATE "C", parent TEXT COLLATE "C", total BIGINT,
			PRIMARY KEY(library_id,scope,kind,coverage,ordering,prefix)
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_splits(
			LIKE personal_scan_rank_delta INCLUDING INDEXES
		) ON COMMIT DELETE ROWS;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_count_delta(
			LIKE local_personal_counts INCLUDING INDEXES
		) ON COMMIT DELETE ROWS;
		SET LOCAL `+personalBatchSetting+`='on';`)
	if err != nil {
		return ctx, nil, err
	}
	batch := make(personalSearchBatch)
	return context.WithValue(ctx, personalSearchContext{}, batch), batch, nil
}

func (b personalSearchBatch) finishPostgres(ctx context.Context, tx *sql.Tx) error {
	var changed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_scan_ids)`).Scan(&changed); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	// Serialize with watch/favorite writes before reading their membership.
	// The normal row triggers use these same title locks.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(`+personalRankRatingKey("i")+`)
		FROM personal_scan_ids i ORDER BY `+personalRankRatingKey("i")); err != nil {
		return err
	}
	if err := b.writeSearch(ctx, tx, store.Postgres); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, personalPostgresEntries+personalPostgresRankStage()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, personalPostgresRankChanges); err != nil {
		return err
	}
	return applyPersonalPostgresRankChanges(ctx, tx)
}

// Expand each affected parent chain once, then assign those scopes to its
// files and folders. Previously the entry trigger walked it for every row.
const personalPostgresEntries = `
	INSERT INTO personal_scan_entries(library_id,scope,kind,entry_id,direct,title,mtime)
	WITH RECURSIVE source AS MATERIALIZED (
		SELECT i.kind,i.entry_id,f.library_id,f.parent_path,f.name AS title,CAST(0 AS BIGINT) AS mtime
		FROM personal_scan_ids i JOIN LATERAL (
			SELECT library_id,parent_path,name FROM local_personal_folders WHERE id=i.entry_id OFFSET 0
		) f ON i.kind=0
		UNION ALL
		SELECT i.kind,i.entry_id,p.library_id,p.parent_path,p.title,p.mtime
		FROM personal_scan_ids i JOIN LATERAL (
			SELECT library_id,parent_path,title,mtime FROM local_personal WHERE file_id=i.entry_id OFFSET 0
		) p ON i.kind=1
	), ancestors(library_id,parent_path,scope,direct) AS (
		SELECT DISTINCT library_id,parent_path,parent_path,1 FROM source
		UNION ALL
		SELECT a.library_id,a.parent_path,COALESCE(f.parent_path,''),0
		FROM ancestors a LEFT JOIN LATERAL (
			SELECT parent_path FROM local_personal_folders WHERE library_id=a.library_id AND path=a.scope OFFSET 0
		) f ON true
		WHERE a.scope<>''
	)
	SELECT s.library_id,a.scope,s.kind,s.entry_id,a.direct,s.title,s.mtime
	FROM source s JOIN ancestors a USING(library_id,parent_path);

	WITH previous AS MATERIALIZED (
		SELECT e.library_id,e.scope,e.kind,e.direct
		FROM personal_scan_ids i JOIN LATERAL (
			SELECT library_id,scope,kind,direct FROM local_personal_entries
			WHERE kind=i.kind AND entry_id=i.entry_id OFFSET 0
		) e ON true
	), delta AS (
		SELECT library_id,scope,kind,direct,1 AS change FROM personal_scan_entries
		UNION ALL
		SELECT library_id,scope,kind,direct,-1 FROM previous
	)
	INSERT INTO personal_scan_count_delta
	SELECT library_id,scope,kind,direct,SUM(change) FROM delta
	GROUP BY library_id,scope,kind,direct HAVING SUM(change)<>0;
	INSERT INTO local_personal_counts
	SELECT * FROM personal_scan_count_delta ORDER BY library_id,scope,kind,direct
	ON CONFLICT(library_id,scope,kind,direct) DO UPDATE SET total=local_personal_counts.total+excluded.total;
	DELETE FROM local_personal_counts c USING personal_scan_count_delta d
	WHERE c.library_id=d.library_id AND c.scope=d.scope AND c.kind=d.kind AND c.direct=d.direct AND c.total=0;

	DELETE FROM local_personal_entries WHERE ctid=ANY(ARRAY(
		SELECT e.ctid FROM personal_scan_ids i CROSS JOIN LATERAL (
			SELECT ctid,scope FROM local_personal_entries WHERE kind=i.kind AND entry_id=i.entry_id OFFSET 0
		) e WHERE NOT EXISTS (
			SELECT 1 FROM personal_scan_entries n WHERE n.kind=i.kind AND n.entry_id=i.entry_id AND n.scope=e.scope
		)
	));
	INSERT INTO local_personal_entries SELECT * FROM personal_scan_entries
	ON CONFLICT(kind,entry_id,scope) DO UPDATE SET
		library_id=excluded.library_id,direct=excluded.direct,title=excluded.title,mtime=excluded.mtime
	WHERE (local_personal_entries.library_id,local_personal_entries.direct,local_personal_entries.title,local_personal_entries.mtime)
		IS DISTINCT FROM (excluded.library_id,excluded.direct,excluded.title,excluded.mtime);
`

func personalPostgresRankStage() string {
	const staged = "INSERT INTO personal_scan_rank_rows"
	primary := personalRankRowInsert(store.Postgres, "SELECT * FROM personal_scan_entries", true)
	primary = strings.Replace(primary, "INSERT INTO local_personal_rank_rows", staged, 1)
	// Keep the six secondary-sort lookups keyed to the staged entry even
	// when the live tables are much larger than the batch.
	from := fmt.Sprintf(`
		FROM personal_scan_entries e
		CROSS JOIN LATERAL (
			SELECT key,sort_asc,sort_desc FROM local_personal_search WHERE key=%s OFFSET 0
		) doc
		LEFT JOIN LATERAL (
			SELECT personal_runtime FROM local_files WHERE id=e.entry_id AND e.kind=1 OFFSET 0
		) file ON true
		LEFT JOIN LATERAL (
			SELECT parent_path FROM local_personal WHERE file_id=e.entry_id AND e.kind=1 OFFSET 0
		) p ON true
		LEFT JOIN LATERAL (
			SELECT parent_path FROM local_personal_folders WHERE id=e.entry_id AND e.kind=0 OFFSET 0
		) f ON true
		LEFT JOIN LATERAL (
			SELECT id FROM local_personal_folders WHERE library_id=e.library_id
				AND path=COALESCE(p.parent_path,f.parent_path) OFFSET 0
		) parent ON true
		LEFT JOIN LATERAL (
			SELECT folded,fold_desc FROM local_personal_search WHERE key=parent.id+%d OFFSET 0
		) parent_doc ON true`, personalRankRatingKey("e"), rankFolderBase)
	secondary := secondaryRankProjection(store.Postgres, "personal_scan_rank_rows", from, "", true)
	return primary + secondary + `
		INSERT INTO personal_scan_rank_rows
		SELECT 0,scope,kind,coverage,ordering,sort_key,entry_id,ranked FROM personal_scan_rank_rows
		WHERE ordering=2 AND library_id>0;`
}

// Match by the rank primary key. Reapplying the same proposal, or modifying a
// fact that affects only one ordering, leaves all other rank rows untouched.
var personalPostgresRankChanges = `
	WITH previous AS MATERIALIZED (
		SELECT r.* FROM personal_scan_ids i JOIN LATERAL (
			SELECT * FROM local_personal_rank_rows WHERE kind=i.kind AND entry_id=i.entry_id OFFSET 0
		) r ON true
	)
	INSERT INTO personal_scan_changes
	SELECT p.*,-1 FROM previous p WHERE NOT EXISTS(
		SELECT 1 FROM personal_scan_rank_rows n WHERE ` + personalRankGroup("p", "n") + ` AND p.sort_key=n.sort_key
	)
	UNION ALL
	SELECT n.*,1 FROM personal_scan_rank_rows n WHERE NOT EXISTS(
		SELECT 1 FROM previous p WHERE ` + personalRankGroup("p", "n") + ` AND p.sort_key=n.sort_key
	);
`

// Lock the affected roots, using the same rows as the scalar triggers. A watch
// for an untouched item in a splitting leaf must wait for the new boundaries.
var personalPostgresLockGroups = `
	INSERT INTO local_personal_rank_counts(library_id,scope,kind,coverage,ordering,prefix,parent,total,split)
	SELECT DISTINCT library_id,scope,kind,coverage,ordering,'','~',0,0
	FROM personal_scan_changes ORDER BY library_id,scope,kind,coverage,ordering
	ON CONFLICT DO NOTHING;

	SELECT c.library_id
	FROM (SELECT DISTINCT ` + rankGroupColumns + ` FROM personal_scan_changes) d
	JOIN local_personal_rank_counts c ON ` + personalRankGroup("c", "d") + ` AND c.prefix=''
	ORDER BY c.library_id,c.scope,c.kind,c.coverage,c.ordering FOR UPDATE OF c;
`

var personalPostgresRankPaths = `
	INSERT INTO personal_scan_paths
	WITH RECURSIVE path(library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked,delta,prefix,parent) AS (
		SELECT d.*,CAST('' AS TEXT) COLLATE "C",CAST('~' AS TEXT) COLLATE "C" FROM personal_scan_changes d
		UNION ALL
		SELECT p.library_id,p.scope,p.kind,p.coverage,p.ordering,p.sort_key,p.entry_id,p.ranked,p.delta,
			substr(p.sort_key,1,length(p.prefix)+1),p.prefix
		FROM path p WHERE EXISTS (
			SELECT 1 FROM local_personal_rank_counts c WHERE ` + personalRankGroup("p", "c") + `
			AND c.prefix=p.prefix AND c.split=1 OFFSET 0
		)
	)
	SELECT library_id,scope,kind,coverage,ordering,entry_id,delta,prefix,parent FROM path;

	INSERT INTO personal_scan_rank_delta
	SELECT library_id,scope,kind,coverage,ordering,prefix,parent,SUM(delta)
	FROM personal_scan_paths GROUP BY library_id,scope,kind,coverage,ordering,prefix,parent
	HAVING SUM(delta)<>0;

	INSERT INTO personal_scan_rank_splits
	SELECT d.* FROM personal_scan_rank_delta d LEFT JOIN local_personal_rank_counts c
	ON ` + personalRankGroup("c", "d") + ` AND c.prefix=d.prefix
	WHERE COALESCE(c.split,0)=0 AND COALESCE(c.total,0)+d.total>%d;

	DELETE FROM local_personal_rank_rows WHERE ctid=ANY(ARRAY(
		SELECT r.ctid FROM personal_scan_changes d CROSS JOIN LATERAL (
			SELECT r.ctid FROM local_personal_rank_rows r WHERE ` + personalRankGroup("r", "d") + `
				AND r.sort_key=d.sort_key OFFSET 0
		) r WHERE d.delta=-1
	));

	INSERT INTO local_personal_rank_rows(library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked)
	SELECT library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked
	FROM personal_scan_changes WHERE delta=1 ORDER BY library_id,scope,kind,coverage,ordering,sort_key;

	INSERT INTO local_personal_rank_counts
	SELECT d.*,CASE WHEN s.prefix IS NULL THEN 0 ELSE 1 END
	FROM personal_scan_rank_delta d LEFT JOIN personal_scan_rank_splits s
	ON ` + personalRankGroup("s", "d") + ` AND s.prefix=d.prefix
	ON CONFLICT(library_id,scope,kind,coverage,ordering,prefix) DO UPDATE SET
		total=local_personal_rank_counts.total+excluded.total,
		split=GREATEST(local_personal_rank_counts.split,excluded.split);

	DELETE FROM local_personal_rank_counts c USING personal_scan_rank_delta d
	WHERE ` + personalRankGroup("c", "d") + ` AND c.prefix=d.prefix AND c.total=0;
`

func applyPersonalPostgresRankChanges(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, personalPostgresLockGroups); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(personalPostgresRankPaths, personalRankSpan)); err != nil {
		return err
	}
	if err := expandPersonalScanLeaves(ctx, tx, store.Postgres); err != nil {
		return err
	}
	if err := updatePersonalPostgresMembership(ctx, tx, personalRankWatch, "state_watch", "user_id",
		"w.rating_key="+personalRankRatingKey("r")+" AND w.view_count>0"); err != nil {
		return err
	}
	return updatePersonalPostgresMembership(ctx, tx, personalRankFavorite, "favorites_items", "viewer_id",
		"w.kind='title' AND w.subject_id=CAST("+personalRankRatingKey("r")+" AS TEXT)")
}

// Apply membership changes at preexisting prefixes, then build membership at
// newly created prefixes from their bounded leaf ranges. This includes
// viewers of items that were already in a leaf before it split.
func updatePersonalPostgresMembership(ctx context.Context, tx *sql.Tx, table, source, user, match string) error {
	const qualifiedGroup = "r.library_id,r.scope,r.kind,r.coverage,r.ordering"
	query := fmt.Sprintf(`
		WITH RECURSIVE leaf_members AS (
			SELECT %[2]s,r.sort_key,m.user_id,substr(r.sort_key,1,length(s.prefix)+1) AS prefix
			FROM personal_scan_rank_splits s CROSS JOIN LATERAL (
				SELECT * FROM local_personal_rank_rows r
				WHERE %[5]s AND r.ordering<>2 AND r.ranked=1
				AND r.sort_key>=s.prefix AND r.sort_key<s.prefix||'~' OFFSET 0
			) r CROSS JOIN LATERAL (SELECT w.%[3]s AS user_id FROM %[4]s w WHERE %[6]s OFFSET 0) m
		), children AS (
			SELECT * FROM leaf_members
			UNION ALL
			SELECT c.library_id,c.scope,c.kind,c.coverage,c.ordering,c.sort_key,c.user_id,
				substr(c.sort_key,1,length(c.prefix)+1)
			FROM children c WHERE EXISTS (
				SELECT 1 FROM local_personal_rank_counts p WHERE %[7]s AND p.prefix=c.prefix AND p.split=1 OFFSET 0
			)
		), changed_members AS MATERIALIZED (
			SELECT r.kind,r.entry_id,m.user_id
			FROM (SELECT DISTINCT kind,entry_id FROM personal_scan_changes WHERE ordering<>2) r
			CROSS JOIN LATERAL (SELECT w.%[3]s AS user_id FROM %[4]s w WHERE %[6]s OFFSET 0) m
		), delta AS (
			SELECT %[2]s,r.prefix,m.user_id,r.delta
			FROM personal_scan_paths r JOIN changed_members m USING(kind,entry_id)
			WHERE r.ordering<>2
			UNION ALL SELECT %[8]s,prefix,user_id,1 FROM children
		), totals AS (
			SELECT %[8]s,prefix,user_id,SUM(delta) AS total FROM delta
			GROUP BY %[8]s,prefix,user_id HAVING SUM(delta)<>0
		)
		INSERT INTO %[1]s(%[8]s,prefix,user_id,total)
		SELECT * FROM totals
		ON CONFLICT(library_id,scope,kind,coverage,ordering,prefix,user_id)
		DO UPDATE SET total=%[1]s.total+excluded.total;

		DELETE FROM %[1]s m USING (
			SELECT DISTINCT %[8]s,prefix FROM personal_scan_paths WHERE ordering<>2
		) d WHERE %[9]s AND m.prefix=d.prefix AND m.total=0;
	`, table, qualifiedGroup, user, source, personalRankGroup("s", "r"), match, personalRankGroup("c", "p"),
		rankGroupColumns, personalRankGroup("m", "d"))
	_, err := tx.ExecContext(ctx, query)
	return err
}
