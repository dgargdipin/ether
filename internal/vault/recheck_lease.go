package vault

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// RecheckLease is the deployment's one recheck walk, held in one database
// row against the database clock, so node clocks never matter. A node holds
// it until a time it renews at every step, each a single conditional
// update; no connection or lock is held between steps, and a node that
// finds its hold gone stops at once.
type RecheckLease interface {
	// ClaimRecheck takes or renews the walk for node until hold from now,
	// unless another node's hold has not expired (owned false). With pace
	// above zero it also reports how long until pace has passed since the
	// deployment's last check began (wait).
	ClaimRecheck(ctx context.Context, node string, hold, pace time.Duration) (owned bool, wait time.Duration, err error)
	// StampRecheck records that a check begins now, if node still holds the
	// walk, and renews the hold. false: the walk is no longer node's.
	StampRecheck(ctx context.Context, node string, hold time.Duration) (bool, error)
	// ReleaseRecheck gives the walk back; the last check's time stays.
	ReleaseRecheck(ctx context.Context, node string) error
}

// leaseNowSQL is the lease's clock: the database's, or a test's.
func (v *library) leaseNowSQL() string {
	if v.leaseNow != nil {
		return strconv.FormatInt(v.leaseNow(), 10)
	}
	return "(" + store.ClockMillisSQL(store.DialectOf(v.DB)) + ")"
}

const (
	claimRecheckSQL = `UPDATE vault_recheck_lease SET node_id=?, expires_at=NOW+?
	WHERE id=1 AND (node_id=? OR node_id='' OR expires_at<=NOW) RETURNING last_check, NOW`
	stampRecheckSQL = `UPDATE vault_recheck_lease SET expires_at=NOW+?, last_check=NOW
	WHERE id=1 AND node_id=? AND expires_at>NOW RETURNING 1`
)

func (v *library) ClaimRecheck(ctx context.Context, node string, hold, pace time.Duration) (bool, time.Duration, error) {
	var last, now int64
	err := v.DB.QueryRowContext(ctx, strings.ReplaceAll(claimRecheckSQL, "NOW", v.leaseNowSQL()),
		node, hold.Milliseconds(), node).Scan(&last, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	var wait time.Duration
	if pace > 0 && last > 0 {
		if due := last + pace.Milliseconds(); due > now {
			wait = time.Duration(due-now) * time.Millisecond
		}
	}
	return true, wait, nil
}

func (v *library) StampRecheck(ctx context.Context, node string, hold time.Duration) (bool, error) {
	var one int
	err := v.DB.QueryRowContext(ctx, strings.ReplaceAll(stampRecheckSQL, "NOW", v.leaseNowSQL()),
		hold.Milliseconds(), node).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (v *library) ReleaseRecheck(ctx context.Context, node string) error {
	_, err := v.DB.ExecContext(ctx, `UPDATE vault_recheck_lease SET node_id='', expires_at=0 WHERE id=1 AND node_id=?`, node)
	return err
}
