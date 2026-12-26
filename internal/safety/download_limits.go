package safety

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("safety", 3, `CREATE TABLE safety_download_usage(user_id INTEGER NOT NULL, day TEXT NOT NULL, item_key INTEGER NOT NULL, bytes INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(user_id, day, item_key));`)
	store.RegisterViewerTable("safety", "safety_download_usage", "user_id", store.ViewerMergeDrop)
	store.Register("safety", 4, `
		ALTER TABLE safety_download_usage ADD COLUMN offline_bytes BIGINT NOT NULL DEFAULT 0;
		CREATE INDEX safety_download_usage_item ON safety_download_usage(user_id, item_key, day);
		CREATE TABLE safety_offline_download_grants (
			user_id BIGINT NOT NULL, receipt TEXT NOT NULL, release_id TEXT NOT NULL,
			version_id TEXT NOT NULL, etag TEXT NOT NULL, PRIMARY KEY(user_id, receipt)
		);
	`)
	store.RegisterViewerTable("safety", "safety_offline_download_grants", "user_id", store.ViewerMergeDrop)
	// The UTC day of the usage row a grant was charged on, so a rebind
	// reconciles that row. Empty on grants admitted before this column.
	store.Register("safety", 5, `ALTER TABLE safety_offline_download_grants ADD COLUMN day TEXT NOT NULL DEFAULT '';`)
	// The release a grant's one rebind replaced. Empty until it rebinds,
	// and on grants stored before this column, which can still rebind once.
	// handle_issued is 1 once a grant answered with the release's own handle
	// before the rebind; 0 on grants stored before this column.
	store.Register("safety", 6, `
		ALTER TABLE safety_offline_download_grants ADD COLUMN previous_release TEXT NOT NULL DEFAULT '';
		ALTER TABLE safety_offline_download_grants ADD COLUMN handle_issued INTEGER NOT NULL DEFAULT 0;
	`)
	store.Register("safety", 7, `
        CREATE TABLE safety_download_bookings (
            user_id BIGINT NOT NULL, day TEXT NOT NULL, item_key BIGINT NOT NULL,
            attempt TEXT NOT NULL, bytes BIGINT NOT NULL,
            PRIMARY KEY(user_id, day, item_key, attempt)
        );
    `)
	store.RegisterViewerTable("safety", "safety_download_bookings", "user_id", store.ViewerMergeDrop)

}

var _ core.DownloadLimitPolicy = (*Service)(nil)

func (s *Service) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// SetDownloadDefaults installs the server-wide download limit, read on every
// decision so a saved setting applies at once.
func (s *Service) SetDownloadDefaults(fn func() core.DownloadAllowance) {
	s.mu.Lock()
	s.downloadDefaults = fn
	s.mu.Unlock()
}

// DownloadAllowance is the server default with u's overrides. The owner is
// never subject to download count/size limits or per-viewer quality caps,
// while the server-wide NoTranscode switch still applies.
func (s *Service) DownloadAllowance(u *core.User) core.DownloadAllowance {
	var out core.DownloadAllowance
	s.mu.RLock()
	fn := s.downloadDefaults
	s.mu.RUnlock()
	if fn != nil {
		out = fn()
	}
	if u == nil || u.IsOwner {
		return core.DownloadAllowance{NoTranscode: out.NoTranscode}
	}
	p := s.ForUser(u)
	switch p.DownloadLimitUnit {
	case "none":
		out.LimitUnit, out.LimitAmount, out.LimitPeriod = "", 0, ""
	case "titles", "gb":
		out.LimitUnit, out.LimitAmount, out.LimitPeriod = p.DownloadLimitUnit, p.DownloadLimitAmount, p.DownloadLimitPeriod
	}
	if out.LimitAmount <= 0 || (out.LimitUnit != "titles" && out.LimitUnit != "gb") {
		out.LimitUnit, out.LimitAmount = "", 0
	}
	if out.LimitPeriod != "month" {
		out.LimitPeriod = "day"
	}
	if p.DownloadMaxHeight > 0 && (out.MaxHeight == 0 || p.DownloadMaxHeight < out.MaxHeight) {
		out.MaxHeight = p.DownloadMaxHeight
	}
	out.NoTranscode = out.NoTranscode || p.DownloadTranscodingDisabled
	return out
}

// downloadPeriod is the half-open [from, to) range of UTC days the limit
// covers at now, as the day strings stored in safety_download_usage, plus the
// UTC instant when the period resets.
func downloadPeriod(period string, now time.Time) (day, from, to string, resetAt time.Time) {
	now = now.UTC()
	day = now.Format("2006-01-02")
	if period == "month" {
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		next := first.AddDate(0, 1, 0)
		return day, first.Format("2006-01-02"), next.Format("2006-01-02"), next
	}
	next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	return day, day, next.Format("2006-01-02"), next
}

// AdmitDownload books a single attempt. A repeated title counts once per UTC
// day. Database failures preserve the existing fail-open limit behavior.
func (s *Service) AdmitDownload(ctx context.Context, u *core.User, key core.RatingKey, estimatedBytes int64) core.DownloadLimitDecision {
	if u == nil || u.IsOwner || s.db == nil {
		return core.DownloadLimitDecision{Allowed: true}
	}
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	tx, err := s.beginDownload(ctx, u.ID)
	if err != nil {
		return core.DownloadLimitDecision{Allowed: true}
	}
	defer tx.Rollback()
	now := s.nowTime()
	day, _, _, _ := downloadPeriod("", now)
	bytes := max(0, estimatedBytes)
	if existing, err := downloadTitleUsage(ctx, tx, u.ID, day, key); err == nil {
		// A repeat is admitted using the amount already counted. Reconcile
		// the actual output if it turns out to need more.
		bytes = min(bytes, existing)
	} else if err != sql.ErrNoRows {
		return core.DownloadLimitDecision{Allowed: true}
	}
	decision, err := s.checkDownloadUsage(ctx, tx, u, key, day, bytes, now)
	if err != nil {
		return core.DownloadLimitDecision{Allowed: true}
	}
	if !decision.Allowed {
		return decision
	}
	booking := core.DownloadBooking{Day: day, ID: rand.Text()}
	// Reserve with one insert before replying so concurrent nodes count the same admission.
	if _, err := tx.ExecContext(ctx, `INSERT INTO safety_download_bookings(user_id,day,item_key,attempt,bytes) VALUES(?,?,?,?,?)`, u.ID, day, int64(key), booking.ID, bytes); err != nil || tx.Commit() != nil {
		return core.DownloadLimitDecision{Allowed: true}
	}
	decision.Booking = booking
	return decision
}

func (s *Service) beginDownload(ctx context.Context, user int64) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("download-usage/%d", user)); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func downloadTitleUsage(ctx context.Context, tx *sql.Tx, viewer int64, day string, key core.RatingKey) (int64, error) {
	var bytes int64
	err := tx.QueryRowContext(ctx, `SELECT MAX(bytes) FROM (
        SELECT bytes FROM safety_download_usage WHERE user_id=? AND day=? AND item_key=?
        UNION ALL
        SELECT bytes FROM safety_download_bookings WHERE user_id=? AND day=? AND item_key=?
        UNION ALL
        SELECT bytes FROM safety_prepared_download_reservations WHERE user_id=? AND day=? AND item_key=?
    ) AS entries HAVING COUNT(*)>0`, viewer, day, int64(key), viewer, day, int64(key), viewer, day, int64(key)).Scan(&bytes)
	return bytes, err
}

func (s *Service) checkDownloadUsage(ctx context.Context, tx *sql.Tx, u *core.User, key core.RatingKey, day string, bytes int64, now time.Time) (core.DownloadLimitDecision, error) {
	allowance := s.DownloadAllowance(u)
	_, from, to, resetAt := downloadPeriod(allowance.LimitPeriod, now)
	existing, err := downloadTitleUsage(ctx, tx, u.ID, day, key)
	counted := err == nil
	if err != nil && err != sql.ErrNoRows {
		return core.DownloadLimitDecision{}, err
	}
	decision := core.DownloadLimitDecision{Allowed: true, Reserved: !counted, Unit: allowance.LimitUnit, Period: allowance.LimitPeriod, ResetAt: resetAt}
	if allowance.LimitUnit == "" || day < from || day >= to || (counted && bytes <= existing) {
		return decision, nil
	}
	titles, usedBytes, _, _, err := downloadQuotaUsage(ctx, tx, u.ID, from, to, day, key, "")
	if err != nil {
		return core.DownloadLimitDecision{}, err
	}
	limitBytes := int64(allowance.LimitAmount) << 30
	if (allowance.LimitUnit == "titles" && !counted && titles >= int64(allowance.LimitAmount)) ||
		(allowance.LimitUnit == "gb" && (usedBytes >= limitBytes || bytes-existing > limitBytes-usedBytes)) {
		decision.Allowed, decision.Reserved = false, false
	}
	return decision, nil
}

func (s *Service) ReconcileDownloadBytes(ctx context.Context, u *core.User, key core.RatingKey, booking core.DownloadBooking, actualBytes int64) core.DownloadLimitDecision {
	allowed := core.DownloadLimitDecision{Allowed: true}
	if u == nil || s.db == nil || booking.ID == "" || actualBytes <= 0 {
		return allowed
	}
	// A caller reporting the already-reserved size cannot consume more
	// quota. Avoid taking the write lock on this common path.
	var booked int64
	err := s.db.QueryRowContext(ctx, `SELECT bytes FROM safety_download_bookings WHERE user_id=? AND day=? AND item_key=? AND attempt=?`,
		u.ID, booking.Day, int64(key), booking.ID).Scan(&booked)
	if err == nil && booked == actualBytes {
		return allowed
	}
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	tx, err := s.beginDownload(ctx, u.ID)
	if err != nil {
		return allowed
	}
	defer tx.Rollback()
	decision, err := s.checkDownloadUsage(ctx, tx, u, key, booking.Day, actualBytes, s.nowTime())
	if err != nil {
		return allowed
	}
	if !decision.Allowed {
		return decision
	}
	// Publish the revised charge with one statement before allowing delivery.
	// Otherwise another node can admit a transfer against the old estimate.
	if _, err := tx.ExecContext(ctx, `UPDATE safety_download_bookings SET bytes=? WHERE user_id=? AND day=? AND item_key=? AND attempt=? AND bytes<>?`,
		actualBytes, u.ID, booking.Day, int64(key), booking.ID, actualBytes); err == nil {
		_ = tx.Commit()
	}
	return allowed
}

const deleteDownloadBooking = `DELETE FROM safety_download_bookings WHERE user_id=? AND day=? AND item_key=? AND attempt=?`

// RecordDownloadBytes settles only the originating attempt. Previously
// completed sizes and offline grants remain charged if this copy is smaller.
func (s *Service) RecordDownloadBytes(ctx context.Context, u *core.User, key core.RatingKey, booking core.DownloadBooking, bytes int64) {
	if u == nil || s.db == nil || booking.ID == "" {
		return
	}
	viewer := u.ID
	apply := func(ctx context.Context, tx *sql.Tx) error {
		// Unknown final size retains the admitted estimate. Keep the
		// booking charged until the durable usage replaces it atomically.
		if _, err := tx.ExecContext(ctx, `INSERT INTO safety_download_usage(user_id,day,item_key,bytes)
			SELECT user_id,day,item_key,CASE WHEN ?>0 THEN ? ELSE bytes END
			FROM safety_download_bookings WHERE user_id=? AND day=? AND item_key=? AND attempt=?
			ON CONFLICT(user_id,day,item_key) DO UPDATE SET bytes=CASE
			WHEN safety_download_usage.bytes>excluded.bytes THEN safety_download_usage.bytes ELSE excluded.bytes END`,
			bytes, bytes, viewer, booking.Day, int64(key), booking.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, deleteDownloadBooking, viewer, booking.Day, int64(key), booking.ID)
		return err
	}
	if store.QueueBookkeeping(s.db, store.BookkeepingKey{Kind: "download booking", ID: fmt.Sprintf("%d/%s", viewer, booking.ID)}, store.BookkeepingWrite{
		ObservedAt: s.nowTime().UnixNano(),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("download-usage/%d", viewer)); err != nil {
				return err
			}
			return apply(ctx, tx)
		},
	}) {
		return
	}
	// A full or absent writer must not strand a billed reservation.
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	tx, err := s.beginDownload(ctx, viewer)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err := apply(ctx, tx); err == nil {
		_ = tx.Commit()
	}
}

func (s *Service) ReleaseDownloadReservation(ctx context.Context, u *core.User, key core.RatingKey, booking core.DownloadBooking) {
	if u == nil || s.db == nil || booking.ID == "" {
		return
	}
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	tx, err := s.beginDownload(ctx, u.ID)
	if err != nil {
		return
	}
	defer tx.Rollback()
	// Free the reserved quota with one delete before returning. A retry
	// can reach another node immediately and must see the freed capacity.
	if _, err := tx.ExecContext(ctx, deleteDownloadBooking, u.ID, booking.Day, int64(key), booking.ID); err == nil {
		_ = tx.Commit()
	}
}
