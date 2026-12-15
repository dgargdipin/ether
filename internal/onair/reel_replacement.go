package onair

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

func lockReel(ctx context.Context, tx *sql.Tx, id string) (Reel, error) {
	var r Reel
	var data string
	err := tx.QueryRowContext(ctx, "UPDATE onair_reels SET data=data WHERE id=? RETURNING data", id).Scan(&data)
	if err == sql.ErrNoRows {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	err = json.Unmarshal([]byte(data), &r)
	return r, err
}

// finishReplacement publishes the encoded clip and removes its predecessor
// in one commit. A failed job leaves both the original clip and its source intact.
func (s *Service) finishReplacement(ctx context.Context, reel string, encoded ReelClip) error {
	s.assetMu.Lock()
	defer s.assetMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockReelBudget(ctx, tx); err != nil {
		return err
	}
	r, err := lockReel(ctx, tx, reel)
	if err != nil {
		return err
	}
	c, err := lockClip(ctx, tx, reel, encoded.ID)
	if err != nil {
		return err
	}
	old, err := lockClip(ctx, tx, reel, c.Replacing)
	if err != nil && err != ErrNotFound {
		return err
	}
	// An import can still be downloading when its replacement finishes.
	imported, err := tx.ExecContext(ctx, "DELETE FROM onair_imports WHERE reel_id=? AND id=?", reel, c.Replacing)
	if err != nil {
		return err
	}
	n, err := imported.RowsAffected()
	if err != nil {
		return err
	}
	if old.ID == "" && n == 0 {
		return fmt.Errorf("original clip was removed")
	}
	c.Replaces, c.Replacing = c.Replacing, ""
	c.NormalizedKey = encoded.NormalizedKey
	c.Status, c.Progress, c.DurationMS, c.Error = "ready", 100, encoded.DurationMS, ""
	if err = writeClip(ctx, tx, reel, c); err != nil {
		return err
	}
	if old.ID != "" {
		if _, err = tx.ExecContext(ctx, "UPDATE onair_reel_clips SET created_at=(SELECT created_at FROM onair_reel_clips WHERE id=?) WHERE id=?", old.ID, c.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM onair_reel_clips WHERE reel_id=? AND id=?", reel, old.ID); err != nil {
			return err
		}
		if err = s.dropUnusedReelSources(ctx, tx, []string{old.SourceDigest}); err != nil {
			return err
		}
	}
	order := r.Clips[:0]
	for _, clip := range r.Clips {
		switch clip.ID {
		case c.Replaces:
			order = append(order, ReelClip{ID: c.ID})
		case c.ID:
			// The replacement belongs in the original clip's position.
		default:
			order = append(order, clip)
		}
	}
	r.Clips = order
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE onair_reels SET data=? WHERE id=?", string(data), reel); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.cancelImport(c.Replaces)
	if old.ID != "" {
		s.removeUnreferenced(ctx, old.SourceDigest)
		s.forgetReelClip(reel, old)
	}
	return nil
}
