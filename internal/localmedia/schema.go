package localmedia

import (
	"context"
	"database/sql"
	_ "github.com/braedonsaunders/ether/internal/favorites"
	_ "github.com/braedonsaunders/ether/internal/state" // Personal watch ranks share the watch-state transaction.
	"github.com/braedonsaunders/ether/internal/store"
)

// Schema (component "localmedia"). Hot reads are all indexed:
//   - files by matched title (title_key / tmdb / imdb / tvdb / anidb) for playback,
//   - files by (root, dir) and dirs by (root, parent) for the scanner,
//   - struck files by (root, missing_since) for ConfirmMissing,
//   - the needs-look queue in its read order (newest first, v2),
//   - personal browse in its read order (folder chain, v2; folder tree & mtime, v4),
//   - root health counts live on the root row, kept by the writer.
//
// Nothing on a client path scans local_files. The v2 indexes came
// from the 1M-file gate (etherperf localbench): without them the
// needs-a-look and personal pages sorted every queued or personal
// row to render their first page, so those pages' database time grew
// with the library.
const (
	personalFilterSchemaVersion    = 8
	personalSearchSchemaVersion    = 9
	personalSecondarySchemaVersion = 10
)

func init() {
	store.RegisterAfter("localmedia", "libraries", "state", "favorites")
	store.Register("localmedia", 1, schemaSQLite)
	store.RegisterDialect("localmedia", 1, store.Postgres, schemaPostgres)
	store.Register("localmedia", 2, schemaV2)
	store.RegisterDialect("localmedia", 2, store.Postgres, schemaV2)
	// v3: folder-level match overrides imported from the retired
	// Local folders plugin, plus one-time import bookkeeping.
	const v3 = `
CREATE TABLE local_imported_matches (
	root_id INTEGER NOT NULL,
	dir     TEXT    NOT NULL,
	tmdb    INTEGER NOT NULL,
	kind    TEXT    NOT NULL,
	PRIMARY KEY (root_id, dir)
);
CREATE TABLE local_import_state (
	name    TEXT PRIMARY KEY,
	done_at INTEGER NOT NULL
);
`
	store.Register("localmedia", 3, v3)
	store.RegisterDialect("localmedia", 3, store.Postgres, v3)
	store.Register("localmedia", 4, schemaV4SQLite)
	store.RegisterDialect("localmedia", 4, store.Postgres, schemaV4Postgres)
	store.Register("localmedia", 5, personalIndexMigration(store.SQLite))
	store.RegisterRestore("localmedia_personal_index", restorePersonalIndex, personalEntriesTable, personalCountsTable, personalRankRows, personalRankCounts, personalRankWatch, personalRankFavorite)
	store.RegisterDialect("localmedia", 5, store.Postgres, personalIndexMigration(store.Postgres))
	store.Register("localmedia", 6, "SELECT 1;")
	store.RegisterSQLiteApply("localmedia", 6, func(ctx context.Context, tx *sql.Tx) error {
		return migratePersonalRank(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply("localmedia", 6, func(ctx context.Context, tx *sql.Tx) error {
		return migratePersonalRank(ctx, tx, store.Postgres)
	})
	const v7 = `
ALTER TABLE local_files ADD COLUMN runtime_reviewed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX local_files_runtime_review ON local_files(root_id, id)
	WHERE runtime_reviewed=0 AND match_state='matched' AND manual=0 AND match_source<>'arr';
`
	store.Register("localmedia", 7, v7)
	store.RegisterDialect("localmedia", 7, store.Postgres, v7)

	store.Register("localmedia", personalFilterSchemaVersion, "SELECT 1;")
	store.RegisterSQLiteApply("localmedia", personalFilterSchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		return migratePersonalRankFilters(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply("localmedia", personalFilterSchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		return migratePersonalRankFilters(ctx, tx, store.Postgres)
	})
	store.Register("localmedia", personalSearchSchemaVersion, "SELECT 1;")
	store.RegisterSQLiteApply("localmedia", personalSearchSchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, personalSearchMigration(store.SQLite)); err != nil {
			return err
		}
		return BackfillPersonalSearch(ctx, tx)
	})
	store.RegisterPostgresApply("localmedia", personalSearchSchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, personalSearchMigration(store.Postgres)); err != nil {
			return err
		}
		return BackfillPersonalSearch(ctx, tx)
	})
	store.RegisterRestore("localmedia_personal_search", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreSourceVersion(ctx, "localmedia") < personalSearchSchemaVersion {
				return BackfillPersonalSearch(ctx, tx)
			}
			return nil
		}, nil
	}, personalSearchTable)

	store.Register("localmedia", personalSecondarySchemaVersion, "SELECT 1;")
	store.RegisterSQLiteApply("localmedia", personalSecondarySchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		return migrateSecondaryRanks(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply("localmedia", personalSecondarySchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		return migrateSecondaryRanks(ctx, tx, store.Postgres)
	})
	store.RegisterRestore("localmedia_secondary_ranks", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreSourceVersion(ctx, "localmedia") < personalSecondarySchemaVersion {
				return rebuildSecondaryRanks(ctx, tx, store.RestoreDialect(ctx))
			}
			return nil
		}, nil
	})
	store.Register("localmedia", 11, personalScanRankMigration())
	store.RegisterDialect("localmedia", 11, store.Postgres, "SELECT 1;")
	// Recheck directories fingerprinted before Arr mount links were supported.
	const v12 = `UPDATE local_dirs SET mtime=0;`
	store.Register("localmedia", 12, v12)
	store.RegisterDialect("localmedia", 12, store.Postgres, v12)
	const v13 = `
ALTER TABLE local_files ADD COLUMN probe_failed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX local_files_probe_failed_recent ON local_files(updated_at DESC, id)
	WHERE probe_failed<>0 AND missing_since=0 AND match_state<>'ignored';
`
	store.Register("localmedia", 13, v13)
	store.RegisterDialect("localmedia", 13, store.Postgres, v13)
	const v14 = `ALTER TABLE local_files ADD COLUMN arr_evidence TEXT NOT NULL DEFAULT '';`
	store.Register("localmedia", 14, v14)
	store.RegisterDialect("localmedia", 14, store.Postgres, v14)
	store.Register("localmedia", sidecarIdentitySchemaVersion, sidecarIdentitySchema)
	store.RegisterDialect("localmedia", sidecarIdentitySchemaVersion, store.Postgres, sidecarIdentitySchema)
	store.RegisterRestore("localmedia_sidecar_ids", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreSourceVersion(ctx, "localmedia") < sidecarIdentitySchemaVersion {
				_, err := tx.ExecContext(ctx, backfillSidecarIDs)
				return err
			}
			return nil
		}, nil
	})
	const nodeRoots = `
CREATE TABLE local_node_roots (
	root_id BIGINT NOT NULL REFERENCES local_roots(id) ON DELETE CASCADE,
	node_id TEXT NOT NULL,
	path TEXT NOT NULL,
	online INTEGER NOT NULL,
	offline_reason TEXT NOT NULL,
	network INTEGER NOT NULL,
	dir_times_unreliable INTEGER NOT NULL,
	scan_interrupted INTEGER NOT NULL,
	last_scan_started BIGINT NOT NULL,
	last_scan_finished BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (root_id, node_id)
);`
	store.Register("localmedia", 17, nodeRoots)
	store.RegisterDialect("localmedia", 17, store.Postgres, nodeRoots)
	store.RegisterLocalTable("local_node_roots")
	const bindingPending = `ALTER TABLE local_roots ADD COLUMN binding_pending INTEGER NOT NULL DEFAULT 0;`
	store.Register("localmedia", 18, bindingPending)
	store.RegisterDialect("localmedia", 18, store.Postgres, bindingPending)
	const matchEvidenceSchema = `ALTER TABLE local_files ADD COLUMN match_evidence TEXT NOT NULL DEFAULT '';`
	store.Register("localmedia", 19, matchEvidenceSchema)
	store.RegisterDialect("localmedia", 19, store.Postgres, matchEvidenceSchema)
	store.Register("localmedia", 20, catalogueWorkSchema)
	store.RegisterDialect("localmedia", 20, store.Postgres, catalogueWorkSchema)
	const rootEpochs = `
    ALTER TABLE local_roots ADD COLUMN binding_generation BIGINT NOT NULL DEFAULT 0;
    ALTER TABLE local_roots ADD COLUMN scan_epoch BIGINT NOT NULL DEFAULT 0;
    ALTER TABLE local_node_roots ADD COLUMN scan_epoch BIGINT NOT NULL DEFAULT 0;
    `
	store.Register("localmedia", 21, rootEpochs)
	store.RegisterDialect("localmedia", 21, store.Postgres, rootEpochs)
	store.Register("localmedia", 22, "SELECT 1;")
	store.RegisterDialect("localmedia", 22, store.Postgres, personalPostgresBatchMigration())
	const rootFileKeyVolume = `ALTER TABLE local_roots ADD COLUMN file_key_volume BIGINT NOT NULL DEFAULT 0;`
	store.Register("localmedia", 23, rootFileKeyVolume)
	store.RegisterDialect("localmedia", 23, store.Postgres, rootFileKeyVolume)
	// The guard only coordinates SQLite scan writes within one transaction.
	store.RegisterLocalTable(personalScanRankGuard)
}

const schemaV2 = `
CREATE INDEX local_files_needs_look_recent ON local_files(updated_at DESC, id) WHERE match_state = 'needs_look';
CREATE INDEX local_personal_browse ON local_personal(folder_chain, title, file_id);
CREATE INDEX local_files_root_dir_rel ON local_files(root_id, dir, relpath);
DROP INDEX IF EXISTS local_files_root_dir;
CREATE INDEX local_dirs_parent_rel ON local_dirs(root_id, parent, relpath);
DROP INDEX IF EXISTS local_dirs_parent;
`

const schemaV4SQLite = `
INSERT INTO local_seq(id, next) VALUES (3, 1) ON CONFLICT(id) DO NOTHING;
CREATE TABLE local_personal_folders (
	id          INTEGER PRIMARY KEY,
	library_id  INTEGER NOT NULL,
	path        TEXT    NOT NULL,
	parent_path TEXT    NOT NULL DEFAULT '',
	name        TEXT    NOT NULL,
	UNIQUE (library_id, path)
);
CREATE INDEX local_personal_folders_parent ON local_personal_folders(library_id, parent_path, name, id);
ALTER TABLE local_personal ADD COLUMN library_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE local_personal ADD COLUMN parent_path TEXT NOT NULL DEFAULT '';
ALTER TABLE local_personal ADD COLUMN mtime INTEGER NOT NULL DEFAULT 0;
UPDATE local_personal SET
	library_id = COALESCE((SELECT r.library_id FROM local_files f JOIN local_roots r ON r.id = f.root_id WHERE f.id = local_personal.file_id), 0),
	parent_path = COALESCE((SELECT f.dir FROM local_files f WHERE f.id = local_personal.file_id), ''),
	mtime = COALESCE((SELECT f.mtime FROM local_files f WHERE f.id = local_personal.file_id), 0);
CREATE INDEX local_personal_parent ON local_personal(library_id, parent_path, title, file_id);
CREATE INDEX local_personal_lib_title ON local_personal(library_id, title, file_id);
CREATE INDEX local_personal_mtime ON local_personal(library_id, mtime DESC, file_id DESC);
`

const schemaV4Postgres = `
INSERT INTO local_seq(id, next) VALUES (3, 1) ON CONFLICT(id) DO NOTHING;
CREATE TABLE local_personal_folders (
	id          BIGINT PRIMARY KEY,
	library_id  BIGINT NOT NULL,
	path        TEXT   NOT NULL,
	parent_path TEXT   NOT NULL DEFAULT '',
	name        TEXT   NOT NULL,
	UNIQUE (library_id, path)
);
CREATE INDEX local_personal_folders_parent ON local_personal_folders(library_id, parent_path, name, id);
ALTER TABLE local_personal ADD COLUMN library_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE local_personal ADD COLUMN parent_path TEXT NOT NULL DEFAULT '';
ALTER TABLE local_personal ADD COLUMN mtime BIGINT NOT NULL DEFAULT 0;
UPDATE local_personal SET
	library_id = COALESCE((SELECT r.library_id FROM local_files f JOIN local_roots r ON r.id = f.root_id WHERE f.id = local_personal.file_id), 0),
	parent_path = COALESCE((SELECT f.dir FROM local_files f WHERE f.id = local_personal.file_id), ''),
	mtime = COALESCE((SELECT f.mtime FROM local_files f WHERE f.id = local_personal.file_id), 0);
CREATE INDEX local_personal_parent ON local_personal(library_id, parent_path, title, file_id);
CREATE INDEX local_personal_lib_title ON local_personal(library_id, title, file_id);
CREATE INDEX local_personal_mtime ON local_personal(library_id, mtime DESC, file_id DESC);
`

const schemaSQLite = `
CREATE TABLE local_seq (id INTEGER PRIMARY KEY, next INTEGER NOT NULL);
INSERT INTO local_seq(id, next) VALUES (1, 1), (2, 1);
CREATE TABLE local_roots (
	id                    INTEGER PRIMARY KEY,
	library_id            INTEGER NOT NULL,
	path                  TEXT    NOT NULL,
	device_id             TEXT    NOT NULL DEFAULT '',
	network               INTEGER NOT NULL DEFAULT 0,
	online                INTEGER NOT NULL DEFAULT 1,
	offline_reason        TEXT    NOT NULL DEFAULT '',
	dir_times_unreliable  INTEGER NOT NULL DEFAULT 0,
	scan_interrupted      INTEGER NOT NULL DEFAULT 0,
	last_scan_started     INTEGER NOT NULL DEFAULT 0,
	last_scan_finished    INTEGER NOT NULL DEFAULT 0,
	file_count            INTEGER NOT NULL DEFAULT 0,
	needs_look_count      INTEGER NOT NULL DEFAULT 0,
	unreadable_count      INTEGER NOT NULL DEFAULT 0,
	created_at            INTEGER NOT NULL,
	updated_at            INTEGER NOT NULL
);
CREATE INDEX local_roots_library ON local_roots(library_id);
CREATE TABLE local_dirs (
	root_id     INTEGER NOT NULL,
	relpath     TEXT    NOT NULL,
	parent      TEXT    NOT NULL DEFAULT '',
	mtime       INTEGER NOT NULL DEFAULT 0,
	entry_count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (root_id, relpath)
);
CREATE INDEX local_dirs_parent ON local_dirs(root_id, parent);
CREATE TABLE local_files (
	id            INTEGER PRIMARY KEY,
	root_id       INTEGER NOT NULL,
	relpath       TEXT    NOT NULL,
	disk_relpath  TEXT    NOT NULL DEFAULT '',
	dir           TEXT    NOT NULL DEFAULT '',
	size          INTEGER NOT NULL DEFAULT 0,
	mtime         INTEGER NOT NULL DEFAULT 0,
	key_volume    INTEGER NOT NULL DEFAULT 0,
	key_index     INTEGER NOT NULL DEFAULT 0,
	kind          INTEGER NOT NULL DEFAULT 0,
	probe         TEXT,
	match_state   TEXT    NOT NULL DEFAULT 'unmatched',
	match_source  TEXT    NOT NULL DEFAULT '',
	confidence    REAL    NOT NULL DEFAULT 0,
	match_kind    TEXT    NOT NULL DEFAULT '',
	title_key     INTEGER NOT NULL DEFAULT 0,
	tmdb          INTEGER NOT NULL DEFAULT 0,
	imdb          TEXT    NOT NULL DEFAULT '',
	tvdb          INTEGER NOT NULL DEFAULT 0,
	anidb         INTEGER NOT NULL DEFAULT 0,
	season        INTEGER NOT NULL DEFAULT -1,
	edition       TEXT    NOT NULL DEFAULT '',
	version_group TEXT    NOT NULL DEFAULT '',
	extra_type    TEXT    NOT NULL DEFAULT '',
	extra_of      TEXT    NOT NULL DEFAULT '',
	missing_since INTEGER NOT NULL DEFAULT 0,
	strikes       INTEGER NOT NULL DEFAULT 0,
	manual        INTEGER NOT NULL DEFAULT 0,
	unreadable    INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	UNIQUE (root_id, relpath)
);
CREATE INDEX local_files_title_key ON local_files(title_key) WHERE match_state = 'matched' AND title_key <> 0;
CREATE INDEX local_files_tmdb ON local_files(tmdb) WHERE match_state = 'matched' AND tmdb <> 0;
CREATE INDEX local_files_imdb ON local_files(imdb) WHERE match_state = 'matched' AND imdb <> '';
CREATE INDEX local_files_tvdb ON local_files(tvdb) WHERE match_state = 'matched' AND tvdb <> 0;
CREATE INDEX local_files_anidb ON local_files(anidb) WHERE match_state = 'matched' AND anidb <> 0;
CREATE INDEX local_files_root_dir ON local_files(root_id, dir);
CREATE INDEX local_files_root_key ON local_files(root_id, key_volume, key_index) WHERE key_volume <> 0 OR key_index <> 0;
CREATE INDEX local_files_needs_look ON local_files(root_id, relpath) WHERE match_state = 'needs_look';
CREATE INDEX local_files_missing ON local_files(root_id, missing_since) WHERE missing_since > 0;
CREATE TABLE local_file_episodes (
	file_id  INTEGER NOT NULL,
	season   INTEGER NOT NULL,
	episode  INTEGER NOT NULL,
	absolute INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (file_id, season, episode)
);
CREATE INDEX local_file_episodes_se ON local_file_episodes(season, episode, file_id);
CREATE TABLE local_file_parts (
	file_id INTEGER NOT NULL,
	ord     INTEGER NOT NULL,
	relpath TEXT    NOT NULL,
	PRIMARY KEY (file_id, ord)
);
CREATE TABLE local_sidecars (
	file_id    INTEGER NOT NULL,
	relpath    TEXT    NOT NULL,
	language   TEXT    NOT NULL DEFAULT '',
	forced     INTEGER NOT NULL DEFAULT 0,
	sdh        INTEGER NOT NULL DEFAULT 0,
	is_default INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (file_id, relpath)
);
CREATE TABLE local_candidates (
	file_id INTEGER NOT NULL,
	rank    INTEGER NOT NULL,
	tmdb    INTEGER NOT NULL DEFAULT 0,
	imdb    TEXT    NOT NULL DEFAULT '',
	tvdb    INTEGER NOT NULL DEFAULT 0,
	anidb   INTEGER NOT NULL DEFAULT 0,
	title   TEXT    NOT NULL DEFAULT '',
	year    INTEGER NOT NULL DEFAULT 0,
	kind    TEXT    NOT NULL DEFAULT '',
	score   REAL    NOT NULL DEFAULT 0,
	PRIMARY KEY (file_id, rank)
);
CREATE TABLE local_personal (
	file_id      INTEGER PRIMARY KEY,
	folder_chain TEXT    NOT NULL DEFAULT '[]',
	title        TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX local_personal_title ON local_personal(title);
`

const schemaPostgres = `
CREATE TABLE local_seq (id BIGINT PRIMARY KEY, next BIGINT NOT NULL);
INSERT INTO local_seq(id, next) VALUES (1, 1), (2, 1);
CREATE TABLE local_roots (
	id                    BIGINT PRIMARY KEY,
	library_id            BIGINT  NOT NULL,
	path                  TEXT    NOT NULL,
	device_id             TEXT    NOT NULL DEFAULT '',
	network               INTEGER NOT NULL DEFAULT 0,
	online                INTEGER NOT NULL DEFAULT 1,
	offline_reason        TEXT    NOT NULL DEFAULT '',
	dir_times_unreliable  INTEGER NOT NULL DEFAULT 0,
	scan_interrupted      INTEGER NOT NULL DEFAULT 0,
	last_scan_started     BIGINT  NOT NULL DEFAULT 0,
	last_scan_finished    BIGINT  NOT NULL DEFAULT 0,
	file_count            BIGINT  NOT NULL DEFAULT 0,
	needs_look_count      BIGINT  NOT NULL DEFAULT 0,
	unreadable_count      BIGINT  NOT NULL DEFAULT 0,
	created_at            BIGINT  NOT NULL,
	updated_at            BIGINT  NOT NULL
);
CREATE INDEX local_roots_library ON local_roots(library_id);
CREATE TABLE local_dirs (
	root_id     BIGINT NOT NULL,
	relpath     TEXT   NOT NULL,
	parent      TEXT   NOT NULL DEFAULT '',
	mtime       BIGINT NOT NULL DEFAULT 0,
	entry_count BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (root_id, relpath)
);
CREATE INDEX local_dirs_parent ON local_dirs(root_id, parent);
CREATE TABLE local_files (
	id            BIGINT PRIMARY KEY,
	root_id       BIGINT  NOT NULL,
	relpath       TEXT    NOT NULL,
	disk_relpath  TEXT    NOT NULL DEFAULT '',
	dir           TEXT    NOT NULL DEFAULT '',
	size          BIGINT  NOT NULL DEFAULT 0,
	mtime         BIGINT  NOT NULL DEFAULT 0,
	key_volume    BIGINT  NOT NULL DEFAULT 0,
	key_index     BIGINT  NOT NULL DEFAULT 0,
	kind          INTEGER NOT NULL DEFAULT 0,
	probe         TEXT,
	match_state   TEXT             NOT NULL DEFAULT 'unmatched',
	match_source  TEXT             NOT NULL DEFAULT '',
	confidence    DOUBLE PRECISION NOT NULL DEFAULT 0,
	match_kind    TEXT             NOT NULL DEFAULT '',
	title_key     BIGINT  NOT NULL DEFAULT 0,
	tmdb          BIGINT  NOT NULL DEFAULT 0,
	imdb          TEXT    NOT NULL DEFAULT '',
	tvdb          BIGINT  NOT NULL DEFAULT 0,
	anidb         BIGINT  NOT NULL DEFAULT 0,
	season        INTEGER NOT NULL DEFAULT -1,
	edition       TEXT    NOT NULL DEFAULT '',
	version_group TEXT    NOT NULL DEFAULT '',
	extra_type    TEXT    NOT NULL DEFAULT '',
	extra_of      TEXT    NOT NULL DEFAULT '',
	missing_since BIGINT  NOT NULL DEFAULT 0,
	strikes       INTEGER NOT NULL DEFAULT 0,
	manual        INTEGER NOT NULL DEFAULT 0,
	unreadable    INTEGER NOT NULL DEFAULT 0,
	created_at    BIGINT  NOT NULL,
	updated_at    BIGINT  NOT NULL,
	UNIQUE (root_id, relpath)
);
CREATE INDEX local_files_title_key ON local_files(title_key) WHERE match_state = 'matched' AND title_key <> 0;
CREATE INDEX local_files_tmdb ON local_files(tmdb) WHERE match_state = 'matched' AND tmdb <> 0;
CREATE INDEX local_files_imdb ON local_files(imdb) WHERE match_state = 'matched' AND imdb <> '';
CREATE INDEX local_files_tvdb ON local_files(tvdb) WHERE match_state = 'matched' AND tvdb <> 0;
CREATE INDEX local_files_anidb ON local_files(anidb) WHERE match_state = 'matched' AND anidb <> 0;
CREATE INDEX local_files_root_dir ON local_files(root_id, dir);
CREATE INDEX local_files_root_key ON local_files(root_id, key_volume, key_index) WHERE key_volume <> 0 OR key_index <> 0;
CREATE INDEX local_files_needs_look ON local_files(root_id, relpath) WHERE match_state = 'needs_look';
CREATE INDEX local_files_missing ON local_files(root_id, missing_since) WHERE missing_since > 0;
CREATE TABLE local_file_episodes (
	file_id  BIGINT  NOT NULL,
	season   INTEGER NOT NULL,
	episode  INTEGER NOT NULL,
	absolute INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (file_id, season, episode)
);
CREATE INDEX local_file_episodes_se ON local_file_episodes(season, episode, file_id);
CREATE TABLE local_file_parts (
	file_id BIGINT  NOT NULL,
	ord     INTEGER NOT NULL,
	relpath TEXT    NOT NULL,
	PRIMARY KEY (file_id, ord)
);
CREATE TABLE local_sidecars (
	file_id    BIGINT  NOT NULL,
	relpath    TEXT    NOT NULL,
	language   TEXT    NOT NULL DEFAULT '',
	forced     INTEGER NOT NULL DEFAULT 0,
	sdh        INTEGER NOT NULL DEFAULT 0,
	is_default INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (file_id, relpath)
);
CREATE TABLE local_candidates (
	file_id BIGINT  NOT NULL,
	rank    INTEGER NOT NULL,
	tmdb    BIGINT  NOT NULL DEFAULT 0,
	imdb    TEXT    NOT NULL DEFAULT '',
	tvdb    BIGINT  NOT NULL DEFAULT 0,
	anidb   BIGINT  NOT NULL DEFAULT 0,
	title   TEXT    NOT NULL DEFAULT '',
	year    INTEGER NOT NULL DEFAULT 0,
	kind    TEXT             NOT NULL DEFAULT '',
	score   DOUBLE PRECISION NOT NULL DEFAULT 0,
	PRIMARY KEY (file_id, rank)
);
CREATE TABLE local_personal (
	file_id      BIGINT PRIMARY KEY,
	folder_chain TEXT NOT NULL DEFAULT '[]',
	title        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX local_personal_title ON local_personal(title);
`
