package safety

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type downloadReceiptReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func offlineDownloadReceipt(ctx context.Context, db downloadReceiptReader, user int64, receipt string) (core.OfflineDownloadBinding, error) {
	var b core.OfflineDownloadBinding
	err := db.QueryRowContext(ctx, `SELECT release_id, version_id, etag, day, previous_release, handle_issued FROM safety_offline_download_grants WHERE user_id=? AND receipt=?`, user, receipt).Scan(&b.Release, &b.VersionID, &b.ETag, &b.Day, &b.PreviousRelease, &b.HandleIssued)
	if err == sql.ErrNoRows {
		err = nil
	}
	return b, err
}

func (s *Service) OfflineDownloadReceipt(ctx context.Context, u *core.User, receipt string) (core.OfflineDownloadBinding, error) {
	return offlineDownloadReceipt(ctx, s.db, u.ID, receipt)
}

const raiseOfflineUsage = `INSERT INTO safety_download_usage(user_id,day,item_key,bytes,offline_bytes) VALUES(?,?,?,?,?)
	ON CONFLICT(user_id,day,item_key) DO UPDATE SET offline_bytes=CASE
		WHEN safety_download_usage.offline_bytes>excluded.offline_bytes THEN safety_download_usage.offline_bytes ELSE excluded.offline_bytes END,
		bytes=CASE WHEN safety_download_usage.bytes>excluded.bytes THEN safety_download_usage.bytes ELSE excluded.bytes END`

func (s *Service) AdmitOfflineDownload(ctx context.Context, u *core.User, key core.RatingKey, receipt string, binding core.OfflineDownloadBinding, expectedETag string, bytes int64) (core.DownloadLimitDecision, error) {
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	tx, err := s.beginDownload(ctx, u.ID)
	if err != nil {
		return core.DownloadLimitDecision{}, err
	}
	defer tx.Rollback()

	old, err := offlineDownloadReceipt(ctx, tx, u.ID, receipt)
	if err != nil {
		return core.DownloadLimitDecision{}, err
	}
	now := s.nowTime()
	if old.ETag != "" {
		// A replay, or a competing retry that opened the replacement which
		// already won, matches whatever history the receipt has. A replay
		// before the rebind that answers with the release's own handle
		// records it.
		issued := binding.HandleIssued && !old.HandleIssued && old.PreviousRelease == ""
		binding.Day, binding.PreviousRelease, binding.HandleIssued = old.Day, old.PreviousRelease, old.HandleIssued
		if old == binding {
			if issued {
				if _, err := tx.ExecContext(ctx, `UPDATE safety_offline_download_grants SET handle_issued=1 WHERE user_id=? AND receipt=? AND etag=? AND previous_release=''`, u.ID, receipt, old.ETag); err != nil {
					return core.DownloadLimitDecision{}, err
				}
				if err := tx.Commit(); err != nil {
					return core.DownloadLimitDecision{}, err
				}
			}
			return core.DownloadLimitDecision{Allowed: true}, nil
		}
		if expectedETag == "" || old.ETag != expectedETag || old.VersionID != "" || binding.VersionID != "" || old.Day == "" || old.PreviousRelease != "" {
			return core.DownloadLimitDecision{}, core.ErrSourceChanged
		}
		return s.rebindOfflineDownload(ctx, tx, u, key, receipt, old, binding, bytes, now)
	}
	if expectedETag != "" {
		return core.DownloadLimitDecision{}, core.ErrSourceChanged
	}
	day, _, _, _ := downloadPeriod("", now)
	if !u.IsOwner {
		decision, err := s.admitDownload(ctx, tx, u, key, bytes, true, now)
		if err != nil || !decision.Allowed {
			return decision, err
		}
		if _, err := tx.ExecContext(ctx, raiseOfflineUsage, u.ID, day, int64(key), bytes, bytes); err != nil {
			return core.DownloadLimitDecision{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO safety_offline_download_grants(user_id,receipt,release_id,version_id,etag,day,handle_issued) VALUES(?,?,?,?,?,?,?)`,
		u.ID, receipt, binding.Release, binding.VersionID, binding.ETag, day, store.BoolInt(binding.HandleIssued)); err != nil {
		return core.DownloadLimitDecision{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.DownloadLimitDecision{}, err
	}
	return core.DownloadLimitDecision{Allowed: true}, nil
}

// rebindOfflineDownload moves an unpinned receipt to a replacement file, once:
// the receipt records the release it replaced and keeps whether it issued
// that release's handle. The title stays charged once on the usage row of the
// receipt's admission day, and a smaller file refunds nothing. Growth within
// that day's GB period is checked against the period and raises the row.
// Growth on a receipt from an earlier period is admitted like a new download
// in the current one (the client fetches the replacement from byte 0 now) and
// the receipt moves to today's row. A refusal leaves the receipt and usage unchanged.
func (s *Service) rebindOfflineDownload(ctx context.Context, tx *sql.Tx, u *core.User, key core.RatingKey, receipt string, old, binding core.OfflineDownloadBinding, bytes int64, now time.Time) (core.DownloadLimitDecision, error) {
	day := old.Day
	if !u.IsOwner {
		var rowBytes int64
		err := tx.QueryRowContext(ctx, `SELECT bytes FROM safety_download_usage WHERE user_id=? AND day=? AND item_key=?`, u.ID, old.Day, int64(key)).Scan(&rowBytes)
		if err != nil && err != sql.ErrNoRows {
			return core.DownloadLimitDecision{}, err
		}
		if allowance := s.DownloadAllowance(u); bytes > rowBytes && allowance.LimitUnit == "gb" {
			today, from, to, resetAt := downloadPeriod(allowance.LimitPeriod, now)
			if old.Day < from || old.Day >= to {
				decision, err := s.admitDownload(ctx, tx, u, key, bytes, true, now)
				if err != nil || !decision.Allowed {
					return decision, err
				}
				day = today
			} else {
				var usedBytes int64
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM safety_download_usage WHERE user_id=? AND day>=? AND day<?`, u.ID, from, to).Scan(&usedBytes); err != nil {
					return core.DownloadLimitDecision{}, err
				}
				if limitBytes := int64(allowance.LimitAmount) << 30; usedBytes >= limitBytes || bytes-rowBytes > limitBytes-usedBytes {
					return core.DownloadLimitDecision{Unit: allowance.LimitUnit, Period: allowance.LimitPeriod, ResetAt: resetAt}, nil
				}
			}
		}
		if _, err := tx.ExecContext(ctx, raiseOfflineUsage, u.ID, day, int64(key), bytes, bytes); err != nil {
			return core.DownloadLimitDecision{}, err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE safety_offline_download_grants SET release_id=?, etag=?, day=?, previous_release=? WHERE user_id=? AND receipt=? AND etag=? AND previous_release=''`,
		binding.Release, binding.ETag, day, old.Release, u.ID, receipt, old.ETag)
	if err != nil {
		return core.DownloadLimitDecision{}, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return core.DownloadLimitDecision{}, err
	}
	if updated != 1 {
		return core.DownloadLimitDecision{}, core.ErrSourceChanged
	}
	if err := tx.Commit(); err != nil {
		return core.DownloadLimitDecision{}, err
	}
	return core.DownloadLimitDecision{Allowed: true}, nil
}

func (s *Service) RemainingDailyDownloads(ctx context.Context, u *core.User) (int, int, bool) {
	allowance := s.DownloadAllowance(u)
	if u == nil || s.db == nil || allowance.LimitPeriod != "day" || allowance.LimitUnit != "titles" {
		return 0, 0, false
	}
	day, _, _, _ := downloadPeriod("day", s.nowTime())
	var used int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM safety_download_usage WHERE user_id=? AND day=?`, u.ID, day).Scan(&used)
	return allowance.LimitAmount, max(0, allowance.LimitAmount-used), err == nil
}
