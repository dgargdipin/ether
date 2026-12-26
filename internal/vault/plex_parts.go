package vault

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "vault_plex_parts"
	store.RegisterAfter(component, "vault", "catalog", "plex_release_parts")
	// Publishing every stored release's parts is proportional to the vault:
	// /2 owes it as an online backfill, in chunks after the server listens,
	// and /1, which did the same before /2 repeated it, does nothing. A
	// release not reached yet has no published parts, as in v0.4.1.
	store.Register(component, 1, "SELECT 1;")
	store.Register(component, 2, store.BackfillPending(vaultPartsBackfill))
	store.RegisterBackfill(vaultPartsBackfill, component, 2, vaultPartsChunk(store.SQLite), vaultPartsChunk(store.Postgres))
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, component) < 2 {
			return func(ctx context.Context, tx *sql.Tx) error {
				return backfillVaultParts(ctx, tx, store.RestoreDialect(ctx))
			}, nil
		}
		return nil, nil
	})
}

func vaultPartsHaveCatalogue(ctx context.Context, q store.Querier, dialect store.Dialect) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='catalog_titles')`
	if dialect == store.Postgres {
		query = `SELECT to_regclass('catalog_titles') IS NOT NULL`
	}
	var found bool
	err := q.QueryRowContext(ctx, query).Scan(&found)
	return found, err
}

const vaultPartsBackfill = "vault_plex_parts_backfill"

// vaultPartsReleases is the most releases one chunk publishes.
const vaultPartsReleases = 200

func backfillVaultParts(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	cursor := ""
	for {
		next, done, err := vaultPartsChunk(dialect)(ctx, tx, cursor)
		if err != nil || done {
			return err
		}
		cursor = next
	}
}

func vaultPartsChunk(dialect store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		catalogue, err := vaultPartsHaveCatalogue(ctx, tx, dialect)
		if err != nil {
			return "", false, err
		}
		limit := store.ChunkRows(ctx, vaultPartsReleases)
		rows, err := tx.QueryContext(ctx, `SELECT key FROM vault_releases
				WHERE key>? AND dead=0 AND kind='usenet' AND NOT (`+pluginNZBKeyFilter+`)
				ORDER BY key LIMIT ?`, Key(cursor), limit)
		if err != nil {
			return "", false, err
		}
		keys, err := readVaultPartKeys(rows)
		if err != nil {
			return "", false, err
		}
		for _, key := range keys {
			if err := publishVaultParts(ctx, tx, key, catalogue); err != nil {
				return "", false, err
			}
		}
		if len(keys) < limit {
			return "", true, nil
		}
		return string(keys[len(keys)-1]), false, nil
	}
}

func readVaultPartKeys(rows *sql.Rows) ([]Key, error) {
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var key Key
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// Publish each stored episode's pack binding in the same transaction as its
// coordinates. The binding also covers alternate numbering selected later.
func publishVaultParts(ctx context.Context, tx *sql.Tx, key Key, catalogue bool) error {
	entry := Entry{Key: key, Kind: KindUsenet}
	var raw string
	var season, episode, year int
	var title string
	err := tx.QueryRowContext(ctx, `SELECT catalog_key,title_type,tmdb,tvdb,imdb,cache_id,info,season,episode,title_key,year,name
		FROM vault_releases WHERE key=? AND kind='usenet' AND NOT (`+pluginNZBKeyFilter+`)`, key).
		Scan(&entry.Binding.Key, &entry.Binding.Type, &entry.Binding.IDs.TMDB, &entry.Binding.IDs.TVDB, &entry.Binding.IDs.IMDB,
			&entry.CacheID, &raw, &season, &episode, &title, &year, &entry.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Invalid older metadata is already handled as empty by vault reads.
	_ = json.Unmarshal([]byte(raw), &entry.Info)
	release := ReleaseFor(entry)
	if release.Info.Title == "" && release.Info.Height == 0 && release.Info.Source == core.SourceUnknown {
		release.Info = releaseparse.Parse(release.Name)
	}
	binding := entry.Binding
	if binding.Key.Kind() == core.KindMovie {
		return partids.Publish(ctx, tx, binding.Key, []string{release.ID})
	}
	if binding.Key.Kind() == core.KindEpisode {
		return publishVaultEpisodeParts(ctx, tx, binding.Key, release, season, episode)
	}
	rows, err := tx.QueryContext(ctx, `SELECT season,episode FROM vault_members WHERE key=? AND episode>0
		UNION SELECT season,episode FROM vault_member_episodes WHERE key=? AND episode>0
		UNION SELECT ?,? WHERE CAST(? AS BIGINT)>0`, key, key, season, episode, episode)
	if err != nil {
		return err
	}
	var coordinates []core.EpisodeNumber
	for rows.Next() {
		var ep core.EpisodeNumber
		if err := rows.Scan(&ep.Season, &ep.Episode); err != nil {
			rows.Close()
			return err
		}
		coordinates = append(coordinates, ep)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	movie := binding.Type == core.TypeMovie || (binding.Type == "" && len(coordinates) == 0 && season == 0)
	tmdb := binding.IDs.TMDB
	if binding.Key.Kind() == core.KindShow && binding.Key.TMDB() > 0 {
		tmdb = binding.Key.TMDB()
	}
	var keys []core.RatingKey
	if catalogue {
		kind := core.TypeShow
		if movie {
			kind = core.TypeMovie
		}
		keys, err = vaultPartCatalogueKeys(ctx, tx, binding, kind, title, year)
		if err != nil {
			return err
		}
	}
	if movie {
		if tmdb > 0 {
			keys = append(keys, core.MovieKey(tmdb))
		}
		slices.Sort(keys)
		for _, movieKey := range slices.Compact(keys) {
			if err := partids.Publish(ctx, tx, movieKey, []string{release.ID}); err != nil {
				return err
			}
		}
		return nil
	}
	if binding.Key.Kind() == core.KindShow {
		keys = append(keys, binding.Key)
	}
	if tmdb > 0 {
		keys = append(keys, core.ShowKey(tmdb))
	}
	slices.Sort(keys)
	for _, show := range slices.Compact(keys) {
		if err := publishVaultShowParts(ctx, tx, show, release, coordinates, catalogue); err != nil {
			return err
		}
	}
	return nil
}

// Match the saved catalogue key or provider identities. The normalized
// title is also available on imports that predate provider bindings.
func vaultPartCatalogueKeys(ctx context.Context, tx *sql.Tx, binding TitleBinding, kind core.MediaType, title string, year int) ([]core.RatingKey, error) {
	var matches []string
	var args []any
	if binding.Key != 0 {
		matches = append(matches, "SELECT key FROM catalog_titles WHERE key=?")
		args = append(args, binding.Key)
	} else {
		if binding.IDs.TMDB > 0 {
			matches = append(matches, "SELECT key FROM catalog_titles WHERE tmdb_id=? AND type=?")
			args = append(args, binding.IDs.TMDB, kind)
		}
		if binding.IDs.TVDB > 0 {
			matches = append(matches, "SELECT key FROM catalog_titles WHERE tvdb=? AND type=?")
			args = append(args, binding.IDs.TVDB, kind)
		}
		if binding.IDs.IMDB != "" {
			matches = append(matches, "SELECT key FROM catalog_titles WHERE imdb=? AND type=?")
			args = append(args, binding.IDs.IMDB, kind)
		}
		if title != "" && binding.IDs == (core.IDs{}) {
			matches = append(matches, "SELECT key FROM catalog_titles WHERE type=? AND (sort_title=? OR LOWER(title)=?) AND (year=? OR ?=0)")
			args = append(args, kind, title, title, year, year)
		}
	}
	if len(matches) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, strings.Join(matches, " UNION "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func publishVaultShowParts(ctx context.Context, tx *sql.Tx, show core.RatingKey, release core.Release, episodes []core.EpisodeNumber, catalogue bool) error {
	for _, ep := range episodes {
		var keys []core.RatingKey
		if tmdb := show.TMDB(); tmdb > 0 {
			keys = append(keys, core.EpisodeKey(tmdb, ep.Season, ep.Episode))
		}
		if catalogue {
			rows, err := tx.QueryContext(ctx, `SELECT key FROM catalog_titles
				WHERE type='episode' AND show_key=? AND season=? AND episode=?`, show, ep.Season, ep.Episode)
			if err != nil {
				return err
			}
			for rows.Next() {
				var key core.RatingKey
				if err := rows.Scan(&key); err != nil {
					rows.Close()
					return err
				}
				keys = append(keys, key)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		slices.Sort(keys)
		for _, key := range slices.Compact(keys) {
			if err := publishVaultEpisodeParts(ctx, tx, key, release, ep.Season, ep.Episode); err != nil {
				return err
			}
		}
	}
	return nil
}

func publishVaultEpisodeParts(ctx context.Context, tx *sql.Tx, key core.RatingKey, release core.Release, season, episode int) error {
	ids := []string{release.ID}
	if pack := partids.VaultPack(release); pack != "" {
		ids = append(ids, pack)
	}
	if episode > 0 && release.UsenetEpisodePack() {
		target := core.ReleaseTarget{Season: season, Episode: episode}
		ids = append(ids, core.TargetReleaseID(release.ID, target))
	}
	return partids.Publish(ctx, tx, key, ids)
}
