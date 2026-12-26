package localmedia

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	mixedMovie         = 3
	mixedShow          = 4
	mixedNameScope     = "~mixed:title"
	mixedNameDescScope = "~mixed:title-desc"
)

var registerMixedPersonalOnce sync.Once

// CountMatchedTitles reads the same root tallies that drive title-sorted
// browsing. Each tally counts title keys, regardless of how many files match.
func (s *Service) CountMatchedTitles(ctx context.Context, library core.LibraryID, typ core.MediaType) (int, error) {
	lo, hi := mixedMovie, mixedShow
	switch typ {
	case core.TypeMovie:
		hi = mixedMovie
	case core.TypeShow:
		lo = mixedShow
	case "":
	default:
		return 0, nil
	}
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(total),0) FROM local_personal_rank_counts
		WHERE library_id=? AND scope=? AND kind IN (?,?) AND coverage=1 AND ordering=2 AND prefix=''`,
		library, mixedNameScope, lo, hi).Scan(&total)
	return total, err
}

// RegisterMixedPersonalRanks is called by binaries that serve the catalogue
// and local library together.
func RegisterMixedPersonalRanks() {
	registerMixedPersonalOnce.Do(func() {
		store.RegisterAfter("localmedia_mixed", "catalog", "localmedia", "libraries")
		store.Register("localmedia_mixed", 1, "SELECT 1;")
		store.RegisterSQLiteApply("localmedia_mixed", 1, func(ctx context.Context, tx *sql.Tx) error {
			return migrateMixedPersonalRanks(ctx, tx, store.SQLite)
		})
		store.RegisterPostgresApply("localmedia_mixed", 1, func(ctx context.Context, tx *sql.Tx) error {
			return migrateMixedPersonalRanks(ctx, tx, store.Postgres)
		})
		store.Register("localmedia_mixed", 2, "SELECT 1;")
		store.RegisterPostgresApply("localmedia_mixed", 2, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, postgresMixedMembershipSchema(true))
			return err
		})
		store.Register("localmedia_mixed", 3, "SELECT 1;")
		store.RegisterPostgresApply("localmedia_mixed", 3, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, postgresMixedTitleFunctions())
			return err
		})
		store.Register("localmedia_mixed", 4, "SELECT 1;")
		store.RegisterPostgresApply("localmedia_mixed", 4, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, postgresMixedMembershipSchema(false))
			return err
		})
		// Version 5 moves the catalog_titles triggers to commit-time work
		// on SQLite (localMixedWork). DDL only.
		store.Register("localmedia_mixed", 5, "")
		store.RegisterSQLiteApply("localmedia_mixed", 5, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, sqliteMixedTitleQueueTriggers())
			return err
		})
		pending, repair := store.SQLiteKeyWorkRepair(localMixedWork)
		store.RegisterSQLiteRepair("localmedia_mixed", 5, pending, repair)
		store.RegisterLocalTable(localMixedQueue)
		localMixedWork.Register()
		store.RegisterRestore("localmedia_mixed", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
			return func(ctx context.Context, tx *sql.Tx) error {
				if store.RestoreSourceVersion(ctx, "localmedia_mixed") == 0 {
					return backfillMixedRanks(ctx, tx, store.RestoreDialect(ctx))
				}
				return nil
			}, nil
			// The dump carries the mixed rank rows, and this hook builds them
			// for a dump without them; replaying the queue's triggers would
			// rebuild every restored title's rows again at commit.
		}, localMixedQueue)
	})
}

func mixedRankHex(dialect store.Dialect, expression string) string {
	if dialect == store.Postgres {
		return "encode(convert_to(" + expression + ",'UTF8'),'hex')"
	}
	return "lower(hex(" + expression + "))"
}

func mixedRankReverseHex(dialect store.Dialect, expression string) string {
	const hex = "0123456789abcdef"
	const reversed = "fedcba9876543210"
	if dialect == store.Postgres {
		return "translate(" + expression + ",'" + hex + "','" + reversed + "')"
	}
	for i := range hex {
		expression = fmt.Sprintf("replace(%s,'%c','%c')", expression, hex[i], 'A'+i)
	}
	for i := range hex {
		expression = fmt.Sprintf("replace(%s,'%c','%c')", expression, 'A'+i, reversed[i])
	}
	return expression
}

func mixedRankRows(dialect store.Dialect, members, filter string, ranked int) string {
	return mixedRankRowsFrom(dialect, members+" m JOIN catalog_titles t ON t.key=m.key", filter, ranked)
}

func mixedRankRowsFrom(dialect store.Dialect, from, filter string, ranked int) string {
	title := mixedRankHex(dialect, "CASE WHEN t.sort_title<>'' THEN t.sort_title ELSE LOWER(t.title) END")
	key := "printf('%016x',t.key)"
	if dialect == store.Postgres {
		key = "lpad(to_hex(t.key),16,'0')"
	}
	return fmt.Sprintf(`
	INSERT INTO local_personal_rank_rows(library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked)
	SELECT CAST(substr(m.source_id,7) AS BIGINT),
		CASE WHEN d.descending=1 THEN '%[1]s' ELSE '%[2]s' END,
		CASE WHEN t.type='movie' THEN 3 ELSE 4 END,1,2,
		CASE WHEN d.descending=1 THEN %[3]s||'g' ELSE %[4]s||'!' END||%[5]s,t.key,%[6]d
	FROM %[8]s
	CROSS JOIN (SELECT 0 AS descending UNION ALL SELECT 1) d
	WHERE m.source_id LIKE 'local:%%' AND t.type IN ('movie','show') AND t.adult=0 %[7]s
	ON CONFLICT DO NOTHING;`, mixedNameDescScope, mixedNameScope, mixedRankReverseHex(dialect, title), title, key, ranked, filter, from)
}

const catalogueMembersTable = "libraries_catalogue_members"

const removeMixedTitleRanks = `DELETE FROM local_personal_rank_rows WHERE kind IN (3,4) AND entry_id=OLD.key`

func migrateMixedPersonalRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	schema := `CREATE INDEX libraries_local_mixed_member ON libraries_catalogue_members(key,source_id)
		WHERE source_id LIKE 'local:%';`
	schema += personalRankTriggerWhen(dialect, catalogueMembersTable, "INSERT", "local_mixed",
		"NEW.source_id LIKE 'local:%'", mixedRankRows(dialect, catalogueMembersTable, " AND m.source_id=NEW.source_id AND m.key=NEW.key", 0))
	schema += personalRankTriggerWhen(dialect, "libraries_catalogue_members", "DELETE", "local_mixed_delete",
		"OLD.source_id LIKE 'local:%'", removeMixedTitleRanks+" AND library_id=CAST(substr(OLD.source_id,7) AS BIGINT);")
	schema += personalRankTrigger(dialect, "catalog_titles", "INSERT", "local_mixed_insert",
		mixedRankRows(dialect, catalogueMembersTable, " AND m.source_id LIKE 'local:%' AND m.key=NEW.key", 0))
	schema += personalRankTriggerWhen(dialect, "catalog_titles", "UPDATE OF key,type,adult,sort_title,title", "local_mixed_update",
		"OLD.key<>NEW.key OR OLD.type<>NEW.type OR OLD.adult<>NEW.adult OR OLD.sort_title<>NEW.sort_title OR OLD.title<>NEW.title",
		removeMixedTitleRanks+";"+mixedRankRows(dialect, catalogueMembersTable, " AND m.source_id LIKE 'local:%' AND m.key=NEW.key", 0))
	schema += personalRankTrigger(dialect, "catalog_titles", "DELETE", "local_mixed_delete", removeMixedTitleRanks+";")
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	return backfillMixedRanks(ctx, tx, dialect)
}

func backfillMixedRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, mixedRankRows(dialect, catalogueMembersTable, "", 1)); err != nil {
		return err
	}
	return rebuildPersonalRankCounts(ctx, tx, "kind IN (3,4)")
}

// On SQLite a title's mixed-library rank rows are rebuilt at commit
// (store.SQLiteKeyWork) for the titles the catalog_titles triggers queue:
// those in a local library whose type, adult flag or sort title changed,
// and those deleted with rank rows. As trigger bodies the rebuild put the
// rank rows' own triggers (the bucket counts, their splits, the watch
// tallies) into every title upsert: 166 KiB of it.
const localMixedQueue = "local_mixed_pending"

var localMixedWork = store.SQLiteKeyWork{
	Name:    "mixed library ranks",
	Queue:   localMixedQueue,
	Columns: []string{"key"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		for _, statement := range sqliteMixedRankApply {
			if _, err := conn.Exec(ctx, statement, high); err != nil {
				return err
			}
		}
		return nil
	},
}

var sqliteMixedRankApply = func() []string {
	queued := store.SQLiteKeyQueued(localMixedQueue)
	return []string{
		`DELETE FROM local_personal_rank_rows WHERE kind IN (3,4) AND entry_id IN (SELECT q.key FROM ` + queued + ` q WHERE q.id<=?1)`,
		strings.TrimSuffix(strings.TrimSpace(mixedRankRowsFrom(store.SQLite, queued+` q CROSS JOIN `+catalogueMembersTable+` m ON m.key=q.key JOIN catalog_titles t ON t.key=m.key`,
			" AND q.id<=?1", 0)), ";"),
	}
}()

func sqliteMixedTitleQueueTriggers() string {
	const member = "EXISTS (SELECT 1 FROM " + catalogueMembersTable + " WHERE key=%[1]s.key AND source_id LIKE 'local:%%')"
	const ranked = "EXISTS (SELECT 1 FROM local_personal_rank_rows WHERE kind IN (3,4) AND entry_id=OLD.key)"
	newMember := fmt.Sprintf(member, "NEW")
	const changed = "OLD.key<>NEW.key OR OLD.type<>NEW.type OR OLD.adult<>NEW.adult OR OLD.sort_title<>NEW.sort_title OR OLD.title<>NEW.title"
	return localMixedWork.Schema() + `
DROP TRIGGER IF EXISTS catalog_titles_local_mixed_insert;
DROP TRIGGER IF EXISTS catalog_titles_local_mixed_update;
DROP TRIGGER IF EXISTS catalog_titles_local_mixed_delete;
CREATE TRIGGER catalog_titles_local_mixed_insert AFTER INSERT ON catalog_titles
 WHEN ` + newMember + ` BEGIN ` + localMixedWork.Enqueue("NEW.key") + ` END;
CREATE TRIGGER catalog_titles_local_mixed_update AFTER UPDATE OF key,type,adult,sort_title,title ON catalog_titles
 WHEN (` + changed + `) AND (` + newMember + ` OR ` + ranked + `) BEGIN
 ` + localMixedWork.Enqueue("NEW.key") + `
 ` + localMixedWork.EnqueueWhen("OLD.key<>NEW.key", "OLD.key") + `
END;
CREATE TRIGGER catalog_titles_local_mixed_delete AFTER DELETE ON catalog_titles
 WHEN ` + ranked + ` BEGIN ` + localMixedWork.Enqueue("OLD.key") + ` END;
`
}
