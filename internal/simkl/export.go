package simkl

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// FlushOne delivers at most one queued event under the per-viewer lease. The
// caller runs it only on the cluster leader. Simkl's default history write is
// idempotent for already-watched items, including retries after an uncertain
// response; rewatch creation is deliberately not enabled.
func (s Service) FlushOne(ctx context.Context, user int64) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	lease, err := s.Tokens.AcquireLease(ctx, user, time.Now())
	if err != nil {
		return err
	}
	defer func() {
		c, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_ = s.Tokens.ReleaseLease(c, user, lease)
	}()
	var key, at, next, globalNext int64
	now := time.Now().UnixMilli()
	err = s.Tokens.DB.QueryRowContext(ctx, `SELECT o.rating_key,o.watched_at,t.next_post,p.next_post
		FROM simkl_outbox o JOIN simkl_tokens t ON t.user_id=o.user_id
		CROSS JOIN simkl_post_pacing p
		WHERE o.user_id=? AND t.lease_id=? AND o.retry_at<=? AND p.id=1
		ORDER BY o.watched_at,o.rating_key LIMIT 1`, user, lease, now).Scan(&key, &at, &next, &globalNext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if now < max(next, globalNext) {
		return ErrBusy
	}
	res, err := s.Tokens.DB.ExecContext(ctx, `UPDATE simkl_outbox SET delivery_claim=?
		WHERE user_id=? AND rating_key=? AND watched_at=? AND retry_at<=?
		AND EXISTS(SELECT 1 FROM simkl_tokens WHERE user_id=? AND lease_id=? AND lease_until>?)`,
		lease, user, key, at, now, user, lease, now)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	grant, err := s.Tokens.Load(ctx, user)
	if err != nil {
		return err
	}
	if grant.ClientID != s.Auth.ClientID {
		return s.syncFailure(ctx, user, lease, errors.New("simkl: app credentials changed; reconnect required"))
	}
	if time.Until(grant.ExpiresAt) < 24*time.Hour {
		grant, err = s.Tokens.Refresh(ctx, user, lease, s.Auth)
		if err != nil {
			return s.syncFailure(ctx, user, lease, err)
		}
	}
	rating := core.RatingKey(key)
	if _, err := HistoryPayload(rating, time.Unix(at, 0)); err != nil {
		return s.classificationFailure(ctx, user, lease, key, at, err)
	}
	verified := true
	if rating.Kind() == core.KindEpisode {
		verified, err = s.Auth.cachedOrdinaryTV(ctx, rating.TMDB())
		if err != nil {
			return s.classificationFailure(ctx, user, lease, key, at, err)
		}
	}
	if !verified {
		return s.dropUnsupported(ctx, user, lease, key, at, "anime_mapping")
	}
	// Persist pacing before the POST so a crash cannot cause another node to
	// immediately repeat it and trigger Simkl's POST throttling.
	tx, err := s.Tokens.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now = time.Now().UnixMilli()
	for _, reservation := range []struct {
		query string
		args  []any
	}{
		{`UPDATE simkl_post_pacing SET next_post=? WHERE id=1 AND next_post<=?`, []any{now + 1000, now}},
		{`UPDATE simkl_tokens SET next_post=? WHERE user_id=? AND lease_id=? AND lease_until>? AND next_post<=?`,
			[]any{now + 1000, user, lease, now, now}},
		{`UPDATE simkl_outbox SET delivery_claim=? WHERE user_id=? AND rating_key=? AND watched_at=? AND delivery_claim=?`,
			[]any{lease, user, key, at, lease}},
	} {
		res, err := tx.ExecContext(ctx, reservation.query, reservation.args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrBusy
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	err = s.Auth.PushHistory(ctx, grant.Access, rating, time.Unix(at, 0), verified)
	if errors.Is(err, ErrIdentityNotFound) {
		return s.dropUnsupported(ctx, user, lease, key, at, "not_found")
	}
	if err != nil {
		return s.syncFailure(ctx, user, lease, err)
	}
	_, err = s.Tokens.DB.ExecContext(ctx, `DELETE FROM simkl_outbox WHERE user_id=? AND rating_key=? AND watched_at=? AND delivery_claim=? AND EXISTS(SELECT 1 FROM simkl_tokens WHERE user_id=? AND lease_id=? AND lease_until>?)`, user, key, at, lease, user, lease, time.Now().UnixMilli())
	return err
}

// A missing or ambiguous series mapping is specific to this completion.
func (s Service) classificationFailure(ctx context.Context, user int64, lease string, key, at int64, failure error) error {
	var httpErr *HTTPError
	if errors.As(failure, &httpErr) && (httpErr.Status == http.StatusTooManyRequests || httpErr.Status >= 500) {
		return s.syncFailure(ctx, user, lease, failure)
	}
	now := time.Now()
	_, err := s.Tokens.DB.ExecContext(ctx, `UPDATE simkl_outbox SET retry_at=?
		WHERE user_id=? AND rating_key=? AND watched_at=? AND delivery_claim=?
		AND EXISTS(SELECT 1 FROM simkl_tokens WHERE user_id=? AND lease_id=? AND lease_until>?)`,
		now.Add(time.Minute).UnixMilli(), user, key, at, lease, user, lease, now.UnixMilli())
	if err != nil {
		return err
	}
	return failure
}

func (s Service) dropUnsupported(ctx context.Context, user int64, lease string, key, at int64, warning string) error {
	tx, err := s.Tokens.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE simkl_tokens SET last_warning=? WHERE user_id=? AND lease_id=? AND lease_until>?`, warning, user, lease, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrBusy
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM simkl_outbox WHERE user_id=? AND rating_key=? AND watched_at=? AND delivery_claim=?`, user, key, at, lease)
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	return tx.Commit()
}

// RunDelivery is a leader-only loop. State events are enqueued by every node,
// but a shared per-viewer lease fences concurrent manual sync and delivery.
func RunDelivery(ctx context.Context, service func() Service, enabled func() bool, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	runDelivery(ctx, service, enabled, log, ticker.C)
}

func runDelivery(ctx context.Context, service func() Service, enabled func() bool, log *slog.Logger, ticks <-chan time.Time) {
	var cursor int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		if !enabled() {
			continue
		}
		s := service()
		rows, err := s.Tokens.DB.QueryContext(ctx, `SELECT user_id FROM (SELECT DISTINCT o.user_id FROM simkl_outbox o JOIN simkl_tokens t ON t.user_id=o.user_id WHERE o.retry_at<=? AND t.backoff_until<=? AND t.last_warning<>'auth_revoked') queued ORDER BY CASE WHEN user_id > ? THEN 0 ELSE 1 END, user_id LIMIT 100`, time.Now().UnixMilli(), time.Now().UnixMilli(), cursor)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("simkl: queue scan failed", "err", err)
			}
			continue
		}
		var users []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				users = append(users, id)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			continue
		}
		// Advance the starting viewer, even if it is leased or otherwise busy.
		// Ordering wraps over the entire queue, not just the first page.
		if len(users) > 0 {
			cursor = users[0]
		}
		for _, id := range users {
			if ctx.Err() != nil {
				return
			}
			if err := s.FlushOne(ctx, id); err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
				log.Warn("simkl: delivery failed", "viewer", id, "err", err)
			}
		}
	}
}
