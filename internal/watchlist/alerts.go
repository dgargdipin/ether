package watchlist

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/google/uuid"
)

func init() {
	store.Register("watchlist_availability_alerts", 1, `
CREATE TABLE watchlist_title_alerts(user_id INTEGER NOT NULL,item_key INTEGER NOT NULL,generation TEXT NOT NULL,label TEXT NOT NULL,at INTEGER NOT NULL,PRIMARY KEY(user_id,item_key));
CREATE INDEX watchlist_title_alerts_pending ON watchlist_title_alerts(at);
`)
	store.Register("watchlist_episodes", 3, `
CREATE INDEX watchlist_episodes_alerts_pending ON watchlist_episodes_alerts(at) WHERE sent=0;
`)
}

const (
	alertLease = 2 * time.Minute
	// Keep the established episode retry limit for plain notifiers and
	// persistent queue failures. Title alerts continue retrying while available.
	alertAttempts = 5
)

// OnceNotifier queues at most one alert per key across a restart or failed
// acknowledgement. Plain notifiers can repeat a successful enqueue on retry.
type OnceNotifier interface {
	TitleAvailableOnce(ctx context.Context, key, title string) error
}

type availabilityAlert struct {
	key        core.RatingKey
	userID     int64
	generation string // empty for the owner-wide, single-generation episode alert
	label      string
	at         int64 // lease timestamp
}

func titleAlert(userID int64, title core.Title, at int64) availabilityAlert {
	return availabilityAlert{key: title.Key, userID: userID, generation: uuid.NewString(), label: title.Title, at: at}
}

func (a availabilityAlert) onceKey() string {
	if a.generation == "" {
		return episodeOnceKey(a.key)
	}
	return "watchlist.title:" + a.generation
}

// recordAlert writes the pending alert in the same transaction as availability.
// Episode scope is owner-wide. Title scope is the viewer or household set and
// title, with a new generation once availability was reset or membership ended.
func (s *Service) recordAlert(ctx context.Context, tx *sql.Tx, cfg Settings, a availabilityAlert) (bool, error) {
	if !cfg.Notify || s.o.Notifier == nil {
		return false, nil
	}
	var res sql.Result
	var err error
	if a.generation == "" {
		res, err = tx.ExecContext(ctx, `INSERT INTO watchlist_episodes_alerts(episode_key,label,at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, a.key, a.label, a.at)
	} else {
		res, err = tx.ExecContext(ctx, `INSERT INTO watchlist_title_alerts(user_id,item_key,generation,label,at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, a.userID, a.key, a.generation, a.label, a.at)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Service) sendAlert(ctx context.Context, a availabilityAlert) error {
	var err error
	if once, ok := s.o.Notifier.(OnceNotifier); ok {
		err = once.TitleAvailableOnce(ctx, a.onceKey(), a.label)
	} else {
		err = s.o.Notifier.TitleAvailable(ctx, a.label)
	}
	if err != nil {
		s.o.Logger.Warn("watchlist: availability alert failed; retrying later", "item", a.key, "err", err)
		return nil
	}
	if a.generation == "" {
		_, err := s.db.ExecContext(ctx, `UPDATE watchlist_episodes_alerts SET sent=1 WHERE episode_key=? AND at=?`, a.key, a.at)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Match the generation and lease so a late acknowledgement cannot mark
	// a different transition sent. Update the title first, as in recordAlert.
	_, err = tx.ExecContext(ctx, `UPDATE watchlist_items SET notified=1 WHERE user_id=? AND item_key=? AND available>0
		AND EXISTS(SELECT 1 FROM watchlist_title_alerts WHERE user_id=? AND item_key=? AND generation=? AND at=?)`,
		a.userID, a.key, a.userID, a.key, a.generation, a.at)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM watchlist_title_alerts WHERE user_id=? AND item_key=? AND generation=? AND at=?`, a.userID, a.key, a.generation, a.at)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return tx.Commit()
}

// retryAlerts shares the existing retry allowance between title and episode
// transitions. Each retry takes a conditional lease before enqueueing.
func (s *Service) retryAlerts(ctx context.Context) error {
	if s.o.Notifier == nil {
		return nil
	}
	now := s.o.Now().Unix()
	cutoff := now - int64(alertLease/time.Second)
	rows, err := s.db.QueryContext(ctx, `
		SELECT episode_key AS item_key,0 AS user_id,'' AS generation,label,at FROM watchlist_episodes_alerts
		WHERE sent=0 AND attempts<? AND at<=?
		UNION ALL
		SELECT item_key,user_id,generation,label,at FROM watchlist_title_alerts WHERE at<=?
		ORDER BY at,item_key,user_id LIMIT ?`, alertAttempts, cutoff, cutoff, availabilityPassBudget)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending []availabilityAlert
	for rows.Next() {
		var a availabilityAlert
		if err := rows.Scan(&a.key, &a.userID, &a.generation, &a.label, &a.at); err != nil {
			return err
		}
		pending = append(pending, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, a := range pending {
		if err := s.retryAlert(ctx, a, now); err != nil {
			errs = append(errs, fmt.Errorf("availability alert for %s: %w", a.key, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) retryAlert(ctx context.Context, a availabilityAlert, now int64) error {
	var res sql.Result
	var err error
	if a.generation == "" {
		res, err = s.db.ExecContext(ctx, `UPDATE watchlist_episodes_alerts SET at=?,attempts=attempts+1 WHERE episode_key=? AND sent=0 AND at=?`, now, a.key, a.at)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE watchlist_title_alerts SET at=? WHERE user_id=? AND item_key=? AND generation=? AND at=?`,
			now, a.userID, a.key, a.generation, a.at)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	a.at = now
	return s.sendAlert(ctx, a)
}
