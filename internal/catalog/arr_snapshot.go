package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const migration = `
CREATE TABLE arr_webhooks (
 connection_id TEXT PRIMARY KEY, secret TEXT NOT NULL, arr_url TEXT NOT NULL,
 notification_id BIGINT NOT NULL DEFAULT 0, callback TEXT NOT NULL DEFAULT '', last_event BIGINT NOT NULL DEFAULT 0,
 active BIGINT NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE arr_titles (
 source_id TEXT NOT NULL, arr_id BIGINT NOT NULL, key BIGINT NOT NULL, arr_url TEXT NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(source_id,arr_id)
);
CREATE INDEX arr_titles_key ON arr_titles(key);
`
	store.Register("arr_sync", 1, migration)
	store.RegisterDialect("arr_sync", 1, store.Postgres, migration)

	registerArrDownloads()
	registerArrLocalRoots()
}

// registerArrLocalRoots stores the Arr root folder -> Ether folder
// mappings discovery worked out (0.4 native local files). An empty
// ether_root means Ether could not see that Arr folder.
func registerArrLocalRoots() {
	const schema = `
CREATE TABLE arr_local_roots (
 connection_id TEXT NOT NULL, arr_root TEXT NOT NULL, ether_root TEXT NOT NULL DEFAULT '',
 manual BIGINT NOT NULL DEFAULT 0, updated_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(connection_id,arr_root)
);
`
	store.Register("arr_sync", 3, schema)
	store.RegisterDialect("arr_sync", 3, store.Postgres, schema)
	// Manual paths belong to this machine and are still valid when it moves
	// its live database to PostgreSQL.
	store.RegisterBackupExcludedTable("arr_local_roots")

	// Keep the old table available to older nodes during a rolling upgrade.
	// SQLite's old rows belong to this server. In PostgreSQL the writer of
	// an old row is unknown, so only fresh discovery can assign it a node.
	const perNode = `
CREATE TABLE arr_node_roots (
 connection_id TEXT NOT NULL, node_id TEXT NOT NULL, arr_root TEXT NOT NULL,
 ether_root TEXT NOT NULL DEFAULT '', manual BIGINT NOT NULL DEFAULT 0, updated_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(connection_id,node_id,arr_root)
);
`
	store.Register("arr_sync", 4, perNode+`
INSERT INTO arr_node_roots(connection_id,node_id,arr_root,ether_root,manual,updated_at)
 SELECT connection_id,'',arr_root,ether_root,manual,updated_at FROM arr_local_roots;
`)
	store.RegisterDialect("arr_sync", 4, store.Postgres, perNode)
	store.RegisterBackupExcludedTable("arr_node_roots")
}

// The raw snapshot remains the playback source. These projections are rebuilt
// from the final stored JSON, including when an update preserves old paths.
func registerArrDownloads() {
	const schema = `
CREATE TABLE arr_downloaded_titles (
 source_id TEXT NOT NULL, arr_id BIGINT NOT NULL, key BIGINT NOT NULL, kind TEXT NOT NULL,
 PRIMARY KEY (source_id,arr_id,kind)
);
CREATE INDEX arr_downloaded_titles_keys ON arr_downloaded_titles(source_id,kind,key);
CREATE TABLE arr_downloaded_files (
 source_id TEXT NOT NULL, arr_id BIGINT NOT NULL, key BIGINT NOT NULL,
 season BIGINT, episode BIGINT, tvdb BIGINT NOT NULL
);
CREATE INDEX arr_downloaded_files_arr_id ON arr_downloaded_files(source_id,arr_id);
CREATE INDEX arr_downloaded_files_show ON arr_downloaded_files(source_id,key);
CREATE INDEX catalog_arr_episode_tvdb ON catalog_titles(show_key,tvdb,key) WHERE type='episode' AND tvdb>0;
`
	store.RegisterAfter("arr_sync", "catalog")
	store.Register("arr_sync", 2, schema+arrSnapshotMigration(store.SQLite))
	store.RegisterDialect("arr_sync", 2, store.Postgres, schema+arrSnapshotMigration(store.Postgres))
	store.RegisterLocalTable("arr_downloaded_titles")
	store.RegisterLocalTable("arr_downloaded_files")
	store.RegisterRestore("arr_downloads", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM arr_downloaded_titles; DELETE FROM arr_downloaded_files;"+
				arrSnapshotProjection(store.RestoreDialect(ctx), "arr_titles a"))
			return err
		}, nil
	}, "arr_downloaded_titles", "arr_downloaded_files")
}

func arrSnapshotProjection(d store.Dialect, from string) string {
	movie := "CAST(" + store.JSONText(d, "a.data", "hasFile") + " AS TEXT) IN ('1','true')"
	count := "json_extract(a.data,'$.statistics.episodeFileCount')"
	files := " CROSS JOIN json_each(a.data,'$.etherEpisodePaths') af"
	if d == store.Postgres {
		count = "(a.data::jsonb->'statistics'->>'episodeFileCount')::bigint"
		files = " CROSS JOIN LATERAL jsonb_array_elements(NULLIF(a.data::jsonb->'etherEpisodePaths','null'::jsonb)) af(value)"
	}
	return `
INSERT INTO arr_downloaded_titles(source_id,arr_id,key,kind)
 SELECT a.source_id,a.arr_id,a.key,'movie' FROM ` + from + ` WHERE ` + movie + `;
INSERT INTO arr_downloaded_titles(source_id,arr_id,key,kind)
 SELECT a.source_id,a.arr_id,a.key,'show' FROM ` + from + ` WHERE ` + count + `>0;
INSERT INTO arr_downloaded_files(source_id,arr_id,key,season,episode,tvdb)
 SELECT a.source_id,a.arr_id,a.key,` + store.JSONInt(d, "af.value", "season") + "," +
		store.JSONInt(d, "af.value", "episode") + ",COALESCE(" + store.JSONInt(d, "af.value", "tvdbId") + ",0)" +
		" FROM " + from + files + ";\n"
}

func arrSnapshotMigration(d store.Dialect) string {
	backfill := arrSnapshotProjection(d, "arr_titles a")
	const remove = `
DELETE FROM arr_downloaded_titles WHERE source_id=OLD.source_id AND arr_id=OLD.arr_id;
DELETE FROM arr_downloaded_files WHERE source_id=OLD.source_id AND arr_id=OLD.arr_id;
`
	// Use the same projection for backfill and live changes.
	fromNew := "(SELECT NEW.source_id AS source_id, NEW.arr_id AS arr_id, NEW.key AS key, NEW.data AS data) a"
	insert := arrSnapshotProjection(d, fromNew)
	if d == store.Postgres {
		return backfill + `
CREATE FUNCTION arr_project_downloads() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN
 ` + remove + `
 END IF;
 IF TG_OP <> 'DELETE' THEN
 ` + insert + `
 END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER arr_project_downloads AFTER INSERT OR UPDATE OR DELETE ON arr_titles
FOR EACH ROW EXECUTE FUNCTION arr_project_downloads();
`
	}
	return backfill + `
CREATE TRIGGER arr_project_downloads_insert AFTER INSERT ON arr_titles BEGIN
` + insert + `END;
CREATE TRIGGER arr_project_downloads_update AFTER UPDATE ON arr_titles BEGIN
` + remove + insert + `END;
CREATE TRIGGER arr_project_downloads_delete AFTER DELETE ON arr_titles BEGIN
` + remove + `END;
`
}
