package overlays

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
)

// RekeyTitle carries owner artwork with the mapped title and children.
// At a collision, keep choices already set on the destination.
func RekeyTitle(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange) error {
	for _, r := range ranges {
		if r.Delta == 0 {
			continue
		}
		rows, err := tx.QueryContext(ctx, `DELETE FROM overlays_artwork WHERE item_key BETWEEN ? AND ? RETURNING item_key,value`, r.First, r.Last)
		if err != nil {
			return err
		}
		type binding struct {
			key int64
			raw string
		}
		var moved []binding
		for rows.Next() {
			var b binding
			if err := rows.Scan(&b.key, &b.raw); err != nil {
				rows.Close()
				return err
			}
			moved = append(moved, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, b := range moved {
			if err := mergeArtwork(ctx, tx, b.key+r.Delta, b.raw); err != nil {
				return err
			}
		}
	}
	return nil
}

func mergeArtwork(ctx context.Context, tx *sql.Tx, key int64, previous string) error {
	var current string
	// Lock any existing destination row before reading and merging its choices.
	err := tx.QueryRowContext(ctx, `INSERT INTO overlays_artwork(item_key,value) VALUES(?,?)
		ON CONFLICT(item_key) DO UPDATE SET value=overlays_artwork.value RETURNING value`, key, previous).Scan(&current)
	if err != nil || current == previous {
		return err
	}
	var from, to Artwork
	if err := json.Unmarshal([]byte(previous), &from); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(current), &to); err != nil {
		return err
	}
	if len(to.Stills) == 0 {
		to.Stills = from.Stills
	}
	if to.PinnedStill == "" {
		to.PinnedStill = from.PinnedStill
	}
	if to.PinnedPoster == "" {
		to.PinnedPoster = from.PinnedPoster
	}
	if to.PinnedBackdrop == "" {
		to.PinnedBackdrop = from.PinnedBackdrop
	}
	if len(to.Posters) == 0 {
		to.Posters = from.Posters
	}
	if len(to.Backdrops) == 0 {
		to.Backdrops = from.Backdrops
	}
	merged, err := json.Marshal(to)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE overlays_artwork SET value=? WHERE item_key=?`, string(merged), key)
	return err
}
