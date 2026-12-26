package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

const localPartCandidates = `(f.match_state='personal' OR
	(f.match_state='matched' AND f.extra_type='' AND f.match_kind IN ('movie','episode')))
	AND f.kind IN (?, ?, ?)`

func init() {
	const component = "localmedia_plex_parts"
	store.RegisterAfter(component, "localmedia", "catalog", "plex_release_parts")
	const schema = `CREATE TABLE local_file_plex_releases (
		file_id BIGINT PRIMARY KEY REFERENCES local_files(id) ON DELETE CASCADE,
		release_id TEXT NOT NULL
	);`
	store.Register(component, 1, schema)
	store.Register(component, 2, "")
	// Version 3 replaces PostgreSQL's catalog_titles trigger function;
	// SQLite's triggers are unchanged.
	store.Register(component, 3, "SELECT 1;")
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schema); err != nil {
				return err
			}
			// The files already there are published after the server
			// listens (localPartsBackfill). Until a chunk reaches a file
			// it has no stored Part, as before this migration.
			if err := installCataloguePartPublication(ctx, tx, dialect); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, store.BackfillPending(localPartsBackfill))
			return err
		}
		upgradeView := func(ctx context.Context, tx *sql.Tx) error {
			return replaceCataloguePartTargets(ctx, tx, dialect)
		}
		if dialect == store.Postgres {
			store.RegisterPostgresApply(component, 1, apply)
			store.RegisterPostgresApply(component, 2, upgradeView)
			store.RegisterPostgresApply(component, 3, replacePostgresTitlePublication)
		} else {
			store.RegisterSQLiteApply(component, 1, apply)
			store.RegisterSQLiteApply(component, 2, upgradeView)
		}
	}
	store.RegisterBackfill(localPartsBackfill, component, 1, localPartsChunk(store.SQLite), localPartsChunk(store.Postgres))
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, component) > 0 {
			return nil, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			return backfillLocalParts(ctx, tx, store.RestoreDialect(ctx))
		}, nil
		// The dump carries the published Parts, and this hook publishes them
		// for a dump without them; replaying the title queue's triggers
		// would match every restored title against local files again.
	}, localPartsTitleQueue)
}

const localPartsBackfill = "localmedia_plex_parts_backfill"

// localPartsChunk publishes the next files a server held when it installed
// local_file_plex_releases. The cursor is the last file ID published.
func localPartsChunk(dialect store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var after int64
		if cursor != "" {
			var err error
			if after, err = strconv.ParseInt(cursor, 10, 64); err != nil {
				return "", false, err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT f.id FROM local_files f WHERE f.id>? AND `+localPartCandidates+`
			ORDER BY f.id LIMIT ?`, after, KindVideo, KindDisc, KindStrm, store.ChunkRows(ctx, 200))
		if err != nil {
			return "", false, err
		}
		ids, err := collectFileIDs(rows)
		if err != nil || len(ids) == 0 {
			return cursor, err == nil, err
		}
		if err := publishLocalParts(ctx, tx, dialect, ids); err != nil {
			return "", false, err
		}
		return strconv.FormatInt(ids[len(ids)-1], 10), false, nil
	}
}

func backfillLocalParts(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, `SELECT f.id FROM local_files f WHERE f.id>? AND `+localPartCandidates+`
			ORDER BY f.id LIMIT 200`, after, KindVideo, KindDisc, KindStrm)
		if err != nil {
			return err
		}
		ids, err := collectFileIDs(rows)
		if err != nil || len(ids) == 0 {
			return err
		}
		if err := publishLocalParts(ctx, tx, dialect, ids); err != nil {
			return err
		}
		after = ids[len(ids)-1]
	}
}

func collectFileIDs(rows *sql.Rows) ([]int64, error) {
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// A changed path can be the primary file or a member of a stack. Refresh
// either owner before the change becomes visible to playback readers.
func (s *Service) publishLocalPartsAtPaths(ctx context.Context, tx *sql.Tx, rootID int64, paths []string) error {
	slices.Sort(paths)
	paths = slices.Compact(paths)
	for chunk := range store.Chunks(paths, 200) {
		args := []any{rootID}
		for _, rel := range chunk {
			args = append(args, rel)
		}
		args = append(args, args...)
		in := store.Placeholders(len(chunk))
		rows, err := tx.QueryContext(ctx, `SELECT id FROM local_files WHERE root_id=? AND relpath IN (`+in+`)
			UNION SELECT p.file_id FROM local_file_parts p JOIN local_files f ON f.id=p.file_id
				WHERE f.root_id=? AND p.relpath IN (`+in+`)`, args...)
		if err != nil {
			return err
		}
		ids, err := collectFileIDs(rows)
		if err != nil {
			return err
		}
		if err := publishLocalParts(ctx, tx, store.DialectOf(s.db), ids); err != nil {
			return err
		}
	}
	return nil
}

func publishLocalParts(ctx context.Context, tx *sql.Tx, dialect store.Dialect, ids []int64) error {
	for chunk := range store.Chunks(ids, 200) {
		if err := publishLocalPartBatch(ctx, tx, dialect, chunk); err != nil {
			return err
		}
	}
	return nil
}

func publishLocalPartBatch(ctx context.Context, tx *sql.Tx, dialect store.Dialect, ids []int64) error {
	args := []any{KindVideo, KindDisc, KindStrm}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, `WITH eligible AS (SELECT f.id FROM local_files f WHERE `+localPartCandidates+
		` AND f.id IN (`+store.Placeholders(len(ids))+`)) `+releaseFilesSQL(true), args...)
	if err != nil {
		return err
	}
	hits, err := scanReleaseHits(rows, false)
	rows.Close()
	if err != nil {
		return err
	}
	if len(hits[0]) == 0 {
		return nil
	}
	owners := make([]int64, 0, len(hits[0]))
	for _, hit := range hits[0] {
		owners = append(owners, hit.ID)
	}
	stacks, err := readStackManifests(ctx, tx, dialect, owners, "", false)
	if err != nil {
		return err
	}
	for _, hit := range hits[0] {
		stack := stacks[hit.ID]
		if errors.Is(stack.err, core.ErrNotAvailable) {
			continue
		}
		if hit.MatchKind == "movie" || hit.MatchState == StatePersonal {
			hit.Episodes = nil
		}
		release := []string{ReleaseIDFor(stack.manifest.releaseGUID(hit.File))}
		changed, err := tx.ExecContext(ctx, `INSERT INTO local_file_plex_releases(file_id,release_id) VALUES(?,?)
			ON CONFLICT(file_id) DO UPDATE SET release_id=excluded.release_id
			WHERE local_file_plex_releases.release_id<>excluded.release_id`, hit.ID, release[0])
		if err != nil {
			return err
		}
		if n, err := changed.RowsAffected(); err == nil && n == 0 {
			continue
		}
		if hit.MatchState == StatePersonal {
			if err := partids.Publish(ctx, tx, core.LocalKey(hit.ID), release); err != nil {
				return err
			}
			continue
		}
		if hit.MatchKind == "movie" {
			if err := partids.Publish(ctx, tx, hit.TitleKey, release); err != nil {
				return err
			}
			continue
		}
		if hit.TMDB > 0 {
			for _, ep := range hit.Episodes {
				key := core.EpisodeKey(hit.TMDB, ep.Season, ep.Episode)
				if err := partids.Publish(ctx, tx, key, release); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func hasPartCatalogue(ctx context.Context, tx *sql.Tx, dialect store.Dialect) (bool, error) {
	exists := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='catalog_titles')`
	if dialect == store.Postgres {
		exists = `SELECT to_regclass('catalog_titles') IS NOT NULL`
	}
	var catalog bool
	err := tx.QueryRowContext(ctx, exists).Scan(&catalog)
	return catalog, err
}

// Replace the view for databases that already installed the original triggers.
// Both versions expose the same columns to those triggers.
func replaceCataloguePartTargets(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	catalog, err := hasPartCatalogue(ctx, tx, dialect)
	if err != nil || !catalog {
		return err
	}
	if dialect == store.Postgres {
		_, err := tx.ExecContext(ctx, `CREATE OR REPLACE `+cataloguePartTargetsView)
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS local_file_plex_targets`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `CREATE `+cataloguePartTargetsView)
	return err
}

// Catalogue IDs can arrive after a file is matched (including IMDb- or
// TVDB-only matches). Publish from both sides of that join.
func installCataloguePartPublication(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	catalog, err := hasPartCatalogue(ctx, tx, dialect)
	if err != nil || !catalog {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE `+cataloguePartTargetsView); err != nil {
		return err
	}
	if err := bulkPublishCatalogueParts(ctx, tx); err != nil {
		return err
	}
	const base = `INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT t.rating_key, r.release_id FROM local_file_plex_targets t
		JOIN local_file_plex_releases r ON r.file_id=t.file_id WHERE `
	const conflict = ` ON CONFLICT(rating_key,release_id) DO NOTHING;`
	fromFile := base + `t.file_id=NEW.file_id` + conflict
	if dialect == store.Postgres {
		_, err := tx.ExecContext(ctx, `
		CREATE FUNCTION local_plex_parts_from_file() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN `+fromFile+` RETURN NEW; END; $$;
		CREATE FUNCTION local_plex_parts_from_title() RETURNS trigger LANGUAGE plpgsql AS `+postgresTitlePublication+`;
		CREATE TRIGGER local_plex_parts_file AFTER INSERT OR UPDATE ON local_file_plex_releases
			FOR EACH ROW EXECUTE FUNCTION local_plex_parts_from_file();
		CREATE TRIGGER local_plex_parts_title_insert AFTER INSERT ON catalog_titles
			FOR EACH ROW EXECUTE FUNCTION local_plex_parts_from_title();
		CREATE TRIGGER local_plex_parts_title_update AFTER UPDATE OF tmdb_id,imdb,tvdb,show_key,season,episode,type ON catalog_titles
			FOR EACH ROW WHEN (OLD.tmdb_id<>NEW.tmdb_id OR OLD.imdb<>NEW.imdb OR OLD.tvdb<>NEW.tvdb OR OLD.show_key<>NEW.show_key
				OR OLD.season<>NEW.season OR OLD.episode<>NEW.episode OR OLD.type<>NEW.type)
			EXECUTE FUNCTION local_plex_parts_from_title();`)
		return err
	}
	fromTitle := base + `t.rating_key=NEW.key OR t.identity_key=NEW.key` + conflict
	_, err = tx.ExecContext(ctx, `
		CREATE TRIGGER local_plex_parts_file_insert AFTER INSERT ON local_file_plex_releases BEGIN `+fromFile+` END;
		CREATE TRIGGER local_plex_parts_file_update AFTER UPDATE ON local_file_plex_releases BEGIN `+fromFile+` END;
		CREATE TRIGGER local_plex_parts_title_insert AFTER INSERT ON catalog_titles BEGIN `+fromTitle+` END;
		CREATE TRIGGER local_plex_parts_title_update AFTER UPDATE OF tmdb_id,imdb,tvdb,show_key,season,episode,type ON catalog_titles
			WHEN OLD.tmdb_id<>NEW.tmdb_id OR OLD.imdb<>NEW.imdb OR OLD.tvdb<>NEW.tvdb OR OLD.show_key<>NEW.show_key
				OR OLD.season<>NEW.season OR OLD.episode<>NEW.episode OR OLD.type<>NEW.type
			BEGIN `+fromTitle+` END;`)
	return err
}

// postgresTitlePublication is the PostgreSQL body of the catalog_titles
// trigger: the pairs of local_file_plex_targets whose rating_key or
// identity_key is NEW.key, published for the one branch NEW's type can
// match. Filtering the view instead makes PostgreSQL plan all eight of its
// branches for every row (plpgsql replans it each time as a custom plan),
// and with catalog_titles' indexes that planning, not the lookup, is what a
// catalogue sync paid per title.
const postgresTitlePublication = `$$
DECLARE
	show_tmdb BIGINT;
	show_imdb TEXT;
	show_tvdb BIGINT;
BEGIN
	IF NEW.type = 'movie' THEN
		INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT NEW.key, r.release_id FROM local_file_plex_releases r JOIN (
			SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='movie' AND f.title_key<>0 AND f.title_key=NEW.key
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='movie' AND f.tmdb<>0 AND f.tmdb=NEW.tmdb_id
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='movie' AND f.imdb<>'' AND f.imdb=NEW.imdb
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='movie' AND f.tvdb<>0 AND f.tvdb=NEW.tvdb
		) f ON r.file_id=f.id
		ON CONFLICT(rating_key,release_id) DO NOTHING;
	ELSIF NEW.type = 'episode' THEN
		SELECT s.tmdb_id, s.imdb, s.tvdb INTO show_tmdb, show_imdb, show_tvdb
			FROM catalog_titles s WHERE s.key=NEW.show_key AND s.type='show';
		IF NOT FOUND THEN
			RETURN NEW;
		END IF;
		INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT NEW.key, r.release_id FROM local_file_episodes p
		JOIN local_file_plex_releases r ON r.file_id=p.file_id
		JOIN (
			SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.title_key<>0 AND f.title_key=NEW.show_key
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tmdb<>0 AND f.tmdb=show_tmdb
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.imdb<>'' AND f.imdb=show_imdb
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tvdb<>0 AND f.tvdb=show_tvdb
		) f ON f.id=p.file_id
		WHERE p.season=NEW.season AND p.episode=NEW.episode
		ON CONFLICT(rating_key,release_id) DO NOTHING;
	ELSIF NEW.type = 'show' THEN
		INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT e.key, r.release_id FROM (
			SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.title_key<>0 AND f.title_key=NEW.key
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tmdb<>0 AND f.tmdb=NEW.tmdb_id
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.imdb<>'' AND f.imdb=NEW.imdb
			UNION SELECT f.id FROM local_files f WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tvdb<>0 AND f.tvdb=NEW.tvdb
		) f
		JOIN local_file_plex_releases r ON r.file_id=f.id
		JOIN local_file_episodes p ON p.file_id=f.id
		JOIN catalog_titles e ON e.type='episode' AND e.show_key=NEW.key AND e.season=p.season AND e.episode=p.episode
		ON CONFLICT(rating_key,release_id) DO NOTHING;
	END IF;
	RETURN NEW;
END $$`

// replacePostgresTitlePublication swaps an installed catalog_titles trigger
// function for postgresTitlePublication. The triggers keep their names.
func replacePostgresTitlePublication(ctx context.Context, tx *sql.Tx) error {
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regprocedure('local_plex_parts_from_title()') IS NOT NULL`).Scan(&installed); err != nil || !installed {
		return err
	}
	_, err := tx.ExecContext(ctx, `CREATE OR REPLACE FUNCTION local_plex_parts_from_title() RETURNS trigger LANGUAGE plpgsql AS `+postgresTitlePublication)
	return err
}

// Separate the identity joins so each branch can use its own indexes.
const cataloguePartTargetsView = `VIEW local_file_plex_targets AS
	SELECT f.id AS file_id, t.key AS rating_key, t.key AS identity_key
	FROM local_files f JOIN catalog_titles t ON t.type='movie' AND f.title_key=t.key
	WHERE f.match_state='matched' AND f.match_kind='movie' AND f.title_key<>0
	UNION
	SELECT f.id, t.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='movie' AND f.tmdb=t.tmdb_id
	WHERE f.match_state='matched' AND f.match_kind='movie' AND f.tmdb<>0
	UNION
	SELECT f.id, t.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='movie' AND f.imdb=t.imdb
	WHERE f.match_state='matched' AND f.match_kind='movie' AND f.imdb<>''
	UNION
	SELECT f.id, t.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='movie' AND f.tvdb=t.tvdb
	WHERE f.match_state='matched' AND f.match_kind='movie' AND f.tvdb<>0
	UNION
	SELECT f.id, e.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='show' AND f.title_key=t.key
	JOIN local_file_episodes p ON p.file_id=f.id
	JOIN catalog_titles e ON e.type='episode' AND e.show_key=t.key AND e.season=p.season AND e.episode=p.episode
	WHERE f.match_state='matched' AND f.match_kind='episode' AND f.title_key<>0
	UNION
	SELECT f.id, e.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='show' AND f.tmdb=t.tmdb_id
	JOIN local_file_episodes p ON p.file_id=f.id
	JOIN catalog_titles e ON e.type='episode' AND e.show_key=t.key AND e.season=p.season AND e.episode=p.episode
	WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tmdb<>0
	UNION
	SELECT f.id, e.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='show' AND f.imdb=t.imdb
	JOIN local_file_episodes p ON p.file_id=f.id
	JOIN catalog_titles e ON e.type='episode' AND e.show_key=t.key AND e.season=p.season AND e.episode=p.episode
	WHERE f.match_state='matched' AND f.match_kind='episode' AND f.imdb<>''
	UNION
	SELECT f.id, e.key, t.key
	FROM local_files f JOIN catalog_titles t ON t.type='show' AND f.tvdb=t.tvdb
	JOIN local_file_episodes p ON p.file_id=f.id
	JOIN catalog_titles e ON e.type='episode' AND e.show_key=t.key AND e.season=p.season AND e.episode=p.episode
	WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tvdb<>0`

// bulkPublishCatalogueParts publishes existing catalogue matches without
// firing the per-file trigger once per row during initial setup.
func bulkPublishCatalogueParts(ctx context.Context, tx *sql.Tx) error {
	// WHERE TRUE disambiguates the upsert from a join clause in SQLite.
	const q = `INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT t.rating_key, r.release_id FROM local_file_plex_targets t
		JOIN local_file_plex_releases r ON r.file_id=t.file_id
		WHERE TRUE
		ON CONFLICT(rating_key,release_id) DO NOTHING`
	_, err := tx.ExecContext(ctx, q)
	return err
}

// On SQLite the Parts of a title that local files match are published at
// commit (store.SQLiteKeyWork) for the titles the catalog_titles triggers
// queue. As trigger bodies the eight-way match against local files put 66
// KiB into every title upsert, and ran for every title inserted, in a
// catalogue with no local file at all. Titles queue only while some local
// file has a release.
const localPartsTitleQueue = "local_plex_parts_title_pending"

var localPartsTitleWork = store.SQLiteKeyWork{
	Name:    "local file Parts",
	Queue:   localPartsTitleQueue,
	Columns: []string{"key"},
	Tables:  []string{"catalog_titles"},
	Apply:   applyLocalPartsTitles,
}

// The match runs a key at a time, as the trigger did: SQLite pushes a key
// into each of the view's eight arms, so each reads the files of that one
// title by index, but it does not push a list of keys there, and the view
// would read every local file.
var (
	sqliteLocalPartsNext = `SELECT q.id,q.key FROM ` + store.SQLiteKeyQueued(localPartsTitleQueue) + ` q
		WHERE q.id>?1 AND q.id<=?2 ORDER BY q.id LIMIT 1`
	sqliteLocalPartsTitleApply = []string{sqliteLocalPartsTitle("rating_key"), sqliteLocalPartsTitle("identity_key")}
)

// sqliteLocalPartsTitle publishes the Parts whose target (an episode, a
// movie) or identity (a series, a movie) is the key: one statement each,
// so that each arm reads the title by key and its files by index.
func sqliteLocalPartsTitle(column string) string {
	return `INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT t.rating_key, r.release_id FROM local_file_plex_targets t
		JOIN local_file_plex_releases r ON r.file_id=t.file_id WHERE t.` + column + `=?1
		ON CONFLICT(rating_key,release_id) DO NOTHING`
}

func applyLocalPartsTitles(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
	var next [2]int64
	for id := int64(0); ; id = next[0] {
		found, err := conn.Ints(ctx, sqliteLocalPartsNext, next[:], id, high)
		if err != nil || !found {
			return err
		}
		for _, statement := range sqliteLocalPartsTitleApply {
			if _, err := conn.Exec(ctx, statement, next[1]); err != nil {
				return err
			}
		}
	}
}

func init() {
	const component = "localmedia_plex_parts"
	// Version 4 moves the catalog_titles triggers to commit-time work on
	// SQLite (localPartsTitleWork). DDL only. (Version 3 is PostgreSQL's
	// title publication, queue/042-pg-tier-migration.)
	store.Register(component, 4, "")
	store.RegisterSQLiteApply(component, 4, func(ctx context.Context, tx *sql.Tx) error {
		// The queue always exists: the startup repair reads it.
		if _, err := tx.ExecContext(ctx, localPartsTitleWork.Schema()); err != nil {
			return err
		}
		var installed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND name='local_plex_parts_title_insert')`).Scan(&installed); err != nil || !installed {
			return err
		}
		const released = "EXISTS (SELECT 1 FROM local_file_plex_releases)"
		_, err := tx.ExecContext(ctx, `
DROP TRIGGER local_plex_parts_title_insert;
DROP TRIGGER local_plex_parts_title_update;
CREATE TRIGGER local_plex_parts_title_insert AFTER INSERT ON catalog_titles WHEN `+released+`
 BEGIN `+localPartsTitleWork.Enqueue("NEW.key")+` END;
CREATE TRIGGER local_plex_parts_title_update AFTER UPDATE OF tmdb_id,imdb,tvdb,show_key,season,episode,type ON catalog_titles
 WHEN (OLD.tmdb_id<>NEW.tmdb_id OR OLD.imdb<>NEW.imdb OR OLD.tvdb<>NEW.tvdb OR OLD.show_key<>NEW.show_key
  OR OLD.season<>NEW.season OR OLD.episode<>NEW.episode OR OLD.type<>NEW.type) AND `+released+`
 BEGIN `+localPartsTitleWork.Enqueue("NEW.key")+` END;`)
		return err
	})
	pending, repair := store.SQLiteKeyWorkRepair(localPartsTitleWork)
	store.RegisterSQLiteRepair(component, 4, pending, repair)
	store.RegisterLocalTable(localPartsTitleQueue)
	localPartsTitleWork.Register()
}
