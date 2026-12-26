// Package networkindex maintains the local network and library membership index.
package networkindex

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const schema = `
CREATE TABLE network_index_links (
 key BIGINT NOT NULL, scope TEXT NOT NULL, PRIMARY KEY(key,scope)
);
CREATE TABLE network_index_members (
 scope TEXT NOT NULL, studio TEXT NOT NULL, rating_rank BIGINT NOT NULL,
 eligible BIGINT NOT NULL, released_ts BIGINT NOT NULL, popularity DOUBLE PRECISION NOT NULL,
 score DOUBLE PRECISION NOT NULL,
 key BIGINT NOT NULL, PRIMARY KEY(key,scope,studio)
);
CREATE INDEX network_index_release ON network_index_members(scope,studio,eligible,rating_rank,released_ts,key);
CREATE INDEX network_index_score ON network_index_members(scope,studio,eligible,rating_rank,score,key);
CREATE INDEX network_index_rank ON network_index_members(scope,studio,eligible,rating_rank,popularity DESC,released_ts DESC,key);
CREATE TABLE network_index_counts (
 scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL,
 rating_rank BIGINT NOT NULL, titles BIGINT NOT NULL, PRIMARY KEY(scope,studio,eligible,rating_rank)
);`

const projection = `INSERT INTO network_index_members(scope,studio,rating_rank,eligible,released_ts,popularity,score,key) `

const titleColumns = "key,type,adult,browsable,released_ts,release_epoch,content_rating_rank,manual_type,manual_library"
const backfillCounts = "INSERT INTO network_index_counts SELECT scope,studio,eligible,rating_rank,COUNT(*) FROM network_index_members GROUP BY scope,studio,eligible,rating_rank"

func init() {
	const component = "network_index"
	store.RegisterAfter(component, "catalog")
	initial := func(d store.Dialect) string {
		sql := schema + presenceEpochSchema + facetSchema + keywordSchema(d) + ruleFactSchema
		if d == store.SQLite {
			sql += sqliteKeywordFoldSchema() + membershipBatchSchema +
				"CREATE INDEX catalog_keywords_network_nonascii ON catalog_keywords(key,keyword) WHERE keyword GLOB '" + store.SQLiteNonASCIIGlob + "';"
		}
		// The members, and all that follows from them, are filled after
		// the server listens (backfill.go).
		return sql + store.BackfillPending(membersBackfill)
	}
	store.Register(component, 1, initial(store.SQLite)+sqliteTitleDirtyTriggers()+sqliteMemberTriggers()+sqliteFacetTriggers()+sqliteKeywordTriggers()+sqliteKeywordPresenceTriggers()+ruleFactTriggers(store.SQLite)+presenceTitleTriggers(store.SQLite)+"INSERT INTO network_index_keywords VALUES('anime');")
	store.RegisterDialect(component, 1, store.Postgres,
		"LOCK TABLE catalog_titles,catalog_studios,catalog_genres,catalog_keywords IN SHARE ROW EXCLUSIVE MODE;"+
			initial(store.Postgres)+pgPresenceEpoch+postgresMemberTriggers()+postgresFacetTriggers()+postgresKeywordTriggers()+postgresKeywordPresenceTriggers()+ruleFactTriggers(store.Postgres)+presenceTitleTriggers(store.Postgres)+"INSERT INTO network_index_keywords VALUES('anime');")
	store.RegisterDialect(component, 2, store.SQLite,
		"DROP TRIGGER IF EXISTS network_keyword_watch_insert;"+sqliteWatchKeywordInsertTrigger())

	// Version 3 moves the series memberships' catalog_titles triggers to
	// commit-time work on SQLite (titleMemberWork). DDL only.
	store.Register(component, 3, "")
	store.RegisterSQLiteApply(component, 3, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, sqliteTitleMemberQueueTriggers())
		return err
	})
	pending, repair := store.SQLiteKeyWorkRepair(titleMemberWork)
	store.RegisterSQLiteRepair(component, 3, pending, repair)
	store.RegisterLocalTable(titleMemberQueue)
	titleMemberWork.Register()

	store.RegisterLocalTable("network_index_links")
	store.RegisterLocalTable("network_index_members")
	store.RegisterLocalTable("network_index_counts")
	// The hook rebuilds every membership from the restored rows. It also
	// owns the SQLite membership queue: replaying the title triggers that
	// fill it would rebuild the restored series' memberships a second time
	// at commit, and their presence marks would move the epoch past the one
	// row-by-row writes reach.
	store.RegisterRestore("network_index_zz_counts", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{"network_index_members", "network_index_counts"},
					"TRUNCATE network_index_members,network_index_counts,"+countPendingTable, projection+memberRows("", ""),
					backfillCounts)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM network_index_members"); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, projection+memberRows("", ""))
			return err
		}, nil
	}, "network_index_members", "network_index_counts", titleMemberQueue)
}
