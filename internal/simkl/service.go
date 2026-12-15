package simkl

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/state"
)

// Service is supplied explicit state and credential dependencies. Sync
// uses a lease and a deadline shorter than the lease; it never advances the
// snapshot after a partial pull.
type Service struct {
	Auth           AuthClient
	Tokens         TokenStore
	State          *state.State
	OnTokenExpired func(userID int64, reason string)
}
type SyncResult struct {
	Imported int `json:"imported"`
	Skipped  int `json:"skipped"`
}

func (s Service) Sync(ctx context.Context, user int64) (SyncResult, error) {
	return s.sync(ctx, user, false)
}

func (s Service) sync(ctx context.Context, user int64, automatic bool) (SyncResult, error) {
	if s.State == nil {
		return SyncResult{}, errors.New("simkl: state unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	lease, err := s.Tokens.AcquireLease(ctx, user, time.Now())
	if err != nil {
		return SyncResult{}, err
	}
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer releaseCancel()
		_ = s.Tokens.ReleaseLease(releaseCtx, user, lease)
	}()
	grant, err := s.Tokens.Load(ctx, user)
	if err != nil {
		return SyncResult{}, err
	}
	if grant.ClientID != s.Auth.ClientID {
		return SyncResult{}, errors.New("simkl: app credentials changed; reconnect required")
	}
	// Reserve the next attempt before any network calls. A failed or
	// interrupted import gives the service additional time to recover.
	now := time.Now()
	dueOnly := 0
	if automatic {
		dueOnly = 1
	}
	res, err := s.Tokens.DB.ExecContext(ctx, `UPDATE simkl_tokens SET next_import=? WHERE user_id=? AND lease_id=? AND lease_until>? AND (?=0 OR next_import<=?)`, now.Add(2*importInterval).UnixMilli(), user, lease, now.UnixMilli(), dueOnly, now.UnixMilli())
	if err != nil {
		return SyncResult{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return SyncResult{}, err
	}
	if n != 1 {
		return SyncResult{}, ErrBusy
	}
	if time.Until(grant.ExpiresAt) < 24*time.Hour {
		grant, err = s.Tokens.Refresh(ctx, user, lease, s.Auth)
		if err != nil {
			return SyncResult{}, s.syncFailure(ctx, user, lease, err)
		}
	}
	var sealed, snapshot string
	if err = s.Tokens.DB.QueryRowContext(ctx, `SELECT access_token,snapshot FROM simkl_tokens WHERE user_id=? AND lease_id=? AND lease_until>?`, user, lease, time.Now().UnixMilli()).Scan(&sealed, &snapshot); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SyncResult{}, ErrBusy
		}
		return SyncResult{}, err
	}
	records, next, skipped, err := s.Auth.PullHistory(ctx, user, grant.Access, snapshot)
	if err != nil {
		// A rejected access token may have expired early. Check whether
		// the grant can refresh before showing the reconnect warning.
		var upstream *HTTPError
		if errors.As(err, &upstream) && upstream.Status == http.StatusUnauthorized {
			if _, refreshErr := s.Tokens.Refresh(ctx, user, lease, s.Auth); refreshErr != nil {
				return SyncResult{}, s.syncFailure(ctx, user, lease, refreshErr)
			}
			return SyncResult{}, err
		}
		return SyncResult{}, s.syncFailure(ctx, user, lease, err)
	}
	imported := 0
	if snapshot != next {
		imported, err = commitLeasedHistory(ctx, s.State, user, sealed, snapshot, next, lease, records)
		if err != nil {
			return SyncResult{}, err
		}
	}
	_, err = s.Tokens.DB.ExecContext(ctx, `UPDATE simkl_tokens SET next_import=? WHERE user_id=? AND lease_id=? AND lease_until>?`, now.Add(importInterval).UnixMilli(), user, lease, time.Now().UnixMilli())
	return SyncResult{Imported: imported, Skipped: skipped}, err
}
func commitLeasedHistory(ctx context.Context, st *state.State, user int64, sealed, previous, next, lease string, records []state.ImportRecord) (int, error) {
	if user <= 0 || sealed == "" || next == "" || lease == "" {
		return 0, errors.New("simkl: invalid import commit")
	}
	for _, r := range records {
		if r.UserID != user {
			return 0, errors.New("simkl: import viewer mismatch")
		}
	}
	return st.ImportTransactionWithCount(ctx, func(tx *sql.Tx) (state.ImportBatch, error) {
		res, err := tx.ExecContext(ctx, `UPDATE simkl_tokens SET snapshot=? WHERE user_id=? AND access_token=? AND snapshot=? AND lease_id=? AND lease_until>?`, next, user, sealed, previous, lease, time.Now().UnixMilli())
		if err != nil {
			return state.ImportBatch{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return state.ImportBatch{}, err
		}
		if n != 1 {
			return state.ImportBatch{}, ErrBusy
		}
		// PushHistory sends whole seconds. A local completion in the
		// same second already represents this watch, even if the local
		// timestamp has finer precision. Do not advance the cursor on
		// export, since that would also skip concurrent remote watches.
		fresh := make([]state.ImportRecord, 0, len(records))
		for _, record := range records {
			epoch := record.ViewedAt.UnixNano()
			offset := int64(record.ViewedAt.Nanosecond())
			remaining := int64(time.Second) - 1 - offset
			// At the limits of Unix nanoseconds, only part of the second fits.
			first := max(epoch, math.MinInt64+offset) - offset
			last := min(epoch, math.MaxInt64-remaining) + remaining
			var echo int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM state_history WHERE user_id=? AND rating_key=? AND viewed_at BETWEEN ? AND ? AND completed=1 AND imported=0 LIMIT 1`, user, record.Key, first, last).Scan(&echo)
			if errors.Is(err, sql.ErrNoRows) {
				fresh = append(fresh, record)
			} else if err != nil {
				return state.ImportBatch{}, err
			}
		}
		return state.ImportBatch{Records: fresh}, nil
	})
}

func (s Service) syncFailure(ctx context.Context, user int64, lease string, err error) error {
	now := time.Now()
	delay := time.Minute
	expire := false
	var api *APIError
	if errors.As(err, &api) && api.Code == "invalid_grant" {
		res, e := s.Tokens.DB.ExecContext(ctx, `UPDATE simkl_tokens SET last_warning='auth_revoked',backoff_until=0 WHERE user_id=? AND lease_id=? AND lease_until>?`, user, lease, now.UnixMilli())
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n == 1 && s.OnTokenExpired != nil {
			s.OnTokenExpired(user, api.Error())
		}
		return err
	}
	if errors.As(err, &api) && (api.Status == 429 || api.Status >= 500) {
		if d, ok := retryafter.Parse(api.RetryAfter, now, 0); ok && d >= time.Second {
			delay = d
		}
	}
	var h *HTTPError
	if errors.As(err, &h) {
		expire = h.Status == 401
		if h.Status == 429 || h.Status >= 500 {
			if d, ok := retryafter.Parse(h.RetryAfter, now, 0); ok && d >= time.Second {
				delay = d
			}
		}
	}
	query := `UPDATE simkl_tokens SET backoff_until=? WHERE user_id=? AND lease_id=? AND lease_until>?`
	if expire {
		query = `UPDATE simkl_tokens SET backoff_until=?,expires_at=0 WHERE user_id=? AND lease_id=? AND lease_until>?`
	}
	if _, e := s.Tokens.DB.ExecContext(ctx, query, now.Add(delay).UnixMilli(), user, lease, now.UnixMilli()); e != nil {
		return e
	}
	return err
}
