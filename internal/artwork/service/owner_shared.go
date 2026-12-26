package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type ownerArtworkSlot struct {
	key  core.RatingKey
	kind string
}

type ownerArtworkRow struct {
	data        []byte
	contentType string
	stamp       string
}

func artworkBit(kind string) int {
	switch kind {
	case frontend.ImagePoster:
		return core.ManualPoster
	case frontend.ImageBackdrop:
		return core.ManualBackdrop
	case frontend.ImageLogo:
		return core.ManualLogo
	case frontend.ImageStill:
		return core.ManualStill
	default:
		return 0
	}
}

func artworkCollectionKey(key core.RatingKey) bool {
	return (key.Kind() == core.KindCollection || key.Kind() == core.KindSmart) && !key.IsEphemeral() && !key.IsHomeNetwork()
}

func ownerStorageKey(key core.RatingKey) core.RatingKey {
	if artworkCollectionKey(key) {
		key, _ = key.CollectionSection()
	}
	return key
}

func ownerRow(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key core.RatingKey, kind string) (ownerArtworkRow, error) {
	var row ownerArtworkRow
	err := db.QueryRowContext(ctx, `SELECT data,content_type,stamp FROM catalog_manual_artwork WHERE key=? AND kind=?`, ownerStorageKey(key), kind).Scan(&row.data, &row.contentType, &row.stamp)
	if err == sql.ErrNoRows {
		err = nil
	}
	return row, err
}

func artworkDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (a Source) lockOwnerTitles(ctx context.Context, tx *sql.Tx, keys []int64) error {
	if len(keys) == 0 || store.DialectOf(a.ManualArtworkDB) != store.Postgres {
		return nil
	}
	_, err := store.LockCatalogueShows(ctx, tx, nil, keys)
	return err
}

func writeOwnerRow(ctx context.Context, tx *sql.Tx, key core.RatingKey, kind string, row ownerArtworkRow) error {
	key = ownerStorageKey(key)
	bit := artworkBit(kind)
	if bit == 0 {
		return core.ErrUnsupported
	}
	if !artworkCollectionKey(key) {
		var err error
		if row.stamp == "" {
			_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET manual_artwork=manual_artwork & ~CAST(? AS BIGINT) WHERE key=?`, bit, key)
		} else {
			var result sql.Result
			result, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET manual_artwork=manual_artwork | ? WHERE key=?`, bit, key)
			if err == nil {
				var n int64
				n, err = result.RowsAffected()
				if err == nil && n != 1 {
					return core.ErrNotFound
				}
			}
		}
		if err != nil {
			return err
		}
	}
	if row.stamp == "" {
		_, err := tx.ExecContext(ctx, `DELETE FROM catalog_manual_artwork WHERE key=? AND kind=?`, key, kind)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp)
		VALUES(?,?,?,?,?) ON CONFLICT(key,kind) DO UPDATE SET data=excluded.data,content_type=excluded.content_type,stamp=excluded.stamp`, key, kind, row.data, row.contentType, row.stamp)
	return err
}

func (a Source) uploadSharedArtwork(ctx context.Context, key core.RatingKey, kind string, row ownerArtworkRow, initial bool) error {
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return err
	}
	if key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason {
		if err := a.lockOwnerTitles(ctx, tx, []int64{int64(key)}); err != nil {
			return err
		}
	}
	if initial {
		var overridden bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_title_overrides WHERE key=? AND field='stillImage')`, key).Scan(&overridden); err != nil || overridden {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp)
			VALUES(?,'still-source',?,?,?) ON CONFLICT DO NOTHING`, key, row.data, row.contentType, row.stamp)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		// A first extraction supplies the automatic fallback. Applying artwork
		// before extraction must not let that job replace the active still.
		var selected bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_manual_artwork WHERE key=? AND kind='still')`, key).Scan(&selected); err != nil {
			return err
		}
		if selected {
			return tx.Commit()
		}
	}
	if err := writeOwnerRow(ctx, tx, key, kind, row); err != nil {
		return err
	}
	if kind == frontend.ImageStill && !initial {
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_title_overrides(key,field,source_value,value)
			VALUES(?,'stillImage','','') ON CONFLICT DO NOTHING`, key); err != nil {
			return err
		}
	}
	return a.commitOwnerArtwork(tx)
}

func (a Source) commitOwnerArtwork(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if a.ManualArtworkChanged != nil {
		a.ManualArtworkChanged()
	}
	return nil
}

func (a Source) OwnerCollectionArtworkVersion(ctx context.Context, key core.RatingKey, kind string) string {
	if !artworkCollectionKey(key) {
		return ""
	}
	return opaqueOwnerArtworkVersion(a.manualArtworkRevision(ctx, key, kind).renderVersion())
}

func (a Source) ClearManualArtwork(ctx context.Context, viewer *core.Viewer, key core.RatingKey, kind string) error {
	if err := a.checkArtworkUploader(frontend.ArtworkRequest{Item: key, Viewer: viewer}, kind); err != nil {
		return err
	}
	if !manualArtworkKind(kind) || a.ManualArtworkDB == nil || key.IsPluginKey() || a.isPersonalKey(key) {
		return core.ErrNotAvailable
	}
	if artworkCollectionKey(key) {
		if _, err := a.collection(ctx, frontend.ArtworkRequest{Item: key, Viewer: viewer}); err != nil {
			return err
		}
	} else if title, err := a.title(ctx, key); err != nil || title == nil || !a.visible(ctx, viewer, title) {
		return core.ErrNotFound
	}
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return err
	}
	if key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason {
		if err := a.lockOwnerTitles(ctx, tx, []int64{int64(key)}); err != nil {
			return err
		}
	}
	var prior ownerArtworkRow
	if kind == frontend.ImageStill {
		prior, err = ownerRow(ctx, tx, key, "still-source")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_title_overrides WHERE key=? AND field='stillImage'`, key); err != nil {
			return err
		}
	}
	if err := writeOwnerRow(ctx, tx, key, kind, prior); err != nil {
		return err
	}
	return a.commitOwnerArtwork(tx)
}

func (a Source) clearSharedOwnerUploads(ctx context.Context) (bool, error) {
	tx, err := a.ManualArtworkDB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := lockOwnerArtwork(ctx, tx); err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key,kind FROM catalog_manual_artwork
		WHERE kind IN ('poster','backdrop') AND stamp LIKE 'owner:%' ORDER BY key,kind LIMIT 256`)
	if err != nil {
		return false, err
	}
	type slot struct {
		key  core.RatingKey
		kind string
	}
	var batch []slot
	var keys []int64
	for rows.Next() {
		var item slot
		if err := rows.Scan(&item.key, &item.kind); err != nil {
			rows.Close()
			return false, err
		}
		batch = append(batch, item)
		if !artworkCollectionKey(item.key) {
			keys = append(keys, int64(item.key))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(batch) == 0 {
		return false, err
	}
	if err := a.lockOwnerTitles(ctx, tx, keys); err != nil {
		return false, err
	}
	for _, item := range batch {
		if err := writeOwnerRow(ctx, tx, item.key, item.kind, ownerArtworkRow{}); err != nil {
			return false, err
		}
	}
	return len(batch) == 256, a.commitOwnerArtwork(tx)
}
