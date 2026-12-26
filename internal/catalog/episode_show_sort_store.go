package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const episodeShowSortColumn = `
ALTER TABLE catalog_titles ADD COLUMN episode_show_sort_title TEXT NOT NULL DEFAULT '';
`

const episodeShowSortBackfillComponent = "catalog_episode_show_sort_backfill"

const episodeShowSortIndexes = `
CREATE INDEX catalog_episode_show_title_asc ON catalog_titles(episode_show_sort_title,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_show_title_desc ON catalog_titles(episode_show_sort_title DESC,key) WHERE type='episode' AND adult=0;
`

const episodeShowSortBackfill = `
UPDATE catalog_titles AS e SET episode_show_sort_title=s.sort_title
 FROM catalog_titles s WHERE e.type='episode' AND s.type='show' AND s.key=e.show_key AND s.sort_title<>'';
`

func init() {
	const component = "catalog_episode_show_sort"
	store.RegisterAfter(component, "catalog")
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, component) >= 1 {
			return nil, nil
		}
		// Logical imports suspend triggers, so old rows need the same
		// backfill as an in-place upgrade.
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, episodeShowSortBackfill)
			return err
		}, nil
	})
	const refreshShow = `
 UPDATE catalog_titles SET episode_show_sort_title=NEW.sort_title
 WHERE type='episode' AND show_key=NEW.key AND episode_show_sort_title<>NEW.sort_title;
`
	// Copying the titles reads every episode, so it runs after the server
	// listens, and the indexes on them are built after that. Series-title
	// sorts read the series row until then (indexedBrowseSort).
	pending := store.BackfillPending(episodeShowSortBackfillComponent)
	store.RegisterBackfill(episodeShowSortBackfillComponent, component, 1, episodeShowSortChunk, episodeShowSortChunk)
	const indexes = "catalog_episode_show_sort_indexes"
	store.Register(indexes, 1, strings.ReplaceAll(episodeShowSortIndexes, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS "))
	store.RegisterAfterVersion(indexes, 1, episodeShowSortBackfillComponent, 1)
	store.Register(component, 1, episodeShowSortColumn+pending+sqliteEpisodeShowSortChildren("")+`
CREATE TRIGGER catalog_episode_show_sort_parent_insert AFTER INSERT ON catalog_titles WHEN NEW.type='show'
 BEGIN `+refreshShow+` END;
CREATE TRIGGER catalog_episode_show_sort_parent_update AFTER UPDATE OF sort_title,type ON catalog_titles
 WHEN NEW.type='show' AND (OLD.sort_title<>NEW.sort_title OR OLD.type<>NEW.type)
 BEGIN `+refreshShow+` END;
`)
	const pgChildFunction = `FUNCTION catalog_episode_show_sort_child() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.type='episode' THEN
  IF TG_OP='UPDATE' AND OLD.type=NEW.type AND OLD.show_key=NEW.show_key THEN RETURN NEW; END IF;
  SELECT sort_title INTO NEW.episode_show_sort_title FROM catalog_titles
   WHERE key=NEW.show_key AND type='show' FOR SHARE;
  NEW.episode_show_sort_title := COALESCE(NEW.episode_show_sort_title,'');
 END IF;
 RETURN NEW;
END $$;
`
	pgTriggers := "CREATE " + pgChildFunction + `
CREATE FUNCTION catalog_episode_show_sort_parent() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.type='show' THEN
  IF TG_OP='UPDATE' AND OLD.type=NEW.type AND OLD.sort_title=NEW.sort_title THEN RETURN NULL; END IF;
  ` + refreshShow + `
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_show_sort_child BEFORE INSERT OR UPDATE OF show_key,type ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_show_sort_child();
CREATE TRIGGER catalog_episode_show_sort_parent AFTER INSERT OR UPDATE OF sort_title,type ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_show_sort_parent();
`
	store.RegisterDialect(component, 1, store.Postgres, episodeShowSortColumn+pending+pgTriggers)
	// On PostgreSQL the backfill UPDATE took over an hour on large
	// catalogues (see pgCatalogSeed). The column is filled by a table
	// rewrite instead: catalog/93's when it ran in this upgrade, otherwise
	// one of its own.
	store.RegisterPostgresApply(component, 1, func(ctx context.Context, tx *sql.Tx) error {
		if err := seedPGColumns(ctx, tx, []pgCatalogSeed{episodeShowSortSeed}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, pgTriggers)
		return err
	})
	// Episode writes also update the parent in catalog_refresh_show_added.
	// Take that lock before writing an episode so concurrent inserts for
	// one show cannot deadlock while upgrading their shared parent locks.
	store.Register(component, 2, "SELECT 1;")
	store.RegisterDialect(component, 2, store.Postgres, "CREATE OR REPLACE "+strings.Replace(pgChildFunction, "FOR SHARE", "FOR UPDATE", 1))
	store.Register(component, 3, `
CREATE INDEX catalog_episode_show_title_tie_asc ON catalog_titles(episode_show_sort_title,sort_title,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_show_title_tie_desc ON catalog_titles(episode_show_sort_title DESC,sort_title DESC,key) WHERE type='episode' AND adult=0;
`)
}

func sqliteEpisodeShowSortChildren(guard string) string {
	const refresh = `
 UPDATE catalog_titles SET episode_show_sort_title=COALESCE(
  (SELECT sort_title FROM catalog_titles WHERE key=NEW.show_key AND type='show'),'')
 WHERE key=NEW.key AND NEW.type='episode';
`
	return `
CREATE TRIGGER catalog_episode_show_sort_insert AFTER INSERT ON catalog_titles WHEN NEW.type='episode'` + guard + `
 BEGIN ` + refresh + ` END;
CREATE TRIGGER catalog_episode_show_sort_reparent AFTER UPDATE OF show_key,type ON catalog_titles
 WHEN NEW.type='episode' AND (OLD.show_key<>NEW.show_key OR OLD.type<>NEW.type)` + guard + `
 BEGIN ` + refresh + ` END;`
}

func episodeShowSortChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "catalog_titles", "e", "key", cursor, 2000)
	if err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles AS e SET episode_show_sort_title=s.sort_title
 FROM catalog_titles s WHERE `+r.Where+` AND e.type='episode' AND s.type='show' AND s.key=e.show_key AND s.sort_title<>''
 AND e.episode_show_sort_title<>s.sort_title`, r.Args...); err != nil {
		return "", false, err
	}
	return r.Next, r.Last, nil
}

// RebuildEpisodeShowSort copies each series' sort title onto its episodes,
// for a bulk load that set the triggers aside (the performance fixture).
func RebuildEpisodeShowSort(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, episodeShowSortBackfill)
	return err
}
