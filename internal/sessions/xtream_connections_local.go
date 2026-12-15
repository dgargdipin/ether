package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type xtreamLeaseKey struct {
	ref, target string
}

type xtreamLeaseWrite struct {
	xtreamLeaseKey
	viewer           int64
	peer, device     string
	created, expires int64
	drop             bool
}

func (s *lazyStreams) localXtreamLeases(ctx context.Context, viewer, now int64) (map[xtreamLeaseKey]xtreamLeaseWrite, error) {
	pending := s.broker.xtreamWrites.PendingValues()
	rows, err := s.db.QueryContext(ctx, `SELECT c.grant_reference,c.target,c.peer,c.device_id,c.created,c.expires
FROM sessions_xtream_connections c JOIN identity_grants g ON g.hash=c.grant_reference
WHERE c.viewer_id=? AND g.revoked=0 AND g.expires>?`, viewer, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	leases := make(map[xtreamLeaseKey]xtreamLeaseWrite)
	for rows.Next() {
		row := xtreamLeaseWrite{viewer: viewer}
		if err = rows.Scan(&row.ref, &row.target, &row.peer, &row.device, &row.created, &row.expires); err != nil {
			return nil, err
		}
		leases[row.xtreamLeaseKey] = row
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, row := range pending {
		if row.viewer != viewer {
			continue
		}
		if row.drop {
			delete(leases, row.xtreamLeaseKey)
			continue
		}
		// Another grant can have been revoked since its pending admission.
		var valid bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_grants WHERE hash=? AND viewer_id=? AND revoked=0 AND expires>?)`, row.ref, viewer, now).Scan(&valid); err != nil {
			return nil, err
		}
		if valid {
			leases[row.xtreamLeaseKey] = row
		}
	}
	return leases, nil
}

func (s *lazyStreams) admitLocalXtream(ctx context.Context, ref string, viewer int64, peer, target, device string, ttl time.Duration, primary bool) (string, error) {
	b := s.broker
	b.xtreamWriteMu.Lock()
	defer b.xtreamWriteMu.Unlock()
	viewerLimit, deviceLimit, err := s.xtreamLimits(ctx, s.db, ref, viewer)
	if err != nil {
		return "", err
	}
	now := b.deps.Now().UnixMilli()
	leases, err := s.localXtreamLeases(ctx, viewer, now)
	if err != nil {
		return "", err
	}
	key := xtreamLeaseKey{ref, target}
	current, exists := leases[key]
	if !primary {
		if !exists || current.peer != peer {
			return "", core.ErrStreamLimit
		}
		device = current.device
	}
	var oldest xtreamLeaseWrite
	viewerCount, deviceCount := 0, 0
	for _, row := range leases {
		if row.xtreamLeaseKey == key || row.expires <= now {
			continue
		}
		viewerCount++
		if row.ref == ref {
			deviceCount++
			if row.peer == peer && (oldest.ref == "" || row.created < oldest.created || row.created == oldest.created && row.target < oldest.target) {
				oldest = row
			}
		}
	}
	atCap := func() bool {
		return viewerLimit > 0 && viewerCount >= viewerLimit || deviceLimit > 0 && deviceCount >= deviceLimit
	}
	if b.xtreamWrites.Depth() > sessionBarrierLimit-2 {
		return "", core.ErrStreamLimit
	}
	if atCap() {
		viewerCount--
		deviceCount--
		if !primary || oldest.ref == "" || atCap() {
			return "", core.ErrStreamLimit
		}
		oldest.drop = true
		if !b.xtreamWrites.Enqueue(oldest.xtreamLeaseKey, oldest) {
			return "", core.ErrNotAvailable
		}
	} else {
		oldest.device = ""
	}
	created := now
	if exists {
		created = current.created
	}
	row := xtreamLeaseWrite{xtreamLeaseKey: key, viewer: viewer, peer: peer, device: device, created: created, expires: now + ttl.Milliseconds()}
	if !b.xtreamWrites.Enqueue(key, row) {
		return "", core.ErrNotAvailable
	}
	return oldest.device, nil
}

func (b *Broker) saveXtreamLease(ctx context.Context, key xtreamLeaseKey, row xtreamLeaseWrite) error {
	if row.drop {
		_, err := b.deps.DB.ExecContext(ctx, `DELETE FROM sessions_xtream_connections WHERE grant_reference=? AND target=?`, key.ref, key.target)
		return err
	}
	_, err := b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_xtream_connections(grant_reference,viewer_id,target,peer,expires,device_id,created)
VALUES(?,?,?,?,?,?,?) ON CONFLICT(grant_reference,target) DO UPDATE SET expires=excluded.expires,device_id=excluded.device_id,created=excluded.created`,
		key.ref, row.viewer, key.target, row.peer, row.expires, row.device, row.created)
	return err
}
