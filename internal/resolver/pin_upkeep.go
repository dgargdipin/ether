package resolver

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// Preferred pins upkeep (config.Availability.PinUpkeep) stores, per torrent
// info hash, what the last completed daily pass found on the debrid
// accounts (internal/app pin upkeep). It is shown on the Pinned page and
// nothing else reads it: Resolve, failure memory, the blocklist, a pin's
// last status and pin events are untouched by it.

func init() {
	store.Register("resolver", 13, `
CREATE TABLE resolver_pin_upkeep (
  info_hash TEXT PRIMARY KEY,
  status TEXT NOT NULL,
  checked_at INTEGER NOT NULL
);`)
	// attempted_at is unix nanoseconds. It starts from the last pass an
	// earlier build completed, rounded up to the next second.
	store.Register("resolver", 14, `
CREATE TABLE resolver_pin_upkeep_attempt (
  id INTEGER PRIMARY KEY,
  attempted_at INTEGER NOT NULL
);
INSERT INTO resolver_pin_upkeep_attempt(id, attempted_at)
SELECT 1, (MAX(checked_at) + 1) * 1000000000 FROM resolver_pin_upkeep HAVING MAX(checked_at) IS NOT NULL;`)
}

// PinUpkeep is what the last upkeep pass found for a preferred pin's torrent.
type PinUpkeep string

const (
	UpkeepReady   PinUpkeep = "ready"   // a debrid account holds it ready
	UpkeepMissing PinUpkeep = "missing" // every account was read in full and none holds it
	UpkeepUnknown PinUpkeep = "unknown" // the accounts could not say
)

// UpkeepHash is the lower-case hex info hash the upkeep pass checks for p,
// from the stored hash (hex or base32) or else the pin's magnet, or "" when
// it does not check p: only preferred pins of torrents with a readable hash
// are checked.
func UpkeepHash(p Pin) string {
	if !p.Fallback || p.Release.Protocol != core.ProtocolTorrent {
		return ""
	}
	if h := newznab.NormalizeInfoHash(p.Release.InfoHash); h != "" {
		return h
	}
	return newznab.InfoHashFromMagnet(p.Release.MagnetURL)
}

// LastPinUpkeep is when the last completed upkeep pass was saved; zero when
// none was.
func (s *Service) LastPinUpkeep(ctx context.Context) (time.Time, error) {
	var at sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(checked_at) FROM resolver_pin_upkeep`).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.Unix(at.Int64, 0), nil
}

// PinUpkeepAttempted is when the last upkeep pass started on any node, the
// shared record ClaimPinUpkeep keeps; zero when none has. The next pass is
// due a day later.
func (s *Service) PinUpkeepAttempted(ctx context.Context) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT attempted_at FROM resolver_pin_upkeep_attempt WHERE id=1`).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, at), nil
}

// ClaimPinUpkeep records an upkeep pass started at at, unless one started
// less than every before, and reports whether it did. The record is in the
// shared database, in nanoseconds, and one statement decides, so a pass
// that was stopped, failed to save or lost its leader still holds back
// every node for the whole day.
func (s *Service) ClaimPinUpkeep(ctx context.Context, at time.Time, every time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO resolver_pin_upkeep_attempt(id, attempted_at) VALUES (1, ?)
ON CONFLICT(id) DO UPDATE SET attempted_at=excluded.attempted_at WHERE resolver_pin_upkeep_attempt.attempted_at<=?`,
		at.UnixNano(), at.Add(-every).UnixNano())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SavePinUpkeep replaces the stored results with those of one completed
// pass, all at once. valid runs inside the transaction just before it
// commits; its error discards the pass.
func (s *Service) SavePinUpkeep(ctx context.Context, at time.Time, held map[string]PinUpkeep, valid func() error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_pin_upkeep`); err != nil {
		return err
	}
	for hash, status := range held {
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_pin_upkeep(info_hash, status, checked_at) VALUES (?,?,?)`,
			hash, string(status), at.Unix()); err != nil {
			return err
		}
	}
	if valid != nil {
		if err := valid(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// pinUpkeepRow is one stored upkeep result.
type pinUpkeepRow struct {
	status    PinUpkeep
	checkedAt time.Time
}

// pinUpkeeps reads the stored upkeep results by info hash.
func (s *Service) pinUpkeeps(ctx context.Context) map[string]pinUpkeepRow {
	out := map[string]pinUpkeepRow{}
	if s.db == nil {
		return out
	}
	rows, err := s.db.QueryContext(ctx, `SELECT info_hash, status, checked_at FROM resolver_pin_upkeep`)
	if err != nil {
		s.log.Debug("resolver pin upkeep unavailable", "err", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hash, status string
		var at int64
		if rows.Scan(&hash, &status, &at) == nil {
			out[hash] = pinUpkeepRow{status: PinUpkeep(status), checkedAt: time.Unix(at, 0)}
		}
	}
	return out
}

// pinView is a pin as the Pinned page lists it. While upkeep is on, Upkeep
// marks a pin the daily pass checks, with what the last pass found.
type pinView struct {
	Pin
	Upkeep          bool      `json:"upkeep,omitempty"`
	UpkeepStatus    PinUpkeep `json:"upkeepStatus,omitempty"`
	UpkeepCheckedAt time.Time `json:"upkeepCheckedAt,omitzero"`
}

// pinViews lists pins for the Pinned page, and whether upkeep is on.
func (s *Service) pinViews(ctx context.Context) ([]pinView, bool) {
	pins := s.Pins()
	on := s.pinUpkeepOn()
	var held map[string]pinUpkeepRow
	if on {
		held = s.pinUpkeeps(ctx)
	}
	out := make([]pinView, len(pins))
	for i, p := range pins {
		out[i].Pin = p
		out[i].Upkeep = on && UpkeepHash(p) != ""
		if row, ok := held[UpkeepHash(p)]; ok {
			out[i].UpkeepStatus, out[i].UpkeepCheckedAt = row.status, row.checkedAt
		}
	}
	return out, on
}

// pinUpkeepOn reports the upkeep switch.
func (s *Service) pinUpkeepOn() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.pinUpkeep
}
