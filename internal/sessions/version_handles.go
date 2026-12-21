package sessions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Version ids are derived from (surface, title, release) with a keyed
	// hash, so one row per pair serves every viewer and device: no
	// per-viewer handle rows and no admission cap. The per-viewer table
	// and its capability headers go.
	store.RegisterAfter("sessions_version_ids", "sessions", "capability_headers")
	store.Register("sessions_version_ids", 1, `CREATE TABLE sessions_version_ids (
		handle TEXT PRIMARY KEY,
		surface TEXT NOT NULL,
		item_id BIGINT NOT NULL,
		release_id TEXT NOT NULL,
		seen_at BIGINT NOT NULL
	);
	CREATE INDEX sessions_version_ids_seen ON sessions_version_ids(seen_at);
	DROP TABLE sessions_version_handles;
	DELETE FROM capability_headers WHERE namespace='sessions.version';`)
}

// versionIDSeen spaces seen_at refreshes; versionIDRetention is how long an
// id nobody lists or resolves stays resolvable. A pruned id is not lost:
// the next listing derives the same id again.
const (
	versionIDSeen      = 24 * time.Hour
	versionIDRetention = 90 * 24 * time.Hour
)

type versionHandles struct {
	db       *sql.DB
	broker   *Broker
	protocol frontend.Protocol
	// key derives ids; only issuing needs it.
	key []byte
}

// NewVersionHandles creates a surface's version identifiers. An id is a
// keyed hash of (surface, title, release) under key (a server secret), so it
// is the same for every viewer and device and reveals nothing about the
// release. Ids are not credentials: every lookup rechecks viewer and title
// policy and the release must be one the viewer is offered.
func NewVersionHandles(db *sql.DB, b *Broker, protocol frontend.Protocol, key []byte) (frontend.VersionHandles, error) {
	if db == nil || b == nil || protocol == "" || len(key) < 16 {
		return nil, errors.New("sessions: missing version handle dependency")
	}
	return &versionHandles{db: db, broker: b, protocol: protocol, key: key}, nil
}

// versionID derives the canonical UUIDv4-shaped id for one version.
func versionID(key []byte, protocol frontend.Protocol, item core.RatingKey, release string) string {
	mac := hmac.New(sha256.New, key)
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], uint64(item))
	mac.Write([]byte("ether-version-id-v1\x00" + string(protocol) + "\x00"))
	mac.Write(k[:])
	mac.Write([]byte(release))
	id := mac.Sum(nil)[:16]
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

// PruneVersionIDs deletes ids nobody listed or resolved for
// versionIDRetention, in batches.
func PruneVersionIDs(ctx context.Context, db *sql.DB, now time.Time) (int64, error) {
	if db == nil {
		return 0, nil
	}
	return store.PruneBatched(ctx, db, `DELETE FROM sessions_version_ids WHERE handle IN (SELECT handle FROM sessions_version_ids WHERE seen_at<? ORDER BY seen_at LIMIT ?)`, now.Add(-versionIDRetention).Unix())
}

func (v *versionHandles) allowedOffers(ctx context.Context, scope frontend.VersionScope, item core.RatingKey) (*core.Viewer, map[string]bool, error) {
	return v.versionOffers(ctx, scope, item, false)
}

func (v *versionHandles) versionOffers(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, preview bool) (*core.Viewer, map[string]bool, error) {
	defer core.MeasureWait(ctx, "versions.authorize")()
	if scope.Protocol != v.protocol || scope.Device.ID == "" || len(scope.Device.ID) > 512 || item == 0 {
		return nil, nil, core.ErrNotFound
	}
	viewer, err := v.broker.viewer(ctx, scope.Viewer)
	if err != nil {
		return nil, nil, err
	}
	caps := scope.Caps
	caps.Protocol = v.protocol
	caps.ClientID = clientKey(v.protocol, scope.Device)
	confirm := v.broker.confirm
	if preview {
		confirm = func(ctx context.Context, viewer *core.Viewer, caps core.ClientCaps) (*core.Viewer, error) {
			return v.broker.confirmPreview(ctx, viewer, caps, true)
		}
	}
	viewer, err = confirm(ctx, viewer, caps)
	if err != nil {
		return nil, nil, err
	}
	if caps.Remote && v.broker.deps.RemoteBitrateLimit != nil {
		if limit := v.broker.deps.RemoteBitrateLimit(); limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
		}
	}
	if limit := v.broker.deps.BitrateLimit(viewer); limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
		caps.MaxBitrateKbps = limit
	}
	// A plugin or personal local kind item's version menu comes from its own
	// sources, not the catalogue release pipeline.
	if v.broker.isKindKey(item) {
		if v.broker.deps.KindVersions == nil {
			return nil, nil, core.ErrNotFound
		}
		offered, err := v.broker.deps.KindVersions(core.WithLiveApp(ctx, string(scope.Protocol)), viewer, item)
		if err != nil {
			return nil, nil, err
		}
		allowed := make(map[string]bool, len(offered)*2)
		for _, candidate := range offered {
			if candidate.ID != "" {
				allowed[candidate.ID] = true
			}
			if candidate.Release.ID != "" {
				allowed[candidate.Release.ID] = true
			}
		}
		v.addActiveOffers(viewer.ID, scope.Device.ID, item, allowed)
		return viewer, allowed, nil
	}
	if v.broker.deps.Variants == nil {
		return nil, nil, core.ErrNotFound
	}
	title, err := v.broker.deps.Lookup(core.WithLiveApp(ctx, string(scope.Protocol)), viewer, scope.Device, item)
	if err != nil || title == nil || title.Key != item || v.broker.titleUnreleased(ctx, title) {
		return nil, nil, core.ErrNotFound
	}
	if title.Type == core.TypeShow || title.Type == core.TypeSeason {
		return nil, nil, core.ErrNotFound
	}
	offered, err := v.broker.deps.Variants(ctx, viewer, title, caps)
	allowed := make(map[string]bool, len(offered))
	v.addActiveOffers(viewer.ID, scope.Device.ID, item, allowed)
	if err != nil && len(allowed) == 0 {
		return nil, nil, err
	}
	for _, candidate := range offered {
		allowed[candidate.ID] = true
		if candidate.Auto && (candidate.Release.GrantedLocalFile() ||
			v.broker.deps.VersionDiscoveryOnPlay != nil && v.broker.deps.VersionDiscoveryOnPlay(ctx, v.protocol, viewer, title)) {
			// A previously opened menu may still hold More versions after a
			// search snapshot replaces the placeholder with concrete offers.
			allowed[core.MoreVersionsSelector] = true
		}
		if id := candidate.Release.ID; id != "" && !core.IsAutoVersionSelector(id) && !core.IsExplicitVersionSlotSelector(id) {
			allowed[id] = true
		}
	}
	return viewer, allowed, nil
}

func (v *versionHandles) addActiveOffers(viewer int64, device string, item core.RatingKey, allowed map[string]bool) {
	b := v.broker
	b.mu.Lock()
	for _, p := range b.plans {
		if p.request.Viewer != nil && p.request.Viewer.ID == viewer && p.request.Protocol == v.protocol && p.request.Device.ID == device && p.request.Item == item &&
			p.source != nil && p.source.Resolution != nil {
			allowed[p.source.Resolution.Release.ID] = true
		}
	}
	var playIDs []string
	for _, s := range b.sessions {
		if s != nil && s.public.ViewerID == viewer && s.public.Protocol == v.protocol && s.public.Device.ID == device && s.public.Item == item {
			playIDs = append(playIDs, s.playID)
		}
	}
	b.mu.Unlock()
	for _, id := range playIDs {
		if ps, ok := b.deps.Playback.Session(id); ok && ps != nil && ps.Resolution != nil {
			allowed[ps.Resolution.Release.ID] = true
		}
	}
}

func (v *versionHandles) IssueProjectedVersions(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	if scope.Protocol != v.protocol || scope.Viewer == nil || scope.Device.ID == "" || item == 0 || len(releases) == 0 || len(releases) > 128 {
		return nil, core.ErrNotFound
	}
	out := make(map[string]string, len(releases))
	for _, release := range releases {
		if release == "" || len(release) > 512 {
			return nil, core.ErrNotFound
		}
		out[release] = versionID(v.key, v.protocol, item, release)
	}
	if err := v.remember(ctx, item, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (v *versionHandles) IssueBatch(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	return v.issueBatch(ctx, scope, item, releases, false)
}

func (v *versionHandles) IssueAvailable(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	return v.issueBatch(ctx, scope, item, releases, true)
}

func (v *versionHandles) issueBatch(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string, partial bool) (map[string]string, error) {
	out, err := v.versionHandles(ctx, scope, item, releases, false, partial)
	if err != nil {
		return nil, err
	}
	if len(out) > 0 {
		if err := v.remember(ctx, item, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (v *versionHandles) PreviewVersionHandles(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	return v.versionHandles(ctx, scope, item, releases, true, false)
}

func (v *versionHandles) versionHandles(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string, preview, partial bool) (map[string]string, error) {
	if len(releases) == 0 || len(releases) > 128 {
		return nil, core.ErrNotAvailable
	}
	_, offered, err := v.versionOffers(ctx, scope, item, preview)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(releases))
	for _, release := range releases {
		if release == "" || len(release) > 512 {
			if partial {
				continue
			}
			return nil, core.ErrNotFound
		}
		if !offered[release] {
			// Silo's interactive ?live=1 release browser issues concrete handles
			// for viewer-authorized releases returned by ReleaseChoices for this
			// exact item. Recording them in RememberVersionOffer keeps source
			// offer creation and playback admission strictly scoped to (viewer,
			// device, handle) while policy still runs at playback time.
			if v.protocol == "silo" && v.broker.deps.LookupVersionRelease != nil &&
				!core.IsAutoVersionSelector(release) && !core.IsExplicitVersionSlotSelector(release) {
				if rel, ok := v.broker.deps.LookupVersionRelease(item, release); ok && rel.ID == release {
					h := versionID(v.key, v.protocol, item, release)
					v.RememberVersionOffer(scope, h, core.ReleaseVariant{ID: release, Release: rel})
					out[release] = h
					continue
				}
			}
			if partial {
				continue
			}
			return nil, core.ErrNotFound
		}
		out[release] = versionID(v.key, v.protocol, item, release)
	}
	return out, nil
}

type versionWrite struct {
	surface frontend.Protocol
	item    core.RatingKey
	release string
	seen    int64
}

func (b *Broker) saveVersionID(ctx context.Context, handle string, w versionWrite) error {
	_, err := b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_version_ids(handle,surface,item_id,release_id,seen_at)
VALUES(?,?,?,?,?) ON CONFLICT(handle) DO UPDATE SET seen_at=excluded.seen_at
WHERE sessions_version_ids.seen_at<excluded.seen_at`, handle, string(w.surface), int64(w.item), w.release, w.seen)
	return err
}

// remember stores the ids a lookup must map back, writing only ids that are
// new or not seen for versionIDSeen, so a listing is normally one read.
func (v *versionHandles) remember(ctx context.Context, item core.RatingKey, ids map[string]string) error {
	now := v.broker.deps.Now()
	handles := make([]any, 0, len(ids))
	for _, h := range ids {
		handles = append(handles, h)
	}
	rows, err := v.db.QueryContext(ctx, `SELECT handle,seen_at FROM sessions_version_ids WHERE handle IN (`+store.Placeholders(len(handles))+`)`, handles...)
	if err != nil {
		return err
	}
	fresh := map[string]bool{}
	for rows.Next() {
		var h string
		var seen int64
		if err := rows.Scan(&h, &seen); err != nil {
			rows.Close()
			return err
		}
		fresh[h] = now.Sub(time.Unix(seen, 0)) < versionIDSeen
	}
	if err := rows.Close(); err != nil {
		return err
	}
	releases := make([]string, 0, len(ids))
	for release, h := range ids {
		if !fresh[h] {
			releases = append(releases, release)
		}
	}
	if len(releases) == 0 {
		return nil
	}
	if v.broker.versionWrites != nil {
		for _, release := range releases {
			if !v.broker.versionWrites.Enqueue(ids[release], versionWrite{v.protocol, item, release, now.Unix()}) {
				return core.ErrNotAvailable
			}
		}
		return nil
	}
	slices.Sort(releases)
	values := make([]string, 0, len(releases))
	args := make([]any, 0, len(releases)*5)
	for _, release := range releases {
		values = append(values, "(?,?,?,?,?)")
		args = append(args, ids[release], string(v.protocol), int64(item), release, now.Unix())
	}
	_, err = v.db.ExecContext(ctx, `INSERT INTO sessions_version_ids(handle,surface,item_id,release_id,seen_at) VALUES `+strings.Join(values, ",")+
		` ON CONFLICT(handle) DO UPDATE SET seen_at=excluded.seen_at`, args...)
	return err
}

func (v *versionHandles) Issue(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, release string) (string, error) {
	handles, err := v.IssueBatch(ctx, scope, item, []string{release})
	if err != nil {
		return "", err
	}
	return handles[release], nil
}

// ListedHandle derives the id Issue would return for (item, release) on this
// surface, with no offer check and no write: list rows name configured
// version slots this way. The id grants nothing; ResolveListed checks the
// offer when it is played.
func (v *versionHandles) ListedHandle(scope frontend.VersionScope, item core.RatingKey, release string) string {
	if scope.Protocol != v.protocol || item == 0 || release == "" || len(release) > 512 {
		return ""
	}
	return versionID(v.key, v.protocol, item, release)
}

// ResolveListed resolves an id ListedHandle derived for item: it matches the
// id against the projected choice first, then against current offers for
// this item. Only a matched handle is recorded.
func (v *versionHandles) ResolveListed(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, handle string) (frontend.VersionTarget, error) {
	handle = normalizeVersionHandle(handle)
	if handle == "" {
		return frontend.VersionTarget{}, core.ErrNotFound
	}
	if scope.Viewer != nil && !v.broker.isKindKey(item) {
		shown := v.broker.shownVersionOffer(v.protocol, scope.Viewer.ID, scope.Device.ID, handle)
		for _, selector := range []string{core.ExactVersionRelease(shown.ID, shown), shown.ID} {
			if selector == "" || versionID(v.key, v.protocol, item, selector) != handle {
				continue
			}
			if _, _, err := v.authorizeVersionParent(ctx, scope, item); err != nil {
				return frontend.VersionTarget{}, err
			}
			return v.admitListedVersion(ctx, item, handle, selector)
		}
		// A different node can reconstruct the same configured menu without
		// relying on another node's memories or a live release listing.
		if project := v.broker.deps.ProjectVersionSlots; project != nil {
			viewer, title, err := v.authorizeVersionParent(ctx, scope, item)
			if err != nil {
				return frontend.VersionTarget{}, err
			}
			caps := scope.Caps
			caps.MaxBitrateKbps, caps.DefaultRemoteBitrate = 0, false
			if versions, err := project(ctx, core.ResolveRequest{Title: title, Client: caps, User: viewer}, core.MaxVariants, false); err == nil {
				for _, slot := range versions {
					if slot.Auto {
						continue
					}
					for _, selector := range []string{core.ExactVersionRelease(slot.ID, slot), slot.ID} {
						if selector != "" && len(selector) <= 512 && versionID(v.key, v.protocol, item, selector) == handle {
							v.RememberVersionOffer(scope, handle, slot)
							return v.admitListedVersion(ctx, item, handle, selector)
						}
					}
				}
			}
		}
	}
	_, offered, err := v.allowedOffers(ctx, scope, item)
	if err != nil {
		return frontend.VersionTarget{}, err
	}
	for release := range offered {
		if release == "" || len(release) > 512 || versionID(v.key, v.protocol, item, release) != handle {
			continue
		}
		return v.admitListedVersion(ctx, item, handle, release)
	}
	return frontend.VersionTarget{}, core.ErrNotFound
}

func (v *versionHandles) admitListedVersion(ctx context.Context, item core.RatingKey, handle, release string) (frontend.VersionTarget, error) {
	if err := v.remember(ctx, item, map[string]string{release: handle}); err != nil {
		return frontend.VersionTarget{}, err
	}
	return frontend.VersionTarget{Item: item, Release: release}, nil
}

func (v *versionHandles) ResolveListedPrefix(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, prefix string) (string, frontend.VersionTarget, error) {
	if len(prefix) != 8 || scope.Protocol != "jellyfin" || !item.IsLocalFileKey() || !frontend.InfuseJellyfin(scope.Device.Client) {
		return "", frontend.VersionTarget{}, core.ErrNotFound
	}
	if _, err := hex.DecodeString(prefix); err != nil {
		return "", frontend.VersionTarget{}, core.ErrNotFound
	}
	_, offered, err := v.allowedOffers(ctx, scope, item)
	if err != nil {
		return "", frontend.VersionTarget{}, err
	}
	var match, selected string
	for release := range offered {
		handle := v.ListedHandle(scope, item, release)
		if len(handle) < len(prefix) || !strings.EqualFold(handle[:len(prefix)], prefix) {
			continue
		}
		if match != "" {
			return "", frontend.VersionTarget{}, core.ErrNotFound
		}
		match, selected = handle, release
	}
	if match == "" {
		return "", frontend.VersionTarget{}, core.ErrNotFound
	}
	target, err := v.admitListedVersion(ctx, item, match, selected)
	return match, target, err
}

func (v *versionHandles) Resolve(ctx context.Context, scope frontend.VersionScope, handle string) (frontend.VersionTarget, error) {
	item, release, err := v.resolveRecord(ctx, scope, handle)
	return frontend.VersionTarget{Item: item, Release: release}, err
}

// LookupStoredVersion reports a handle with no stored row as
// frontend.ErrVersionNotStored, so a caller can skip Resolve, which reads
// the same row first and fails the same way.
func (v *versionHandles) LookupStoredVersion(ctx context.Context, scope frontend.VersionScope, handle string) (frontend.VersionTarget, error) {
	item, release, missing, err := v.lookupStoredRow(frontend.WithQuietIdentity(ctx), scope, handle)
	if missing {
		err = frontend.ErrVersionNotStored
	}
	return frontend.VersionTarget{Item: item, Release: release}, err
}

// ResolveOfflineVersion resolves an issued or listed ID against this title's
// offers without consulting a live session's version substitution.
func (v *versionHandles) ResolveOfflineVersion(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, handle string) (frontend.VersionTarget, error) {
	handle = normalizeVersionHandle(handle)
	if handle == "" {
		return frontend.VersionTarget{}, core.ErrNotFound
	}
	_, offered, err := v.allowedOffers(ctx, scope, item)
	if err != nil {
		return frontend.VersionTarget{}, err
	}
	for release := range offered {
		if versionID(v.key, v.protocol, item, release) == handle {
			return frontend.VersionTarget{Item: item, Release: release}, nil
		}
	}
	return frontend.VersionTarget{}, core.ErrNotFound
}

// ResolveStaleParent identifies the parent item of a previously issued handle
// on this surface whose release is no longer offered, while still verifying
// viewer authorization and item visibility.
func (v *versionHandles) ResolveStaleParent(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, error) {
	item, _, err := v.lookupRow(ctx, scope, handle)
	if err != nil {
		return 0, err
	}
	if _, _, err := v.authorizeVersionParent(ctx, scope, item); err != nil {
		return 0, err
	}
	return item, nil
}

func (v *versionHandles) authorizeVersionParent(ctx context.Context, scope frontend.VersionScope, item core.RatingKey) (*core.Viewer, *core.Title, error) {
	if scope.Protocol != v.protocol || scope.Device.ID == "" || len(scope.Device.ID) > 512 {
		return nil, nil, core.ErrNotFound
	}
	viewer, err := v.broker.viewer(ctx, scope.Viewer)
	if err != nil {
		return nil, nil, err
	}
	caps := v.broker.playCaps(viewer, v.protocol, scope.Device, scope.Caps)
	viewer, err = v.broker.confirm(ctx, viewer, caps)
	if err != nil {
		return nil, nil, err
	}
	title, err := v.broker.deps.Lookup(core.WithLiveApp(ctx, string(scope.Protocol)), viewer, scope.Device, item)
	if err != nil || title == nil || title.Key != item || v.broker.titleUnreleased(ctx, title) {
		return nil, nil, core.ErrNotFound
	}
	if title.Type == core.TypeShow || title.Type == core.TypeSeason {
		return nil, nil, core.ErrNotFound
	}
	return viewer, title, nil
}

func (v *versionHandles) resolveRecord(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, string, error) {
	item, release, err := v.lookupRow(ctx, scope, handle)
	if err != nil {
		return 0, "", err
	}
	_, offered, err := v.versionOffers(ctx, scope, item, frontend.QuietIdentity(ctx))
	if err != nil {
		return 0, "", err
	}
	// A concrete offer from a server-projected menu can be reopened on its
	// issuing device, including Silo's previously issued handles after its
	// session stops or its menu slot reranks. Source admission still checks
	// policy.
	shown := v.broker.shownVersionOffer(v.protocol, scope.Viewer.ID, scope.Device.ID, normalizeVersionHandle(handle))
	mediaBrowser := v.protocol == "jellyfin" || v.protocol == "emby"
	knownExact := (v.protocol == "vela" || v.protocol == "silo" || mediaBrowser) && shown.Release.ID == release
	// A configured slot issued before discovery can disappear from the
	// current offer set while the client still holds its handle.
	knownSlot := shown.ID == release && shown.Release.ID == "" &&
		(core.VersionSlotLanguage(release) != "" || release == core.MoreVersionsSelector || mediaBrowser && core.IsExplicitVersionSlotSelector(release))
	if release == "" || len(release) > 512 || (!offered[release] && !knownExact && !knownSlot) {
		return 0, "", core.ErrNotFound
	}

	return item, release, nil
}

// lookupRow reads the version an id names. It does not check that the
// viewer is offered the release; resolveRecord does that.
func (v *versionHandles) lookupRow(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, string, error) {
	item, release, _, err := v.lookupStoredRow(ctx, scope, handle)
	return item, release, err
}

// lookupStoredRow is lookupRow that also reports whether the SELECT ran and
// found no row for the handle (missing), as opposed to any other failure.
func (v *versionHandles) lookupStoredRow(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, string, bool, error) {
	handle = normalizeVersionHandle(handle)
	if scope.Protocol != v.protocol || scope.Device.ID == "" || scope.Viewer == nil || handle == "" {
		return 0, "", false, core.ErrNotFound
	}
	if _, err := v.broker.viewer(ctx, scope.Viewer); err != nil {
		return 0, "", false, err
	}
	if q := v.broker.versionWrites; q != nil {
		if pending, ok := q.Pending(handle); ok && pending.surface == v.protocol {
			return pending.item, pending.release, false, nil
		}
	}
	var item, seen int64
	var release string
	err := v.db.QueryRowContext(ctx, `SELECT item_id,release_id,seen_at FROM sessions_version_ids WHERE handle=? AND surface=?`, handle, string(v.protocol)).Scan(&item, &release, &seen)
	if err == nil && !frontend.QuietIdentity(ctx) && v.broker.deps.Now().Sub(time.Unix(seen, 0)) >= versionIDSeen {
		// A client resolving a cached id keeps it alive without a listing.
		now := v.broker.deps.Now()
		if q := v.broker.versionWrites; q != nil {
			q.Enqueue(handle, versionWrite{v.protocol, core.RatingKey(item), release, now.Unix()})
		} else {
			_, _ = v.db.ExecContext(ctx, `UPDATE sessions_version_ids SET seen_at=? WHERE handle=? AND seen_at<?`, now.Unix(), handle, now.Add(-versionIDSeen).Unix())
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", true, core.ErrNotFound
	}
	if err != nil {
		return 0, "", false, err
	}
	return core.RatingKey(item), release, false, nil
}

func (v *versionHandles) MatchSession(ctx context.Context, scope frontend.VersionScope, handle, sessionID string) error {
	handle = normalizeVersionHandle(handle)
	item, _, err := v.lookupRow(ctx, scope, handle)
	if err != nil {
		return err
	}
	if v.broker.isKindKey(item) {
		if _, _, err := v.resolveRecord(ctx, scope, handle); err != nil {
			return err
		}
	}
	s, _, err := v.broker.access(ctx, frontend.SessionAccess{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol}, sessionID)
	if err != nil {
		return err
	}
	// The plan already authorized this handle and bound the concrete source
	// that opened. The release originally named by the handle can be stale.
	if s.public.Item != item || s.versionHandle != handle {
		return core.ErrNotFound
	}
	ps, ok := v.broker.deps.Playback.Session(s.playID)
	// An Auto entry may already have failed over to another release.
	if !ok || ps == nil || ps.Resolution == nil || (ps.Resolution.Release.ID != s.exactRelease && !s.autoRelease) {
		return core.ErrNotAvailable
	}
	return nil
}

func normalizeVersionHandle(handle string) string {
	if len(handle) == 36 {
		if handle[8] != '-' || handle[13] != '-' || handle[18] != '-' || handle[23] != '-' {
			return ""
		}
		handle = strings.ReplaceAll(handle, "-", "")
	}
	if len(handle) != 32 {
		return ""
	}
	id, err := hex.DecodeString(handle)
	if err != nil || id[6]>>4 != 4 || id[8]>>6 != 2 {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
