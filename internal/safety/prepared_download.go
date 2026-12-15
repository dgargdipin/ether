package safety

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("safety", 8, `
		CREATE TABLE safety_prepared_download_reservations (
			id TEXT PRIMARY KEY, user_id BIGINT NOT NULL, day TEXT NOT NULL,
			item_key BIGINT NOT NULL, bytes BIGINT NOT NULL
		);
		CREATE INDEX safety_prepared_download_viewer ON safety_prepared_download_reservations(user_id,day,item_key);
	`)
	store.RegisterViewerTable("safety", "safety_prepared_download_reservations", "user_id", store.ViewerMergeDrop)
}

const downloadUsageWithReservations = `
	SELECT day,item_key,MAX(bytes) AS bytes FROM (
		SELECT day,item_key,bytes FROM safety_download_usage WHERE user_id=? AND day>=? AND day<?
		UNION ALL
		SELECT day,item_key,bytes FROM safety_download_bookings WHERE user_id=? AND day>=? AND day<?
		UNION ALL
		SELECT day,item_key,bytes FROM safety_prepared_download_reservations WHERE user_id=? AND day>=? AND day<? AND id<>?
	) AS usage_rows GROUP BY day,item_key`

// ReservePreparedDownload evaluates a job's reservation in the same database
// transaction as queue admission or publication. Existing download surfaces
// count the reservation against the same viewer allowance.
func (s *Service) ReservePreparedDownload(ctx context.Context, tx *sql.Tx, u *core.User, key core.RatingKey, id string, bytes int64, finish bool) (core.DownloadLimitDecision, error) {
	allowed := core.DownloadLimitDecision{Allowed: true}
	if u.IsOwner {
		return allowed, nil
	}
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("download-usage/%d", u.ID)); err != nil {
		return core.DownloadLimitDecision{}, err
	}
	allowance := s.DownloadAllowance(u)
	day, from, until, reset := downloadPeriod(allowance.LimitPeriod, s.nowTime())
	if finish {
		var original string
		if err := tx.QueryRowContext(ctx, "SELECT day FROM safety_prepared_download_reservations WHERE id=? AND user_id=?", id, u.ID).Scan(&original); err != nil {
			return core.DownloadLimitDecision{}, err
		}
		if original >= from && original < until {
			day = original
		}
	}
	titles, total, counted, previous, err := downloadQuotaUsage(ctx, tx, u.ID, from, until, day, key, id)
	if err != nil {
		return core.DownloadLimitDecision{}, err
	}
	limitBytes := int64(allowance.LimitAmount) << 30
	if allowance.LimitUnit == "titles" && !counted && titles >= int64(allowance.LimitAmount) ||
		allowance.LimitUnit == "gb" && (total > limitBytes || max(0, bytes-previous) > limitBytes-total) {
		return core.DownloadLimitDecision{Unit: allowance.LimitUnit, Period: allowance.LimitPeriod, ResetAt: reset}, nil
	}
	if finish {
		_, err = tx.ExecContext(ctx, raiseOfflineUsage, u.ID, day, int64(key), bytes, bytes)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO safety_prepared_download_reservations (id,user_id,day,item_key,bytes) VALUES (?,?,?,?,?)`,
			id, u.ID, day, int64(key), bytes)
	}
	return allowed, err
}

func downloadQuotaUsage(ctx context.Context, tx *sql.Tx, viewer int64, from, until, day string, key core.RatingKey, except string) (titles, total int64, counted bool, previous int64, err error) {
	var matches int64
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes),0),
		COALESCE(MAX(CASE WHEN day=? AND item_key=? THEN 1 ELSE 0 END),0),
		COALESCE(MAX(CASE WHEN day=? AND item_key=? THEN bytes ELSE 0 END),0)
		FROM (`+downloadUsageWithReservations+`) AS viewer_usage`,
		day, int64(key), day, int64(key), viewer, from, until, viewer, from, until, viewer, from, until, except).
		Scan(&titles, &total, &matches, &previous)
	return titles, total, matches != 0, previous, err
}
