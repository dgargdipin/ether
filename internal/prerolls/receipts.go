package prerolls

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const schema = `
CREATE TABLE preroll_attempts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  preroll_seq BIGINT NOT NULL REFERENCES prerolls(seq) ON DELETE CASCADE,
  viewer_id BIGINT NOT NULL,
  feature_key BIGINT NOT NULL,
  feature_title TEXT NOT NULL,
  created_at BIGINT NOT NULL,
  received_at BIGINT
);
CREATE INDEX preroll_attempts_clip ON preroll_attempts(preroll_seq);
CREATE INDEX preroll_attempts_viewer ON preroll_attempts(viewer_id);
CREATE INDEX preroll_attempts_created ON preroll_attempts(created_at);
`
	store.RegisterAfter("preroll_receipts", "prerolls")
	store.Register("preroll_receipts", 1, schema)
	store.RegisterViewerTable("preroll_receipts", "preroll_attempts", "viewer_id", store.ViewerMergeUnion)
}

func (s *Service) newAttempt(ctx context.Context, req core.PrerollRequest, seq int64) (core.RatingKey, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO preroll_attempts
		(preroll_seq,viewer_id,feature_key,feature_title,created_at) VALUES(?,?,?,?,?) RETURNING id`,
		seq, req.Viewer.ID, int64(req.Feature.Key), clip(featureTitle(req.Feature), 300), s.now().UnixNano()).Scan(&id)
	if err != nil {
		return 0, err
	}
	key := core.PrerollAttemptKey(id)
	if key == 0 {
		return 0, errors.New("pre-roll attempt ID out of range")
	}
	return key, nil
}

func (s *Service) clipSeq(ctx context.Context, key core.RatingKey) int64 {
	id := key.PrerollAttemptID()
	if id == 0 {
		return key.PrerollID()
	}
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT preroll_seq FROM preroll_attempts WHERE id=?`, id).Scan(&seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Warn("read pre-roll selection", "err", err)
	}
	return seq
}

// Started records the receipt and history atomically. The attempt's primary
// key and conditional update allow one receipt even across worker restarts
// and after the statistics row is pruned.
func (s *Service) Started(ctx context.Context, play core.PrerollPlay) {
	if !play.Key.IsPreroll() || play.Viewer == nil {
		return
	}
	if err := s.recordPlay(ctx, play); err != nil {
		s.log.Warn("record pre-roll play", "key", play.Key, "err", err)
	}
}

func (s *Service) recordPlay(ctx context.Context, play core.PrerollPlay) error {
	now := s.now().UnixNano()
	name := play.Viewer.Title
	if name == "" {
		name = play.Viewer.Username
	}
	insert := `INSERT INTO prerolls_plays(preroll_seq,viewer_id,viewer_name,rating_key,title,client,at)
		SELECT seq,?,?,?,?,?,? FROM prerolls WHERE seq=?`
	seq := play.Key.PrerollID()
	id := play.Key.PrerollAttemptID()
	postgres := store.DialectOf(s.db) == store.Postgres
	if postgres {
		insert += " FOR KEY SHARE"
	}
	if id == 0 {
		// Existing direct clip links still play and have no selection receipt.
		_, err := s.db.ExecContext(ctx, insert,
			play.Viewer.ID, clip(name, 120), int64(play.Feature), clip(play.FeatureTitle, 300), clip(play.Client, 120), now, seq)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Match deletion's lock order: definition, then cascading attempts.
	if postgres {
		err := tx.QueryRowContext(ctx, `SELECT p.seq FROM prerolls p JOIN preroll_attempts a
			ON a.preroll_seq=p.seq WHERE a.id=? AND a.viewer_id=? FOR KEY SHARE OF p`,
			id, play.Viewer.ID).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	var feature int64
	var title string
	err = tx.QueryRowContext(ctx, `UPDATE preroll_attempts SET received_at=?
		WHERE id=? AND viewer_id=? AND received_at IS NULL
		RETURNING preroll_seq,feature_key,feature_title`, now, id, play.Viewer.ID).Scan(&seq, &feature, &title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insert, play.Viewer.ID, clip(name, 120), feature, title, clip(play.Client, 120), now, seq); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) pruneAttempts(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM preroll_attempts WHERE created_at<?`, s.now().Add(-MaxRetention).UnixNano())
	return err
}
