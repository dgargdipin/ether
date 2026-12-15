package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const deliveryBudgetWindow = time.Minute

func init() {
	store.Register("notify_delivery_claim", 1, `
ALTER TABLE notify_queue ADD COLUMN attempt_id INTEGER NOT NULL DEFAULT 0;
CREATE INDEX notify_queue_channel_attempted ON notify_queue(channel, attempted);
`)
	store.RegisterAfter("notify_delivery_claim", "notify")
}

// reserveDelivery holds the channel lock until the caller records its attempt
// and commits. A nil transaction with no error means the budget is exhausted.
func (s *Service) reserveDelivery(ctx context.Context, c Channel) (*sql.Tx, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "notify-delivery:"+c.ID); err != nil {
		tx.Rollback()
		return nil, 0, err
	}
	now := s.opts.Now()
	// Older rows and single-row direct deliveries use their own row ID.
	var recent int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT COALESCE(NULLIF(attempt_id,0),id)) FROM notify_queue WHERE channel=? AND attempted>?`, c.ID, now.Add(-deliveryBudgetWindow).Unix()).Scan(&recent)
	if err != nil || recent >= c.PerMinute {
		tx.Rollback()
		return nil, 0, err
	}
	return tx, now.Unix(), nil
}

func (s *Service) recordDelivery(ctx context.Context, c Channel, e Event) (int64, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return 0, err
	}
	var id int64
	tx, now, err := s.reserveDelivery(ctx, c)
	if tx == nil {
		return 0, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `INSERT INTO notify_queue(channel,event,created,due,status,attempted,claimed_by,claimed_at) VALUES(?,?,?,?,'sending',?,?,?) RETURNING id`, c.ID, string(raw), now, now, now, s.opts.NodeID, now).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (s *Service) claimDelivery(ctx context.Context, c Channel) (deliveryPayload, error) {
	tx, now, err := s.reserveDelivery(ctx, c)
	if tx == nil {
		return deliveryPayload{}, err
	}
	defer tx.Rollback()
	var immediate bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notify_queue WHERE channel=? AND status='pending' AND immediate=1 AND due<=?)`, c.ID, now).Scan(&immediate); err != nil {
		return deliveryPayload{}, err
	}
	limit := 1
	if c.DigestMinutes > 0 && !immediate {
		limit = 100
	}
	query := `SELECT id,event FROM notify_queue WHERE channel=? AND status='pending' AND due<=? ORDER BY id LIMIT ?`
	args := []any{c.ID, now, limit}
	if immediate {
		query = `SELECT id,event FROM notify_queue WHERE channel=? AND status='pending' AND immediate=1 AND due<=? ORDER BY id LIMIT ?`
	} else if c.DigestMinutes > 0 {
		// A digest window opens with its first event: once that event
		// is due, everything queued behind it goes in the same message.
		// Selecting only due rows would send each event on its own as
		// it individually came due, so nothing was ever batched.
		var due bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notify_queue WHERE channel=? AND status='pending' AND immediate=0 AND due<=?)`, c.ID, now).Scan(&due); err != nil {
			return deliveryPayload{}, err
		}
		if !due {
			return deliveryPayload{}, nil
		}
		query = `SELECT id,event FROM notify_queue WHERE channel=? AND status='pending' AND immediate=0 ORDER BY id LIMIT ?`
		args = []any{c.ID, limit}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return deliveryPayload{}, err
	}
	candidates := []int64{}
	pending := []Event{}
	var malformed []int64
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return deliveryPayload{}, err
		}
		var e Event
		if json.Unmarshal([]byte(raw), &e) == nil {
			candidates = append(candidates, id)
			pending = append(pending, e)
		} else {
			malformed = append(malformed, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return deliveryPayload{}, err
	}
	for _, id := range malformed {
		if _, err := tx.ExecContext(ctx, `UPDATE notify_queue SET status='failed',error='Invalid notification data' WHERE id=? AND status='pending'`, id); err != nil {
			return deliveryPayload{}, err
		}
	}

	kind, _ := s.kinds.Get(c.Kind)
	event, count := renderDelivery(kind, pending)
	members := candidates[:count]
	for _, id := range members {
		res, err := tx.ExecContext(ctx, `UPDATE notify_queue SET status='sending',attempted=?,claimed_by=?,claimed_at=?,attempt_id=? WHERE id=? AND status='pending'`,
			now, s.opts.NodeID, now, members[0], id)
		if err != nil {
			return deliveryPayload{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deliveryPayload{}, err
		}
		if n != 1 {
			return deliveryPayload{}, errors.New("notification queue changed during claim")
		}
	}
	if err := tx.Commit(); err != nil {
		return deliveryPayload{}, err
	}
	return deliveryPayload{event: event, ids: members}, nil
}
