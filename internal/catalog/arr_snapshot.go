package catalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	networkindex.RegisterScope("arr_sync", "arr_downloaded_titles", "arr", "source_id", "$.kind='show'", "key,source_id,kind", "source_id,arr_id,kind")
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

	registerArrScanRevisions()
	registerArrDownloads()
	registerArrLocalRoots()
	const reportedRoots = `
CREATE TABLE arr_reported_roots (
 connection_id TEXT PRIMARY KEY, arr_url TEXT NOT NULL, kind TEXT NOT NULL,
 paths TEXT NOT NULL, observed_at BIGINT NOT NULL
);
`
	store.Register("arr_sync", 8, reportedRoots)
	store.RegisterDialect("arr_sync", 8, store.Postgres, reportedRoots)
	const nodeRootURL = "ALTER TABLE arr_node_roots ADD COLUMN arr_url TEXT NOT NULL DEFAULT '';"
	store.Register("arr_sync", 9, nodeRootURL)
	store.RegisterDialect("arr_sync", 9, store.Postgres, nodeRootURL)
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		index := `CREATE INDEX arr_titles_folder ON arr_titles(source_id,arr_url,` + ArrTitleFolderSQL(dialect) + `);`
		var parser, dropTriggers string
		if dialect == store.Postgres {
			// PostgreSQL 14 stores the snapshot as TEXT and needs an immutable
			// parser for the expression index.
			parser = `
CREATE OR REPLACE FUNCTION arr_snapshot_json(raw TEXT) RETURNS jsonb
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
BEGIN
 RETURN raw::jsonb;
EXCEPTION WHEN data_exception THEN
 RETURN NULL;
END;
$$;
`
			dropTriggers = `DROP TRIGGER arr_project_downloads ON arr_titles;
DROP FUNCTION arr_project_downloads();`
		} else {
			dropTriggers = `DROP TRIGGER arr_project_downloads_insert;
DROP TRIGGER arr_project_downloads_update;
DROP TRIGGER arr_project_downloads_delete;`
		}
		store.RegisterDialect("arr_sync", 5, dialect, parser+index)
		store.RegisterDialect("arr_sync", 6, dialect, parser+
			`DROP INDEX arr_titles_folder;`+index+dropTriggers+
			arrSnapshotTriggers(dialect, arrSnapshotJSON(dialect, "a.data")))
	}
}

func arrSnapshotJSON(d store.Dialect, data string) string {
	if d == store.Postgres {
		return "arr_snapshot_json(" + data + ")"
	}
	return "CASE WHEN json_valid(" + data + ") THEN " + data + " END"
}

// ArrTitlePathSQL reads the original path, returning NULL for malformed data.
func ArrTitlePathSQL(d store.Dialect) string {
	return store.JSONText(d, arrSnapshotJSON(d, "data"), "path")
}

// ArrTitleFolderSQL is the indexed key for the Arr snapshot's title path.
// The key folds slashes and case for lookup. Callers still check the
// original path so case-sensitive paths keep their exact meaning.
func ArrTitleFolderSQL(d store.Dialect) string {
	backslash := "CHAR(92)"
	if d == store.Postgres {
		backslash = "CHR(92)"
	}
	return "LOWER(RTRIM(REPLACE(TRIM(" + ArrTitlePathSQL(d) + ")," + backslash + ",'/'),'/'))"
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
			d := store.RestoreDialect(ctx)
			_, err := tx.ExecContext(ctx, "DELETE FROM arr_downloaded_titles; DELETE FROM arr_downloaded_files;"+
				arrSnapshotProjection(d, "arr_titles a", arrSnapshotJSON(d, "a.data")))
			return err
		}, nil
	}, "arr_downloaded_titles", "arr_downloaded_files")
}

func arrSnapshotProjection(d store.Dialect, from, data string) string {
	movie := "CAST(" + store.JSONText(d, data, "hasFile") + " AS TEXT) IN ('1','true')"
	count := "json_extract(" + data + ",'$.statistics.episodeFileCount')"
	files := " CROSS JOIN json_each(" + data + ",'$.etherEpisodePaths') af"
	if d == store.Postgres {
		count = "(" + data + "::jsonb->'statistics'->>'episodeFileCount')::bigint"
		files = " CROSS JOIN LATERAL jsonb_array_elements(NULLIF(" + data + "::jsonb->'etherEpisodePaths','null'::jsonb)) af(value)"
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
	return arrSnapshotProjection(d, "arr_titles a", "a.data") + arrSnapshotTriggers(d, "a.data")
}

func arrSnapshotTriggers(d store.Dialect, data string) string {
	const remove = `
DELETE FROM arr_downloaded_titles WHERE source_id=OLD.source_id AND arr_id=OLD.arr_id;
DELETE FROM arr_downloaded_files WHERE source_id=OLD.source_id AND arr_id=OLD.arr_id;
`
	// Use the same projection for backfill and live changes.
	fromNew := "(SELECT NEW.source_id AS source_id, NEW.arr_id AS arr_id, NEW.key AS key, NEW.data AS data) a"
	insert := arrSnapshotProjection(d, fromNew, data)
	if d == store.Postgres {
		return `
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
	return `
CREATE TRIGGER arr_project_downloads_insert AFTER INSERT ON arr_titles BEGIN
` + insert + `END;
CREATE TRIGGER arr_project_downloads_update AFTER UPDATE ON arr_titles BEGIN
` + remove + insert + `END;
CREATE TRIGGER arr_project_downloads_delete AFTER DELETE ON arr_titles BEGIN
` + remove + `END;
`
}

// An Arr scan reads these counters before staging files. The trigger covers
// polling, webhooks, pruning and restores in the same transaction as the data.
func registerArrScanRevisions() {
	const table = `CREATE TABLE arr_scan_revisions (
		source_id TEXT PRIMARY KEY, revision BIGINT NOT NULL
	);
	CREATE TABLE arr_scan_title_revisions (
		source_id TEXT NOT NULL, arr_id BIGINT NOT NULL, revision BIGINT NOT NULL,
		PRIMARY KEY(source_id,arr_id)
	);`
	const bump = `INSERT INTO arr_scan_revisions(source_id,revision) VALUES (%s.source_id,1)
		ON CONFLICT(source_id) DO UPDATE SET revision=arr_scan_revisions.revision+1;`
	const mark = `INSERT INTO arr_scan_title_revisions(source_id,arr_id,revision)
		SELECT NEW.source_id,NEW.arr_id,revision FROM arr_scan_revisions WHERE source_id=NEW.source_id
		ON CONFLICT(source_id,arr_id) DO UPDATE SET revision=excluded.revision;`
	const remove = `DELETE FROM arr_scan_title_revisions WHERE source_id=OLD.source_id AND arr_id=OLD.arr_id;`
	insert := fmt.Sprintf(bump, "NEW")
	deleted := fmt.Sprintf(bump, "OLD") + remove
	store.RegisterDialect("arr_sync", 7, store.SQLite, table+
		`CREATE TRIGGER arr_scan_insert AFTER INSERT ON arr_titles BEGIN `+insert+mark+` END;
		CREATE TRIGGER arr_scan_delete AFTER DELETE ON arr_titles BEGIN `+deleted+` END;
		CREATE TRIGGER arr_scan_update AFTER UPDATE ON arr_titles
		WHEN OLD.data IS NOT NEW.data OR OLD.key IS NOT NEW.key OR OLD.arr_url IS NOT NEW.arr_url
			OR OLD.source_id IS NOT NEW.source_id OR OLD.arr_id IS NOT NEW.arr_id
		BEGIN `+deleted+insert+mark+` END;`)
	store.RegisterDialect("arr_sync", 7, store.Postgres, table+
		`CREATE INDEX arr_titles_folder_scan ON arr_titles(source_id,arr_url, `+ArrTitleFolderSQL(store.Postgres)+` COLLATE "C");
`+
		`CREATE FUNCTION arr_bump_scan_revision() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF TG_OP = 'UPDATE' THEN
				IF (OLD.data,OLD.key,OLD.arr_url,OLD.source_id,OLD.arr_id)
					IS NOT DISTINCT FROM (NEW.data,NEW.key,NEW.arr_url,NEW.source_id,NEW.arr_id) THEN
					RETURN NULL;
				END IF;
			END IF;
			IF TG_OP <> 'INSERT' THEN `+deleted+` END IF;
			IF TG_OP <> 'DELETE' THEN `+insert+mark+` END IF;
			RETURN NULL;
		END;
		$$;
		CREATE TRIGGER arr_scan_revision AFTER INSERT OR UPDATE OR DELETE ON arr_titles
		FOR EACH ROW EXECUTE FUNCTION arr_bump_scan_revision();`)
	store.RegisterBackupExcludedTable("arr_scan_revisions")
	store.RegisterBackupExcludedTable("arr_scan_title_revisions")
}
