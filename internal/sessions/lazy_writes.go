package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
)

type lazyWrite struct {
	surface             *lazyStreams
	token, reference    string
	viewer              int64
	request             frontend.PlanRequest
	raw                 string
	at, expires         time.Time
	stable, activeReuse bool
	retireHash          string
}

func persistQueuedLazy(ctx context.Context, _ string, w lazyWrite) error {
	// Serving still rechecks the bound grant. Publication only records an
	// already validated capability, with the exact lifetime it was issued.
	return w.surface.persistLazy(ctx, w.token, w.reference, w.viewer, w.request, w.raw, w.at, w.expires, w.stable, w.activeReuse, !w.stable, w.retireHash)
}

func (s *lazyStreams) queuesLazy() bool {
	if s.broker.lazyWrites == nil {
		return false
	}
	switch s.protocol {
	case "stremio", "jellyfin", "emby", "dlna", "m3u", "xtream", "webdav":
		return true
	default:
		return false
	}
}

func (s *lazyStreams) queueLazy(ctx context.Context, w lazyWrite) error {
	b := s.broker
	hash := lazyHash(w.token)
	b.lazyWriteMu.Lock()
	defer b.lazyWriteMu.Unlock()
	if s.protocol == "webdav" && s.pendingWebDAVRetirement(hash) {
		return &capability.CapacityError{Scope: "viewer", Domain: "lazy-stream"}
	}
	if existing, ok := b.lazyWrites.Pending(hash); ok {
		if existing.viewer == w.viewer && existing.reference == w.reference && existing.surface.protocol == s.protocol {
			if w.stable {
				w.retireHash = existing.retireHash
				if !sameLazyDecision(existing.request, w.request) || !b.lazyWrites.Enqueue(hash, w) {
					return core.ErrNotAvailable
				}
			}
			return nil
		}
		return core.ErrUnauthorized
	}
	pendingTotal, pendingViewer := b.lazyWrites.CountPending(func(other lazyWrite) bool {
		return other.viewer == w.viewer
	})
	// Expired, unclaimed capabilities can be pruned by the durable transaction.
	// A retirement claim still charges its slot even after expiry.
	var total, viewerUse int
	now := b.deps.Now().UnixMilli()
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN h.viewer_id=? THEN 1 ELSE 0 END),0)
FROM capability_headers h WHERE h.namespace='lazy-stream' AND
(h.expires>? OR EXISTS(SELECT 1 FROM capability_claims c WHERE c.namespace=h.namespace AND c.digest=h.digest AND c.purpose=?))`,
		w.viewer, now, capability.RetirementOwnerClaim).Scan(&total, &viewerUse)
	if err != nil {
		return err
	}
	if w.stable {
		var exists bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions_lazy_streams WHERE hash=? AND protocol=? AND viewer_id=? AND grant_reference=? AND expires>?)`, hash, string(s.protocol), w.viewer, w.reference, now).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if !b.lazyWrites.Enqueue(hash, w) {
				return core.ErrNotAvailable
			}
			return nil
		}
	}
	if s.protocol == "webdav" && viewerUse+pendingViewer == maxLazyViewerCapabilities {
		retired, unlock, err := s.reserveIdleWebDAVRetirement(ctx, w.viewer, now)
		if err != nil {
			return err
		}
		if retired != "" {
			defer unlock()
			w.retireHash = retired
			viewerUse--
			total--
		}
	}
	if viewerUse+pendingViewer >= maxLazyViewerCapabilities {
		return &capability.CapacityError{Scope: "viewer", Domain: "lazy-stream"}
	}
	if total+pendingTotal >= maxLazyCapabilities || !b.lazyWrites.Enqueue(hash, w) {
		return &capability.CapacityError{Scope: "server", Domain: "lazy-stream"}
	}
	return nil
}
