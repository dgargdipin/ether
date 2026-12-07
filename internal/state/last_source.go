package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("state", 4, `
CREATE TABLE state_source_sequence (id INTEGER PRIMARY KEY AUTOINCREMENT);
CREATE TABLE state_last_source (
 user_id INTEGER NOT NULL, rating_key INTEGER NOT NULL, session_order INTEGER NOT NULL, sequence INTEGER NOT NULL,
 revision TEXT NOT NULL, release_digest TEXT NOT NULL, video_codec TEXT NOT NULL,
 height INTEGER NOT NULL, hdr INTEGER, PRIMARY KEY(user_id,rating_key)
);`)
}

// BeginSourceSession obtains a shared monotonic epoch before any accepted
// samples. A late report from an older session cannot replace a newer one.
func (s *State) BeginSourceSession(ctx context.Context) (int64, error) {
	// Hold the connection until even an automatic rollback on cancellation
	// has finished. Broker shutdown joins these writes before closing the pool.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var epoch int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO state_source_sequence DEFAULT VALUES RETURNING id`).Scan(&epoch); err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM state_source_sequence WHERE id=?`, epoch); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return epoch, nil
}

// RecordLastSource stores only source-bound facts. Session epoch precedes the
// sample order, so old sessions and delayed transactions cannot overwrite newer
// accepted samples. It describes the last durable sample, which can lag if a
// later asynchronous write fails. Unknown revision clears prior facts.
func (s *State) RecordLastSource(ctx context.Context, userID int64, key core.RatingKey, epoch, sequence int64, source core.PlaybackSourceObservation) error {
	return s.recordLastSource(ctx, userID, key, epoch, sequence, source, nil)
}

func (s *State) recordLastSource(ctx context.Context, userID int64, key core.RatingKey, epoch, sequence int64, source core.PlaybackSourceObservation, beforeWrite func() error) error {
	if userID <= 0 || key <= 0 || epoch <= 0 || sequence <= 0 {
		return core.ErrUnauthorized
	}
	if source.Revision == "" {
		source = core.PlaybackSourceObservation{}
	}
	if len(source.Revision) > 128 || len(source.ReleaseID) > 512 || len(source.VideoCodec) > 64 || source.Height < 0 || source.Height > 100000 || strings.ContainsRune(source.ReleaseID, '\x00') {
		return core.ErrNotAvailable
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if beforeWrite != nil {
		if err = beforeWrite(); err != nil {
			return err
		}
	}
	var hdr any
	if source.HDR != nil {
		if *source.HDR {
			hdr = 1
		} else {
			hdr = 0
		}
	}
	digest := ""
	if source.ReleaseID != "" {
		sum := sha256.Sum256([]byte(source.ReleaseID))
		digest = hex.EncodeToString(sum[:])
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state_last_source(user_id,rating_key,session_order,sequence,revision,release_digest,video_codec,height,hdr) VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(user_id,rating_key) DO UPDATE SET session_order=excluded.session_order,sequence=excluded.sequence,revision=excluded.revision,release_digest=excluded.release_digest,video_codec=excluded.video_codec,height=excluded.height,hdr=excluded.hdr WHERE state_last_source.session_order<excluded.session_order OR (state_last_source.session_order=excluded.session_order AND state_last_source.sequence<excluded.sequence)`, userID, int64(key), epoch, sequence, source.Revision, digest, source.VideoCodec, source.Height, hdr)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// LastSource returns nil for unknown source identity or an untouched item.
func (s *State) LastSource(ctx context.Context, userID int64, key core.RatingKey) (*core.PlaybackSourceHistory, error) {
	var source core.PlaybackSourceHistory
	var hdr sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT revision,release_digest,video_codec,height,hdr FROM state_last_source WHERE user_id=? AND rating_key=?`, userID, int64(key)).Scan(&source.Revision, &source.ReleaseDigest, &source.VideoCodec, &source.Height, &hdr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if source.Revision == "" {
		return nil, nil
	}
	if hdr.Valid {
		value := hdr.Int64 != 0
		source.HDR = &value
	}
	return &source, nil
}
