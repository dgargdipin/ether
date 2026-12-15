package localmedia

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A SQLite writer owns the guard and its staging tables until the proposal
// transaction commits. Readers keep seeing the preceding consistent snapshot.
const personalScanRankGuard = "local_personal_scan_rank_guard"

func personalScanRankMigration() string {
	const active = "NOT EXISTS(SELECT 1 FROM " + personalScanRankGuard + ")"
	const entries = " AND e.kind=NEW.kind AND e.entry_id=NEW.entry_id AND e.scope=NEW.scope"
	const documents = " AND e.kind=NEW.kind AND e.entry_id=NEW.entry_id"
	const changed = "OLD.sort_asc<>NEW.sort_asc OR OLD.folded<>NEW.folded OR OLD.library_id<>NEW.library_id"
	const remove = "DELETE FROM local_personal_rank_rows WHERE ordering>=3 AND kind=NEW.kind AND entry_id=NEW.entry_id;"
	return "CREATE TABLE " + personalScanRankGuard + " (active INTEGER PRIMARY KEY);" +
		"DROP TRIGGER local_personal_entries_rank;" +
		"DROP TRIGGER local_personal_entries_secondary_sort; DROP TRIGGER local_personal_search_secondary_sort;" +
		"DROP TRIGGER local_personal_search_secondary_sort_update;" +
		personalRankTriggerWhen(store.SQLite, personalEntriesTable, "INSERT", "rank", active,
			personalRankRowInsert(store.SQLite, "SELECT NEW.library_id,NEW.scope,NEW.kind,NEW.entry_id,NEW.direct,NEW.title,NEW.mtime", false)) +
		personalRankTriggerWhen(store.SQLite, personalEntriesTable, "INSERT", "secondary_sort", active, secondaryRankRows(store.SQLite, entries, false)) +
		personalRankTriggerWhen(store.SQLite, personalSearchTable, "INSERT", "secondary_sort", active, secondaryRankRows(store.SQLite, documents, false)) +
		personalRankTriggerWhen(store.SQLite, personalSearchTable, "UPDATE", "secondary_sort_update",
			active+" AND ("+changed+")", remove+secondaryRankRows(store.SQLite, documents, false))
}

func startPersonalScanRankBatch(ctx context.Context, tx *sql.Tx, dialect store.Dialect, props []Proposal) (context.Context, personalSearchBatch, error) {
	if dialect != store.SQLite {
		return ctx, nil, nil
	}
	personal := 0
	for _, p := range props {
		if p.Kind == "personal" && p.Source != "arr" {
			personal++
		}
	}
	if personal < 16 {
		return ctx, nil, nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+personalScanRankGuard+" VALUES(1);")
	if err != nil {
		return ctx, nil, err
	}
	batch := make(personalSearchBatch, personal)
	return context.WithValue(ctx, personalSearchContext{}, batch), batch, nil
}

func (b personalSearchBatch) finishSQLite(ctx context.Context, tx *sql.Tx) error {
	if b == nil {
		return nil
	}
	if len(b) == 0 {
		_, err := tx.ExecContext(ctx, "DELETE FROM "+personalScanRankGuard)
		return err
	}
	const staged = "personal_scan_rank_rows"
	keys := make([]any, 0, len(b)*2)
	for k := range b {
		keys = append(keys, k.kind, k.id)
	}
	values := strings.TrimSuffix(strings.Repeat("(?,?),", len(b)), ",")
	sql := `CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_ids(kind INTEGER,entry_id INTEGER,PRIMARY KEY(kind,entry_id));
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_rows AS SELECT * FROM local_personal_rank_rows WHERE 0;
		CREATE UNIQUE INDEX IF NOT EXISTS personal_scan_rank_key
			ON personal_scan_rank_rows(library_id,scope,kind,coverage,ordering,sort_key);
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_delta AS
			SELECT library_id,scope,kind,coverage,ordering,prefix,parent,total FROM local_personal_rank_counts WHERE 0;
		CREATE TEMP TABLE IF NOT EXISTS personal_scan_rank_splits AS SELECT * FROM personal_scan_rank_delta WHERE 0;`
	if _, err := tx.ExecContext(ctx, sql); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO personal_scan_rank_ids VALUES "+values, keys...); err != nil {
		return err
	}
	if err := b.writeSearch(ctx, tx, store.SQLite); err != nil {
		return err
	}

	const seed = `SELECT e.* FROM personal_scan_rank_ids a CROSS JOIN local_personal_entries e
		WHERE e.kind=a.kind AND e.entry_id=a.entry_id`
	primary := personalRankRowInsert(store.SQLite, seed, true)
	primary = strings.Replace(primary, "INSERT INTO local_personal_rank_rows", "INSERT INTO "+staged, 1)
	project := secondaryRankRows(store.SQLite, " AND e.kind=a.kind AND e.entry_id=a.entry_id", true)
	project = strings.Replace(project, "INSERT INTO local_personal_rank_rows", "INSERT INTO "+staged, 1)
	project = strings.Replace(project, "FROM local_personal_entries e", "FROM personal_scan_rank_ids a CROSS JOIN local_personal_entries e", 1)
	const global = `INSERT INTO personal_scan_rank_rows
		SELECT 0,scope,kind,coverage,ordering,sort_key,entry_id,ranked FROM personal_scan_rank_rows
		WHERE ordering=2 AND library_id>0;`
	if _, err := tx.ExecContext(ctx, primary+project+global); err != nil {
		return err
	}
	if err := appendPersonalScanRanks(ctx, tx); err != nil {
		return err
	}
	if err := updatePersonalScanMembership(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM personal_scan_rank_splits;
		DELETE FROM personal_scan_rank_delta;
		DELETE FROM personal_scan_rank_rows;
		DELETE FROM personal_scan_rank_ids;
		DELETE FROM `+personalScanRankGuard)
	return err
}

func appendPersonalScanRanks(ctx context.Context, tx *sql.Tx) error {
	if err := summarizePersonalScanRanks(ctx, tx); err != nil {
		return err
	}
	sql := fmt.Sprintf(`
		INSERT INTO personal_scan_rank_splits
		SELECT d.* FROM personal_scan_rank_delta d LEFT JOIN local_personal_rank_counts c
			ON %[1]s AND c.prefix=d.prefix
		WHERE COALESCE(c.split,0)=0 AND COALESCE(c.total,0)+d.total>%[2]d;

		INSERT INTO local_personal_rank_rows SELECT * FROM personal_scan_rank_rows
		ORDER BY library_id,scope,kind,coverage,ordering,sort_key;

		INSERT INTO local_personal_rank_counts
		SELECT d.library_id,d.scope,d.kind,d.coverage,d.ordering,d.prefix,d.parent,d.total,
			CASE WHEN d.total>%[2]d THEN 1 ELSE 0 END
		FROM personal_scan_rank_delta d WHERE 1=1
		ON CONFLICT(library_id,scope,kind,coverage,ordering,prefix) DO UPDATE SET
			total=local_personal_rank_counts.total+excluded.total,
			split=CASE WHEN local_personal_rank_counts.total+excluded.total>%[2]d THEN 1
				ELSE local_personal_rank_counts.split END;
	`, personalRankGroup("d", "c"), personalRankSpan)
	for _, statement := range strings.Split(sql, ";") {
		if statement = strings.TrimSpace(statement); statement != "" {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return expandPersonalScanLeaves(ctx, tx, store.SQLite)
}

// Partition the sorted additions at existing branch boundaries. A shared
// prefix is probed and written once even when every file in the batch uses it.
func summarizePersonalScanRanks(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT "+rankGroupColumns+" FROM personal_scan_rank_rows")
	if err != nil {
		return err
	}
	var groups []rankRebuildGroup
	for rows.Next() {
		var g rankRebuildGroup
		if err := rows.Scan(&g.library, &g.scope, &g.kind, &g.mode, &g.ord); err != nil {
			_ = rows.Close()
			return err
		}
		groups = append(groups, g)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	var nodes []rankRebuildSummary
	var keys []string
	for _, group := range groups {
		rows, err := tx.QueryContext(ctx, "SELECT sort_key FROM personal_scan_rank_rows WHERE "+personalRankWhere+" ORDER BY sort_key", group.args()...)
		if err != nil {
			return err
		}
		clear(keys)
		keys = keys[:0]
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				_ = rows.Close()
				return err
			}
			keys = append(keys, key)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if err := personalScanRankDeltas(ctx, tx, group, "~", keys, &nodes); err != nil {
			return err
		}
	}
	const batch = 100
	for start := 0; start < len(nodes); start += batch {
		chunk := nodes[start:min(start+batch, len(nodes))]
		args := make([]any, 0, len(chunk)*8)
		for _, node := range chunk {
			args = append(args, node.group.args()...)
			args = append(args, node.prefix, node.parent, node.total)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?),", len(chunk)), ",")
		if _, err := tx.ExecContext(ctx, "INSERT INTO personal_scan_rank_delta VALUES "+values, args...); err != nil {
			return err
		}
	}
	return nil
}

func personalScanRankDeltas(ctx context.Context, tx *sql.Tx, group rankRebuildGroup, parent string, keys []string, out *[]rankRebuildSummary) error {
	rows, err := tx.QueryContext(ctx, `SELECT prefix FROM local_personal_rank_counts WHERE `+personalRankWhere+
		` AND parent=? AND split=1`, append(group.args(), parent)...)
	if err != nil {
		return err
	}
	branches := make(map[string]bool)
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			_ = rows.Close()
			return err
		}
		branches[prefix] = true
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	depth := len(parent) + 1
	if parent == "~" {
		depth = 0
	}
	for lo := 0; lo < len(keys); {
		prefix := keys[lo][:depth]
		hi := lo + 1
		for hi < len(keys) && strings.HasPrefix(keys[hi], prefix) {
			hi++
		}
		*out = append(*out, rankRebuildSummary{
			group: group, parent: parent, rankRebuildNode: rankRebuildNode{prefix: prefix, total: hi - lo},
		})
		if branches[prefix] {
			if err := personalScanRankDeltas(ctx, tx, group, prefix, keys[lo:hi], out); err != nil {
				return err
			}
		}
		lo = hi
	}
	return nil
}

// A leaf being split contains at most the preceding leaf span plus this
// batch's additions. Rebuild only those ranges, never the whole folder.
func expandPersonalScanLeaves(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	query := `
		SELECT s.library_id,s.scope,s.kind,s.coverage,s.ordering,s.prefix,r.sort_key
		FROM personal_scan_rank_splits s CROSS JOIN local_personal_rank_rows r
		WHERE ` + personalRankGroup("s", "r") + ` AND r.sort_key>=s.prefix AND r.sort_key<s.prefix||'~'
		ORDER BY s.library_id,s.scope,s.kind,s.coverage,s.ordering,s.prefix,r.sort_key`
	if dialect == store.Postgres {
		query = `
			SELECT s.library_id,s.scope,s.kind,s.coverage,s.ordering,s.prefix,r.sort_key
			FROM personal_scan_rank_splits s CROSS JOIN LATERAL (
				SELECT r.sort_key FROM local_personal_rank_rows r WHERE ` + personalRankGroup("s", "r") + `
				AND r.sort_key>=s.prefix AND r.sort_key<s.prefix||'~' AND r.ranked=1 OFFSET 0
			) r ORDER BY s.library_id,s.scope,s.kind,s.coverage,s.ordering,s.prefix,r.sort_key`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var group rankRebuildGroup
	var prefix string
	var keys []string
	var nodes []rankRebuildSummary
	for rows.Next() {
		var g rankRebuildGroup
		var leaf, key string
		if err := rows.Scan(&g.library, &g.scope, &g.kind, &g.mode, &g.ord, &leaf, &key); err != nil {
			return err
		}
		if g != group || leaf != prefix {
			nodes = appendPersonalScanChildren(nodes, group, prefix, keys)
			clear(keys)
			keys = keys[:0]
			group, prefix = g, leaf
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	nodes = appendPersonalScanChildren(nodes, group, prefix, keys)
	return writeRankRebuild(ctx, tx, nodes)
}

func appendPersonalScanChildren(out []rankRebuildSummary, group rankRebuildGroup, parent string, keys []string) []rankRebuildSummary {
	if len(keys) <= personalRankSpan {
		return out
	}
	for lo := 0; lo < len(keys); {
		prefix := keys[lo][:len(parent)+1]
		hi := lo + 1
		for hi < len(keys) && strings.HasPrefix(keys[hi], prefix) {
			hi++
		}
		out = append(out, rankRebuildSummary{
			group: group, parent: parent, rankRebuildNode: rankRebuildNode{prefix: prefix, total: hi - lo},
		})
		out = appendPersonalScanChildren(out, group, prefix, keys[lo:hi])
		lo = hi
	}
	return out
}

func updatePersonalScanMembership(ctx context.Context, tx *sql.Tx) error {
	upper := rankFolderBase + core.LocalFolderMaxSeq
	var watched, favorite bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM state_watch WHERE rating_key>? AND rating_key<? AND view_count>0),
		EXISTS(SELECT 1 FROM favorites_items WHERE kind='title' AND subject_id>? AND subject_id<?)`,
		rankVideoBase, upper, strconv.FormatInt(rankVideoBase, 10), strconv.FormatInt(upper, 10)).Scan(&watched, &favorite); err != nil {
		return err
	}
	if watched {
		if err := addPersonalScanMembership(ctx, tx, personalRankWatch, "state_watch w", "w.user_id",
			"w.rating_key="+personalRankRatingKey("r")+" AND w.view_count>0"); err != nil {
			return err
		}
	}
	if favorite {
		return addPersonalScanMembership(ctx, tx, personalRankFavorite, "favorites_items w", "w.viewer_id",
			"w.kind='title' AND w.subject_id=CAST("+personalRankRatingKey("r")+" AS TEXT)")
	}
	return nil
}

func addPersonalScanMembership(ctx context.Context, tx *sql.Tx, table, source, user, match string) error {
	const columns = "r.library_id,r.scope,r.kind,r.coverage,r.ordering,r.sort_key"
	sql := fmt.Sprintf(`
		INSERT INTO %[1]s(%[2]s,prefix,user_id,total)
		WITH RECURSIVE path(%[2]s,sort_key,user_id,prefix) AS (
			SELECT %[3]s,%[4]s,'' FROM personal_scan_rank_rows r CROSS JOIN %[5]s WHERE r.ordering<>2 AND %[6]s
			UNION ALL
			SELECT %[3]s,%[4]s,substr(r.sort_key,1,length(s.prefix)+1)
			FROM personal_scan_rank_splits s CROSS JOIN local_personal_rank_rows r CROSS JOIN %[5]s
			WHERE %[7]s AND r.sort_key>=s.prefix AND r.sort_key<s.prefix||'~' AND r.ordering<>2 AND %[6]s
			AND EXISTS(SELECT 1 FROM %[1]s m WHERE %[10]s AND m.prefix=s.prefix LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM personal_scan_rank_rows n WHERE %[8]s AND n.sort_key=r.sort_key)
			UNION ALL
			SELECT p.library_id,p.scope,p.kind,p.coverage,p.ordering,p.sort_key,p.user_id,
				substr(p.sort_key,1,length(p.prefix)+1)
			FROM path p CROSS JOIN local_personal_rank_counts c
			WHERE %[9]s AND c.prefix=p.prefix AND c.split=1
		)
		SELECT %[2]s,prefix,user_id,COUNT(*) FROM path WHERE 1=1 GROUP BY %[2]s,prefix,user_id
		ON CONFLICT(library_id,scope,kind,coverage,ordering,prefix,user_id)
		DO UPDATE SET total=%[1]s.total+excluded.total
	`, table, rankGroupColumns, columns, user, source, match, personalRankGroup("s", "r"),
		personalRankGroup("n", "r"), personalRankGroup("p", "c"), personalRankGroup("m", "s"))
	_, err := tx.ExecContext(ctx, sql)
	return err
}
