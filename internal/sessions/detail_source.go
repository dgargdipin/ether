package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const detailSourceTokenPrefix = "sd1_"

const detailSourceTTL = time.Hour
const detailSourceRetain = 7 * 24 * time.Hour
const maxDetailSourcesPerViewer = 256
const maxDetailSources = 8192

type detailSourceRecord struct {
	item              core.RatingKey
	release, revision string
}

type detailSourceClaims struct {
	Item     core.RatingKey
	Release  string
	Revision string
	Expires  int64
}

func (b *Broker) openDetailSourceToken(scope frontend.VersionScope, handle string) (detailSourceClaims, error) {
	var claims detailSourceClaims
	if scope.Protocol != "silo" ||
		!openSourceToken(b.versionHandles(scope.Protocol).key, detailSourceTokenPrefix, scope, handle, &claims) ||
		!claims.Item.Valid() || claims.Release == "" || claims.Revision == "" ||
		claims.Expires <= b.deps.Now().UnixMilli() {
		return detailSourceClaims{}, frontend.ErrSourceGone
	}
	return claims, nil
}

func normalizeDetailSource(handle string) string {
	if strings.HasPrefix(handle, detailSourceTokenPrefix) {
		return handle
	}
	return normalizeVersionUUID(handle)
}

// issueDetailSource binds the exact release and revision to the authenticated
// scope. Silo carries those facts in the token. Other surfaces use legacy IDs.
func (b *Broker) issueDetailSource(ctx context.Context, req frontend.PlanRequest, ps *core.PlaySession, etag string) (string, error) {
	if b.deps.DB == nil || req.Viewer == nil || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "" || len(ps.Resolution.Release.ID) > 512 || etag == "" {
		return "", nil
	}
	if req.Protocol == "silo" && !frontend.LegacySourceOffers(ctx) {
		scope := frontend.VersionScope{Viewer: req.Viewer, Device: req.Device, Protocol: req.Protocol}
		return sealSourceToken(b.versionHandles(req.Protocol).key, detailSourceTokenPrefix, scope, detailSourceClaims{
			Item: req.Item, Release: ps.Resolution.Release.ID, Revision: etag,
			Expires: b.deps.Now().Add(detailSourceTTL).UnixMilli(),
		})
	}
	if b.detailSourceWrites != nil {
		return b.issueLocalDetailSource(ctx, req, ps.Resolution.Release.ID, etag)
	}
	// TODO(v0.4.2): Route clustered read-side source admissions through the
	// shared writer while preserving the global lock and immediate lookup.
	handle, err := randomUUID()
	if err != nil {
		return "", err
	}
	now := b.deps.Now().UnixMilli()
	tx, err := b.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err = store.LockKey(ctx, store.DialectOf(b.deps.DB), tx, "sessions:detail-source-admission"); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM sessions_detail_sources WHERE expires<=?`, now-detailSourceRetain.Milliseconds()); err != nil {
		return "", err
	}
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT handle FROM sessions_detail_sources WHERE viewer_id=? AND surface=? AND device_id=? AND item_id=? AND revision=? AND expires>?`, req.Viewer.ID, string(req.Protocol), req.Device.ID, int64(req.Item), etag, now).Scan(&existing)
	if err == nil {
		if _, err = tx.ExecContext(ctx, `UPDATE sessions_detail_sources SET expires=? WHERE handle=?`, now+detailSourceTTL.Milliseconds(), existing); err != nil {
			return "", err
		}
		return existing, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// Preserve an expired row for the same (viewer, surface, device, item, revision)
	// under a non-colliding revision tag so stale MediaSourceId lookups can still
	// map the expired handle back to its item without violating UNIQUE or reusing
	// an expired handle.
	if _, err = tx.ExecContext(ctx, `UPDATE sessions_detail_sources SET revision='expired:'||handle WHERE viewer_id=? AND surface=? AND device_id=? AND item_id=? AND revision=? AND expires<=?`, req.Viewer.ID, string(req.Protocol), req.Device.ID, int64(req.Item), etag, now); err != nil {
		return "", err
	}
	var total, viewerCount int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_detail_sources WHERE expires>?`, now).Scan(&total); err != nil {
		return "", err
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_detail_sources WHERE viewer_id=? AND surface=? AND expires>?`, req.Viewer.ID, string(req.Protocol), now).Scan(&viewerCount); err != nil {
		return "", err
	}
	if total >= maxDetailSources || viewerCount >= maxDetailSourcesPerViewer {
		return "", &frontend.SessionBusyError{RetryAfter: time.Second}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sessions_detail_sources(handle,viewer_id,surface,device_id,item_id,release_id,revision,expires) VALUES(?,?,?,?,?,?,?,?)`, handle, req.Viewer.ID, string(req.Protocol), req.Device.ID, int64(req.Item), ps.Resolution.Release.ID, etag, now+detailSourceTTL.Milliseconds())
	if err != nil {
		return "", err
	}
	return handle, tx.Commit()
}

func (b *Broker) resolveDetailSource(ctx context.Context, scope frontend.VersionScope, handle string) (detailSourceRecord, error) {
	var out detailSourceRecord
	if b.deps.DB == nil || scope.Viewer == nil || scope.Device.ID == "" || len(scope.Device.ID) > 512 || scope.Protocol == "" || normalizeDetailSource(handle) == "" {
		return out, core.ErrNotFound
	}
	viewer, err := b.viewer(ctx, scope.Viewer)
	if err != nil {
		return out, err
	}
	viewer, err = b.confirm(ctx, viewer, scope.Caps)
	if err != nil {
		return out, err
	}
	if strings.HasPrefix(handle, detailSourceTokenPrefix) {
		scope.Viewer = viewer
		claims, err := b.openDetailSourceToken(scope, handle)
		if err != nil {
			return out, err
		}
		out = detailSourceRecord{item: claims.Item, release: claims.Release, revision: claims.Revision}
	} else {
		handle = normalizeVersionUUID(handle)
		selector, ok := b.pendingDetailSource(handle, viewer.ID, scope.Protocol, scope.Device.ID)
		if ok && selector.expires > b.deps.Now().UnixMilli() {
			out = selector.detailSourceRecord
		} else {
			var item int64
			err = b.deps.DB.QueryRowContext(ctx, `SELECT item_id,release_id,revision FROM sessions_detail_sources WHERE handle=? AND viewer_id=? AND surface=? AND device_id=? AND expires>?`, handle, viewer.ID, string(scope.Protocol), scope.Device.ID, b.deps.Now().UnixMilli()).Scan(&item, &out.release, &out.revision)
			if errors.Is(err, sql.ErrNoRows) {
				return detailSourceRecord{}, frontend.ErrSourceGone
			}
			if err != nil {
				return detailSourceRecord{}, err
			}
			out.item = core.RatingKey(item)
		}
	}
	lookup := b.deps.MediaLookup
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	title, err := lookup(core.WithLiveApp(ctx, string(scope.Protocol)), viewer, scope.Device, out.item)
	if err != nil || title == nil || title.Key != out.item || b.titleUnreleased(ctx, title) {
		return detailSourceRecord{}, core.ErrNotFound
	}
	return out, nil
}

func (b *Broker) ResolveDetailSource(ctx context.Context, scope frontend.VersionScope, handle string) (frontend.DetailSourceTarget, error) {
	r, err := b.resolveDetailSource(ctx, scope, handle)
	if err != nil {
		return frontend.DetailSourceTarget{}, err
	}
	return frontend.DetailSourceTarget{Item: r.item, ETag: r.revision}, nil
}

// ResolveStaleDetailParent identifies an expired detail-source handle that was
// issued for the same authenticated viewer, device, and surface, returning its
// item only when that viewer can still access it.
func (b *Broker) ResolveStaleDetailParent(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, error) {
	if b.deps.DB == nil || scope.Viewer == nil || scope.Device.ID == "" || len(scope.Device.ID) > 512 || scope.Protocol == "" || normalizeVersionUUID(handle) == "" {
		return 0, core.ErrNotFound
	}
	viewer, err := b.viewer(ctx, scope.Viewer)
	if err != nil {
		return 0, err
	}
	viewer, err = b.confirm(ctx, viewer, scope.Caps)
	if err != nil {
		return 0, err
	}
	var item int64
	err = b.deps.DB.QueryRowContext(ctx, `SELECT item_id FROM sessions_detail_sources WHERE handle=? AND viewer_id=? AND surface=? AND device_id=?`, normalizeVersionUUID(handle), viewer.ID, string(scope.Protocol), scope.Device.ID).Scan(&item)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, core.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	key := core.RatingKey(item)
	lookup := b.deps.MediaLookup
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	title, err := lookup(core.WithLiveApp(ctx, string(scope.Protocol)), viewer, scope.Device, key)
	if err != nil || title == nil || title.Key != key || b.titleUnreleased(ctx, title) {
		return 0, core.ErrNotFound
	}
	return key, nil
}

// MatchDetailSession authorizes an existing session only when it is pinned to
// the offered source and the authenticated viewer/device/surface still match.
func (b *Broker) MatchDetailSession(ctx context.Context, scope frontend.VersionScope, handle, sessionID string) error {
	record, err := b.resolveDetailSource(ctx, scope, handle)
	if err != nil {
		return err
	}
	s, _, err := b.access(ctx, frontend.SessionAccess{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol}, sessionID)
	if err != nil {
		return err
	}
	if s.public.Item != record.item || !s.sourcePinned || s.sourceETag != record.revision {
		return frontend.ErrSourceGone
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID != record.release || sourceRevision(ps) != record.revision {
		return frontend.ErrSourceGone
	}
	return nil
}

// localDetailSource finds a still-leased source for the exact authenticated
// scope; callers hold that scope's owner gate throughout validation and use.
func (b *Broker) localDetailSource(viewer int64, device string, surface frontend.Protocol, item core.RatingKey, record detailSourceRecord) *core.PlaySession {
	b.mu.Lock()
	var ids []string
	for _, p := range b.plans {
		if p.request.Viewer != nil && p.request.Viewer.ID == viewer && p.request.Device.ID == device && p.request.Protocol == surface && p.request.Item == item && p.source != nil {
			ids = append(ids, p.source.ID)
		}
	}
	for _, s := range b.sessions {
		if s.public.ViewerID == viewer && s.public.Device.ID == device && s.public.Protocol == surface && s.public.Item == item {
			ids = append(ids, s.playID)
		}
	}
	b.mu.Unlock()
	for _, id := range ids {
		ps, ok := b.deps.Playback.Session(id)
		if ok && ps != nil && ps.Resolution != nil && ps.Resolution.Release.ID == record.release && sourceRevision(ps) == record.revision {
			return ps
		}
	}
	return nil
}
