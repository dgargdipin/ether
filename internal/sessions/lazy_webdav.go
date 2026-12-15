package sessions

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/braedonsaunders/ether/internal/handles/capability"
)

func viewerLazyUsedInTx(ctx context.Context, tx *sql.Tx, viewerID int64) (int, error) {
	var used int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT used FROM sessions_lazy_viewer_capacity WHERE viewer_id=?),0)`, viewerID).Scan(&used)
	return used, err
}

// Retire up to one viewer's normal allotment in one transaction. The
// viewer/expiry index bounds the candidate search to this viewer's expired
// rows, and a transfer's retirement-owner claim protects its header.
func pruneExpiredViewerLazyInTx(ctx context.Context, tx *sql.Tx, viewerID, cutoff int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM capability_headers
		WHERE namespace='lazy-stream' AND expires<=? AND digest IN (
			SELECT s.hash FROM sessions_lazy_streams s WHERE s.viewer_id=? AND s.expires<=?
			AND EXISTS (SELECT 1 FROM capability_headers h WHERE h.namespace='lazy-stream' AND h.digest=s.hash)
			AND NOT EXISTS (SELECT 1 FROM capability_claims c
				WHERE c.namespace='lazy-stream' AND c.digest=s.hash AND c.purpose=?)
			ORDER BY s.expires LIMIT ?
		) AND NOT EXISTS (SELECT 1 FROM capability_claims c
			WHERE c.namespace='lazy-stream' AND c.digest=capability_headers.digest AND c.purpose=?)`,
		cutoff, viewerID, cutoff, capability.RetirementOwnerClaim, maxLazyViewerCapabilities, capability.RetirementOwnerClaim)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sessions_lazy_streams WHERE hash IN (
		SELECT s.hash FROM sessions_lazy_streams s WHERE s.viewer_id=? AND s.expires<=?
		AND NOT EXISTS (SELECT 1 FROM capability_headers h WHERE h.namespace='lazy-stream' AND h.digest=s.hash)
		ORDER BY s.expires LIMIT ?)`, viewerID, cutoff, maxLazyViewerCapabilities)
	return err
}

// tagCapacityDomain names the quota that refused an admission, so logs and
// callers can tell a lazy-stream refusal from a transfer one.
func tagCapacityDomain(err error, domain string) error {
	var capacity *capability.CapacityError
	if errors.As(err, &capacity) && capacity.Domain == "" {
		tagged := *capacity
		tagged.Domain = domain
		return &tagged
	}
	return err
}

// The admission shard lock serializes this transaction with cluster-wide
// transfer claims. Locally the lazy gate also protects a request preparing to
// register a transfer, before its durable claim exists.
func (s *lazyStreams) evictIdleWebDAVInTx(ctx context.Context, tx *sql.Tx, scope capability.HeaderScope) (func(), error) {
	if err := capability.LockHeaderScopeInTx(ctx, s.db, tx, scope); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT hash FROM sessions_lazy_streams s
		WHERE protocol='webdav' AND viewer_id=?
		AND NOT EXISTS (SELECT 1 FROM capability_claims c
			WHERE c.namespace='lazy-stream' AND c.digest=s.hash)
		ORDER BY expires, hash LIMIT ?`, scope.ViewerID, maxLazyViewerCapabilities)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		candidates = append(candidates, hash)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, hash := range candidates {
		unlock, idle := s.broker.lockIdleWebDAV(hash)
		if !idle {
			continue
		}
		if err := retireWebDAVCapability(ctx, tx, scope, hash); err != nil {
			unlock()
			return nil, err
		}
		return unlock, nil
	}
	return nil, nil
}

func retireWebDAVCapability(ctx context.Context, tx *sql.Tx, scope capability.HeaderScope, hash string) error {
	if err := capability.DropHeadersInTx(ctx, tx, scope, []string{hash}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM sessions_lazy_streams WHERE hash=? AND protocol='webdav' AND viewer_id=?`, hash, scope.ViewerID)
	return err
}

func (s *lazyStreams) pendingWebDAVRetirement(hash string) bool {
	if q := s.broker.lazyWrites; q != nil {
		_, count := q.CountPending(func(w lazyWrite) bool { return w.retireHash == hash })
		return count != 0
	}
	return false
}

// At the WebDAV quota, choose an idle binding using a read and its in-memory
// gate. Publication of the replacement and retirement commit together.
func (s *lazyStreams) reserveIdleWebDAVRetirement(ctx context.Context, viewer, now int64) (string, func(), error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.hash FROM sessions_lazy_streams s
WHERE s.protocol='webdav' AND s.viewer_id=? AND s.expires>?
AND NOT EXISTS (SELECT 1 FROM capability_claims c WHERE c.namespace='lazy-stream' AND c.digest=s.hash)
ORDER BY s.expires,s.hash LIMIT ?`, viewer, now, maxLazyViewerCapabilities)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return "", nil, err
		}
		if s.pendingWebDAVRetirement(hash) {
			continue
		}
		if _, renewing := s.broker.lazyWrites.Pending(hash); renewing {
			continue
		}
		if unlock, ok := s.broker.lockIdleWebDAV(hash); ok {
			return hash, unlock, nil
		}
	}
	return "", nil, rows.Err()
}

// Try the gate without waiting: a request holding it may need the database
// transaction or another request's gate before it can finish.
func (b *Broker) lockIdleWebDAV(hash string) (func(), bool) {
	unlock, ok := b.gates.TryAcquire("lazy/" + hash)
	if !ok {
		return nil, false
	}
	b.mu.Lock()
	idle := !b.closed && len(b.lazyTransfers[b.lazySessions[hash].id]) == 0
	b.mu.Unlock()
	if !idle {
		unlock()
		return nil, false
	}
	return unlock, true
}

func (s *lazyStreams) evictIdleWebDAVBinding(ctx context.Context, viewerID int64) bool {
	b := s.broker
	type candidate struct {
		hash string
		lazySession
	}
	var candidates []candidate
	b.mu.Lock()
	for hash, entry := range b.lazySessions {
		session := b.sessions[entry.id]
		if entry.viewer == viewerID && session != nil && session.public.Protocol == "webdav" &&
			len(b.lazyTransfers[entry.id]) == 0 {
			candidates = append(candidates, candidate{hash, entry})
		}
	}
	b.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].idleSince.Equal(candidates[j].idleSince) {
			return candidates[i].hash < candidates[j].hash
		}
		return candidates[i].idleSince.Before(candidates[j].idleSince)
	})
	for _, candidate := range candidates {
		unlock, idle := b.lockIdleWebDAV(candidate.hash)
		if !idle {
			continue
		}
		b.mu.Lock()
		entry := b.lazySessions[candidate.hash]
		session := b.sessions[entry.id]
		b.mu.Unlock()
		// A transfer could have finished since the snapshot and changed the
		// idle order. Leave the refreshed binding for the next admission.
		if session == nil || entry != candidate.lazySession {
			unlock()
			continue
		}
		unlockOwner, ok := b.gates.TryAcquire(ownerGateKey(viewerID, session.clientID))
		if !ok {
			unlock()
			continue
		}
		err := b.stopLocked(ctx, session)
		unlockOwner()
		if err != nil {
			unlock()
			if b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
			return false
		}
		b.mu.Lock()
		delete(b.lazySessions, candidate.hash)
		b.mu.Unlock()
		unlock()
		return true
	}
	return false
}
