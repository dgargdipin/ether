package catalog

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

type postgresSearchIndex struct {
	name, table, keys, where string
}

var postgresSearchIndexes = []postgresSearchIndex{
	{"catalog_titles_unicode_trgm", "catalog_titles", `(ether_search_key(ether_search_lower(title)) %1$s, ether_search_key(ether_search_lower(original_title)) %1$s)`, ""},
	{"catalog_alt_titles_unicode_trgm", "catalog_alt_titles", `(ether_search_key(ether_search_lower(title)) %1$s)`, ""},
	{"catalog_person_names_unicode_trgm", "catalog_person_names", `(ether_search_key(search_terms) %1$s)`, " WHERE credits>0"},
	{"catalog_franchises_unicode_trgm", "catalog_franchises", `(ether_search_key(ether_search_lower(name)) %1$s)`, " WHERE member_count>=2 AND name<>''"},
	{"catalog_collections_unicode_trgm", "catalog_collections", `(ether_search_key(ether_search_lower(name)) %1$s)`, ""},
}

func init() {
	store.RegisterAfter("catalog_unicode_fold", "search_unicode")
	store.Register("catalog_unicode_fold", 2, `SELECT 1;`)
	ddl := namematch.PostgresFoldFunction()
	for _, index := range postgresSearchIndexes {
		ddl += store.PostgresEmptyTrigramIndexDDL(index.table, index.name, `USING gin `+index.keys+index.where)
	}
	store.RegisterDialect("catalog_unicode_fold", 2, store.Postgres, ddl)
}

func postgresTitleFoldReady(ctx context.Context, db *sql.DB) bool {
	var ready bool
	_ = db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname='pg_trgm')
		OR (SELECT COUNT(*)=2 FROM pg_index WHERE indisvalid AND indexrelid IN
		(to_regclass('catalog_titles_unicode_trgm'),to_regclass('catalog_alt_titles_unicode_trgm')))`).Scan(&ready)
	return ready
}

// RunPostgresSearchIndexes runs on each search node. The database session
// lock chooses one builder, and each node adopts the indexes when ready.
func (c *Catalog) RunPostgresSearchIndexes(ctx context.Context) {
	if store.DialectOf(c.db) != store.Postgres || c.pgSearchReady.Load() {
		return
	}
	for ctx.Err() == nil {
		ready, err := c.ensurePostgresSearchIndexes(ctx)
		if ready {
			c.pgSearchReady.Store(true)
			c.writeGen.Add(1)
			return
		}
		if err != nil && ctx.Err() == nil {
			c.log.Warn("catalog: Unicode search indexes", "err", err)
		}
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Catalog) ensurePostgresSearchIndexes(ctx context.Context) (bool, error) {
	return store.TryPostgresIndexBuild(ctx, c.db, func(conn *sql.Conn) error {
		opclass, err := store.PostgresTrigramClass(ctx, conn)
		if err != nil || opclass == "" {
			// Servers without pg_trgm keep the scan path with the same Unicode fold.
			return err
		}
		for _, index := range postgresSearchIndexes {
			def := index.table + ` USING gin ` + strings.ReplaceAll(index.keys, "%1$s", opclass) + index.where
			if err := store.BuildPostgresIndex(ctx, conn, index.name, def); err != nil {
				return err
			}
		}
		return nil
	})
}
