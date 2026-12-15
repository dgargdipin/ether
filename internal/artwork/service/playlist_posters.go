package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (a Source) checkPlaylistPosterAccess(ctx context.Context, req frontend.ArtworkRequest) error {
	if a.ManualArtworkDB == nil || a.Playlists == nil || req.Viewer == nil || req.Item.Kind() != core.KindPlaylist {
		return core.ErrNotFound
	}
	if reader, ok := a.Playlists.(interface {
		GetHeader(context.Context, int64, core.RatingKey) (*core.Playlist, error)
	}); ok {
		_, err := reader.GetHeader(ctx, req.Viewer.ID, req.Item)
		return err
	}
	_, err := a.Playlists.Get(ctx, req.Viewer.ID, req.Item)
	return err
}

func (a Source) storePlaylistPoster(ctx context.Context, req frontend.ArtworkRequest, data []byte, ct string) error {
	if err := a.checkPlaylistPosterAccess(ctx, req); err != nil {
		return err
	}
	db := a.ManualArtworkDB
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := req.Item.TMDB()
	tag := fmt.Sprintf("%x", sha256.Sum256(data))
	// Lock the owned playlist before writing its blob so concurrent selection
	// and deletion cannot leave the playlist pointing at a missing poster.
	result, err := tx.ExecContext(ctx, `UPDATE state_playlists SET poster_tag=?,updated_at=? WHERE id=? AND user_id=?`,
		tag, a.now().UnixNano(), id, req.Viewer.ID)
	if err := playlistPosterUpdateResult(result, err); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_playlist_posters(playlist_id,tag,data,content_type)
		VALUES(?,?,?,?) ON CONFLICT(playlist_id,tag) DO NOTHING`, id, tag, data, ct); err != nil {
		return err
	}
	return tx.Commit()
}

func (a Source) SelectPlaylistPoster(ctx context.Context, req frontend.ArtworkRequest, tag string) error {
	if err := a.checkArtworkUploader(req, frontend.ImagePoster); err != nil {
		return err
	}
	if err := a.checkPlaylistPosterAccess(ctx, req); err != nil {
		return err
	}
	result, err := a.ManualArtworkDB.ExecContext(ctx, `UPDATE state_playlists SET poster_tag=?,updated_at=?
		WHERE id=? AND user_id=? AND (?='' OR EXISTS (
			SELECT 1 FROM state_playlist_posters WHERE playlist_id=state_playlists.id AND tag=?
		))`, tag, a.now().UnixNano(), req.Item.TMDB(), req.Viewer.ID, tag, tag)
	return playlistPosterUpdateResult(result, err)
}

func playlistPosterUpdateResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return core.ErrNotFound
	}
	return err
}

func (a Source) PlaylistPosterTags(ctx context.Context, req frontend.ArtworkRequest) ([]string, error) {
	if err := a.checkPlaylistPosterAccess(ctx, req); err != nil {
		return nil, err
	}
	rows, err := a.ManualArtworkDB.QueryContext(ctx, `SELECT poster.tag FROM state_playlist_posters poster
		JOIN state_playlists playlist ON playlist.id=poster.playlist_id
		WHERE playlist.id=? AND playlist.user_id=? ORDER BY poster.tag`, req.Item.TMDB(), req.Viewer.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func (a Source) ReadPlaylistPoster(ctx context.Context, req frontend.ArtworkRequest, tag string) ([]byte, string, error) {
	if err := a.checkPlaylistPosterAccess(ctx, req); err != nil {
		return nil, "", err
	}
	var data []byte
	var ct string
	err := a.ManualArtworkDB.QueryRowContext(ctx, `SELECT poster.data,poster.content_type FROM state_playlist_posters poster
		JOIN state_playlists playlist ON playlist.id=poster.playlist_id WHERE playlist.id=? AND playlist.user_id=?
		AND poster.tag=COALESCE(NULLIF(?,''),playlist.poster_tag)`, req.Item.TMDB(), req.Viewer.ID, tag).Scan(&data, &ct)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	return data, ct, err
}
