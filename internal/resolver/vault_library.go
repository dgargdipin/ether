package resolver

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.RegisterAfter("resolver", "vault")
	// Resolver history retains the catalogue identity even when different
	// indexers use different show names or omit the year. Bind only records
	// whose entire recorded history names the same playable item. The
	// binding reads the whole history and every alias, so it runs after the
	// server listens (libraryTitleBackfill); the migration installs the
	// table it gathers the history in.
	store.Register("resolver", 23, `
CREATE TABLE resolver_library_bind (
 release_id TEXT PRIMARY KEY, low BIGINT NOT NULL, high BIGINT NOT NULL, name TEXT NOT NULL
);
`+store.BackfillPending(libraryTitleBackfill))
	store.RegisterBackfill(libraryTitleBackfill, "resolver", 23,
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return bindLibraryTitles(ctx, tx, store.SQLite, cursor)
		},
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return bindLibraryTitles(ctx, tx, store.Postgres, cursor)
		})
	// Binding a release changes its title, which the vault's triggers look
	// up by the title index; vault_library_indexes builds it after listening.
	store.RegisterAfterVersion(libraryTitleBackfill, 1, "vault_library_indexes", 1)
	store.RegisterLocalTable("resolver_library_bind")
}

const (
	libraryTitleBackfill = "resolver_library_titles"
	libraryTitleRows     = 2000
)

// bindLibraryTitles gathers the history by release in chunks of history rows
// ("h" cursors), then binds the vault records of a range of vault keys
// ("k" cursors), then drops what it gathered.
func bindLibraryTitles(ctx context.Context, tx *sql.Tx, d store.Dialect, cursor string) (string, bool, error) {
	if cursor == "" {
		cursor = "h:0"
	}
	if from, ok := strings.CutPrefix(cursor, "h:"); ok {
		rows := store.ChunkPhaseRows(ctx, "history", libraryTitleRows)
		after, err := strconv.ParseInt(from, 10, 64)
		if err != nil {
			return cursor, false, err
		}
		var to sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM (SELECT id FROM resolver_history WHERE id>? ORDER BY id LIMIT ?) page`,
			after, rows).Scan(&to); err != nil {
			return cursor, false, err
		}
		if !to.Valid {
			return "k:", false, nil
		}
		low, high, name := "MIN(resolver_library_bind.low,excluded.low)", "MAX(resolver_library_bind.high,excluded.high)", "MAX(resolver_library_bind.name,excluded.name)"
		if d == store.Postgres {
			low, high, name = "LEAST(resolver_library_bind.low,excluded.low)", "GREATEST(resolver_library_bind.high,excluded.high)", "GREATEST(resolver_library_bind.name,excluded.name)"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_library_bind(release_id,low,high,name)
			SELECT release_id,MIN(rating_key),MAX(rating_key),MAX(title_name) FROM resolver_history
			WHERE id>? AND id<=? AND rating_key>0 AND release_id<>'' AND error='' GROUP BY release_id
			ON CONFLICT(release_id) DO UPDATE SET low=`+low+`,high=`+high+`,name=`+name, after, to.Int64); err != nil {
			return cursor, false, err
		}
		return "h:" + strconv.FormatInt(to.Int64, 10), false, nil
	}
	// Binding a release fires the vault's triggers: a row costs far more
	// than one of the history.
	rows := store.ChunkPhaseRows(ctx, "bind", libraryTitleRows)
	from := strings.TrimPrefix(cursor, "k:")
	var to sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(key) FROM (SELECT key FROM vault_aliases WHERE key>? ORDER BY key LIMIT ?) page`,
		from, rows).Scan(&to); err != nil {
		return cursor, false, err
	}
	if !to.Valid {
		_, err := tx.ExecContext(ctx, `DROP TABLE resolver_library_bind`)
		return cursor, err == nil, err
	}
	if _, err := tx.ExecContext(ctx, `
WITH picked AS (
 SELECT a.key, MIN(b.low) AS title_key, MAX(b.name) AS title_name
 FROM vault_aliases a JOIN resolver_library_bind b ON b.release_id=a.release_id
 WHERE a.key>? AND a.key<=?
 GROUP BY a.key HAVING MIN(b.low)=MAX(b.high)
)
UPDATE vault_releases SET library_catalog_key=picked.title_key,library_name=picked.title_name
FROM picked WHERE vault_releases.key=picked.key AND vault_releases.kind='torrent'
 AND vault_releases.owner_match=0 AND vault_releases.dead=0
 AND (vault_releases.library_catalog_key<>picked.title_key OR vault_releases.library_name<>picked.title_name)
 AND NOT EXISTS (SELECT 1 FROM vault_members m WHERE m.key=vault_releases.key
  AND m.episode>0 GROUP BY m.season,m.episode LIMIT 1 OFFSET 1)`, from, to.String); err != nil {
		return cursor, false, err
	}
	return "k:" + to.String, false, nil
}

func (s *Service) recordLibraryTitle(ctx context.Context, title *core.Title, release core.Release, payload []byte) error {
	w, ok := s.vault.(interface {
		SetLibraryTitle(context.Context, vault.Key, core.RatingKey, string) error
	})
	if !ok || title == nil || title.Key == 0 || release.Protocol != core.ProtocolTorrent ||
		release.Info.FullSeason || (release.Target != nil && release.Target.PackID != "") {
		return nil
	}
	hash := release.InfoHash
	if p, err := debrid.DecodePayload(payload); err == nil && p.InfoHash != "" {
		hash = p.InfoHash
	}
	if hash == "" {
		return nil
	}
	name := title.Title
	if title.HasEpisodeNumbering() {
		name = fmt.Sprintf("%s S%02dE%02d", title.ShowTitle, title.Season, title.Episode)
	} else if title.Year > 0 {
		name = fmt.Sprintf("%s (%d)", title.Title, title.Year)
	}
	return w.SetLibraryTitle(ctx, vault.TorrentKey(strings.ToLower(hash)), title.Key, name)
}
