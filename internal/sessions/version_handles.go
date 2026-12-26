package sessions

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Keep the existing reverse lookup for IDs issued by older nodes.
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
	store.Register("sessions_version_ids", 2, `CREATE TABLE sessions_version_revocations (
		surface TEXT NOT NULL,
		handle TEXT NOT NULL,
		expires BIGINT NOT NULL,
		PRIMARY KEY (surface, handle)
	);
	CREATE INDEX sessions_version_revocations_expires ON sessions_version_revocations(expires);`)
}

type versionHandles struct {
	db       *sql.DB
	broker   *Broker
	protocol frontend.Protocol
	key      []byte
}

// NewVersionHandles creates a surface's version identifiers. The key is
// shared across nodes. A handle identifies a selection but grants no access.
func NewVersionHandles(db *sql.DB, b *Broker, protocol frontend.Protocol, key []byte) (frontend.VersionHandles, error) {
	if b == nil || protocol == "" || len(key) < 16 {
		return nil, errors.New("sessions: missing version handle dependency")
	}
	if len(b.deps.VersionIDKey) == 0 {
		b.mu.Lock()
		if len(b.versionKey) == 0 {
			b.versionKey = append([]byte(nil), key...)
		}
		b.mu.Unlock()
	}
	return &versionHandles{db: db, broker: b, protocol: protocol, key: append([]byte(nil), key...)}, nil
}

func (b *Broker) versionHandles(protocol frontend.Protocol) *versionHandles {
	key := b.deps.VersionIDKey
	if len(key) == 0 {
		b.mu.Lock()
		key = b.versionKey
		b.mu.Unlock()
	}
	return &versionHandles{db: b.deps.DB, broker: b, protocol: protocol, key: key}
}

func (v *versionHandles) allowedOffers(ctx context.Context, scope frontend.VersionScope, item core.RatingKey) (*core.Viewer, map[string]bool, error) {
	return v.versionOffers(ctx, scope, item, frontend.QuietIdentity(ctx))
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
		vctx := core.WithKindStereoPolicy(core.WithLiveApp(ctx, string(scope.Protocol)), core.KindStereoPolicy{Client: caps})
		offered, err := v.broker.deps.KindVersions(vctx, viewer, item)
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

func (v *versionHandles) IssueProjectedVersions(_ context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	if scope.Protocol != v.protocol || scope.Viewer == nil || scope.Device.ID == "" || len(scope.Device.ID) > 512 || item == 0 || len(releases) == 0 || len(releases) > 128 {
		return nil, core.ErrNotFound
	}
	week := versionWeek(v.broker.deps.Now())
	out := make(map[string]string, len(releases))
	for _, release := range releases {
		if release == "" || len(release) > 512 {
			return nil, core.ErrNotFound
		}
		out[release] = encodeVersionHandle(v.key, v.protocol, versionClaims{item: item, release: release, week: week})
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
	return v.versionHandles(ctx, scope, item, releases, frontend.QuietIdentity(ctx), partial)
}

func (v *versionHandles) PreviewVersionHandles(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	return v.versionHandles(ctx, scope, item, releases, true, false)
}

// IssueAvailableVersions uses the current offer set for the whole requested
// menu. A selector that disappeared does not invalidate its siblings.
func (v *versionHandles) IssueAvailableVersions(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string) (map[string]string, error) {
	return v.versionHandles(ctx, scope, item, releases, frontend.QuietIdentity(ctx), true)
}

func (v *versionHandles) versionHandles(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, releases []string, preview, omitUnavailable bool) (map[string]string, error) {
	if len(releases) == 0 || len(releases) > 128 {
		return nil, core.ErrNotAvailable
	}
	_, offered, err := v.versionOffers(ctx, scope, item, preview)
	if err != nil {
		return nil, err
	}
	week := versionWeek(v.broker.deps.Now())
	out := make(map[string]string, len(releases))
	for _, release := range releases {
		if release == "" || len(release) > 512 {
			if omitUnavailable {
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
					h := encodeVersionHandle(v.key, v.protocol, versionClaims{item: item, release: release, week: week})
					v.RememberVersionOffer(scope, h, core.ReleaseVariant{ID: release, Release: rel})
					out[release] = h
					continue
				}
			}
			if omitUnavailable {
				continue
			}
			return nil, core.ErrNotFound
		}
		out[release] = encodeVersionHandle(v.key, v.protocol, versionClaims{item: item, release: release, week: week})
	}
	return out, nil
}

func (v *versionHandles) Issue(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, release string) (string, error) {
	handles, err := v.IssueBatch(ctx, scope, item, []string{release})
	if err != nil {
		return "", err
	}
	return handles[release], nil
}

// ListedHandle names a selector that needs its parent at resolution.
func (v *versionHandles) ListedHandle(scope frontend.VersionScope, item core.RatingKey, release string) string {
	if scope.Protocol != v.protocol || item == 0 || release == "" || len(release) > 512 {
		return ""
	}
	return encodeVersionHandle(v.key, v.protocol, versionClaims{
		item: item, release: release, week: versionWeek(v.broker.deps.Now()), listed: true,
	})
}

// ResolveListed resolves an id ListedHandle derived for item: it matches the
// id against the projected choice first, then against current offers for
// this item.
func (v *versionHandles) ResolveListed(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, handle string) (frontend.VersionTarget, error) {
	handle = normalizeVersionHandle(handle)
	claims, err := v.liveVersionClaims(ctx, v.db, handle, item)
	if err != nil {
		return frontend.VersionTarget{}, err
	}
	return v.resolveListedClaims(ctx, scope, handle, claims)
}

func (v *versionHandles) resolveListedClaims(ctx context.Context, scope frontend.VersionScope, handle string, claims versionClaims) (frontend.VersionTarget, error) {
	item := claims.item
	if scope.Viewer != nil && !v.broker.isKindKey(item) {
		shown := v.broker.shownVersionOffer(v.protocol, scope.Viewer.ID, scope.Device.ID, handle)
		for _, selector := range []string{core.ExactVersionRelease(shown.ID, shown), shown.ID} {
			if selector == "" || !v.matchesVersion(handle, claims, selector) {
				continue
			}
			if _, _, err := v.authorizeVersionParent(ctx, scope, item); err != nil {
				return frontend.VersionTarget{}, err
			}
			return frontend.VersionTarget{Item: item, Release: selector}, nil
		}
		// A different node can reconstruct the same configured menu without
		// relying on another node's memories or a live release listing.
		if project := v.broker.deps.ProjectVersionSlots; project != nil {
			viewer, title, err := v.authorizeVersionParent(ctx, scope, item)
			if err != nil {
				return frontend.VersionTarget{}, err
			}
			caps := scope.Caps
			projectCtx := ctx
			if v.protocol == "vela" {
				projectCtx = core.WithLocalResponse(core.WithColdDetail(ctx, item))
			} else {
				caps.MaxBitrateKbps, caps.DefaultRemoteBitrate = 0, false
			}
			if versions, err := project(projectCtx, core.ResolveRequest{Title: title, Client: caps, User: viewer}, core.MaxVariants, v.protocol == "vela"); err == nil {
				for _, slot := range versions {
					if slot.Auto && v.protocol != "vela" {
						continue
					}
					for _, selector := range []string{core.ExactVersionRelease(slot.ID, slot), slot.ID} {
						if selector != "" && len(selector) <= 512 && v.matchesVersion(handle, claims, selector) {
							v.RememberVersionOffer(scope, handle, slot)
							return frontend.VersionTarget{Item: item, Release: selector}, nil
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
		if release == "" || len(release) > 512 || !v.matchesVersion(handle, claims, release) {
			continue
		}
		return frontend.VersionTarget{Item: item, Release: release}, nil
	}
	return frontend.VersionTarget{}, core.ErrNotFound
}

// resolveItemVersion resolves a handle within the title already authorized by
// the playback request. Stored-only callers revalidate source policy on open.
func (v *versionHandles) resolveItemVersion(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, handle string, storedOnly bool) (core.RatingKey, string, error) {
	handle = normalizeVersionHandle(handle)
	// A parent supplied by the playback request lets us open a listed ID.
	// Long tokens already authenticate the selector; compact ones still need
	// to match against the parent's candidates.
	if claims := v.versionClaims(handle); claims.listed && claims.item == item {
		if storedOnly && claims.release != "" {
			checked, err := v.liveVersionClaims(ctx, v.db, handle, item)
			return checked.item, checked.release, err
		}
		target, err := v.ResolveListed(ctx, scope, item, handle)
		if !compactVersionID(v.protocol) || !errors.Is(err, core.ErrNotFound) {
			return target.Item, target.Release, err
		}
	}
	if storedOnly {
		return v.lookupRow(ctx, scope, handle)
	}
	parent, release, err := v.resolveRecord(ctx, scope, handle)
	if v.protocol == "vela" && errors.Is(err, core.ErrNotFound) {
		target, listedErr := v.ResolveListed(ctx, scope, item, handle)
		return target.Item, target.Release, listedErr
	}
	return parent, release, err
}

// verifyResolvedVersion authenticates a release already resolved by the
// frontend. A compact handle can be checked directly with that selector even
// if the menu changed between resolution and the playback request.
func (v *versionHandles) verifyResolvedVersion(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, handle, release string) error {
	if scope.Protocol != v.protocol || scope.Viewer == nil || scope.Device.ID == "" || len(scope.Device.ID) > 512 {
		return core.ErrNotFound
	}
	handle = normalizeVersionHandle(handle)
	claims, err := v.liveVersionClaims(ctx, v.db, handle, item)
	if err == nil && v.matchesVersion(handle, claims, release) {
		return nil
	}
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	if len(handle) == 36 && handle == legacyVersionID(v.key, v.protocol, item, release) {
		parent, selector, _, err := v.lookupLegacyVersion(ctx, handle)
		if err == nil && parent == item && selector == release {
			return nil
		}
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	return core.ErrNotFound
}

func (v *versionHandles) ResolveListedPrefix(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, prefix string) (string, frontend.VersionTarget, error) {
	if len(prefix) != 8 || v.protocol != "jellyfin" || scope.Protocol != v.protocol ||
		!item.IsLocalFileKey() || !frontend.InfuseJellyfin(scope.Device.Client) {
		return "", frontend.VersionTarget{}, core.ErrNotFound
	}
	if _, err := hex.DecodeString(prefix); err != nil {
		return "", frontend.VersionTarget{}, core.ErrNotFound
	}
	_, offered, err := v.allowedOffers(ctx, scope, item)
	if err != nil {
		return "", frontend.VersionTarget{}, err
	}
	now := v.broker.deps.Now()
	var match, selected string
	for claims := (versionClaims{item: item, week: versionWeek(now), listed: true}); claims.live(now); claims.week-- {
		for release := range offered {
			if release == "" || len(release) > 512 {
				continue
			}
			claims.release = release
			for _, listed := range []bool{true, false} {
				claims.listed = listed
				handle := encodeVersionHandle(v.key, v.protocol, claims)
				if !strings.EqualFold(handle[:len(prefix)], prefix) {
					continue
				}
				if match != "" {
					return "", frontend.VersionTarget{}, core.ErrNotFound
				}
				match, selected = handle, release
			}
		}
	}
	if match == "" {
		return "", frontend.VersionTarget{}, core.ErrNotFound
	}
	if _, err := v.liveVersionClaims(ctx, v.db, match, item); err != nil {
		return "", frontend.VersionTarget{}, err
	}
	return match, frontend.VersionTarget{Item: item, Release: selected}, nil
}

func (v *versionHandles) Resolve(ctx context.Context, scope frontend.VersionScope, handle string) (frontend.VersionTarget, error) {
	item, release, err := v.resolveRecord(ctx, scope, handle)
	return frontend.VersionTarget{Item: item, Release: release}, err
}

// LookupStoredVersion maps a selection without opening a source. A miss
// means Resolve cannot find the selector either.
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
	claims, err := v.liveVersionClaims(ctx, v.db, handle, item)
	if err != nil {
		return frontend.VersionTarget{}, err
	}
	_, offered, err := v.allowedOffers(ctx, scope, item)
	if err != nil {
		return frontend.VersionTarget{}, err
	}
	for release := range offered {
		if v.matchesVersion(handle, claims, release) {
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
	if frontend.QuietIdentity(ctx) {
		viewer, err = v.broker.confirmPreview(ctx, viewer, caps, true)
	} else {
		viewer, err = v.broker.confirm(ctx, viewer, caps)
	}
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

// lookupRow identifies a selector. resolveRecord checks current eligibility
// before exposing it as an offered version.
func (v *versionHandles) lookupRow(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, string, error) {
	item, release, _, err := v.lookupStoredRow(ctx, scope, handle)
	return item, release, err
}

// lookupStoredRow resolves the selector without refreshing any persistent
// state. Only UUIDs issued by older nodes need a reverse lookup row.
func (v *versionHandles) lookupStoredRow(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, string, bool, error) {
	handle = normalizeVersionHandle(handle)
	if scope.Protocol != v.protocol || scope.Device.ID == "" || len(scope.Device.ID) > 512 || scope.Viewer == nil || handle == "" {
		return 0, "", false, core.ErrNotFound
	}
	if _, err := v.broker.viewer(ctx, scope.Viewer); err != nil {
		return 0, "", false, err
	}
	if !strings.HasPrefix(handle, versionTokenPrefix) && !compactVersionID(v.protocol) {
		return v.lookupLegacyVersion(ctx, handle)
	}
	claims := v.versionClaims(handle)
	if claims.item != 0 && !claims.listed {
		checked, err := v.liveVersionClaims(ctx, v.db, handle, claims.item)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return 0, "", false, err
		}
		if err == nil {
			if checked.release != "" {
				return checked.item, checked.release, false, nil
			}
			target, err := v.resolveListedClaims(ctx, scope, handle, checked)
			if err == nil {
				return target.Item, target.Release, false, nil
			}
			if !errors.Is(err, core.ErrNotFound) {
				return 0, "", false, err
			}
			if v.db != nil && !v.broker.isKindKey(checked.item) {
				release, err := v.publishedVersion(ctx, scope, handle, checked)
				if err != nil && !errors.Is(err, core.ErrNotFound) {
					return 0, "", false, err
				}
				if release != "" {
					return checked.item, release, false, nil
				}
			}
		}
	}
	if strings.HasPrefix(handle, versionTokenPrefix) {
		return 0, "", false, core.ErrNotFound
	}
	return v.lookupLegacyVersion(ctx, handle)
}

// A removed or reranked release can still have an existing published Part
// identity. Use its selector to recognize a stale UUID without retaining a
// MediaBrowser mapping. Opening the release still goes through admission.
func (v *versionHandles) publishedVersion(ctx context.Context, scope frontend.VersionScope, handle string, claims versionClaims) (string, error) {
	item := claims.item
	if _, _, err := v.authorizeVersionParent(ctx, scope, item); err != nil {
		return "", err
	}
	rows, err := v.db.QueryContext(ctx, `SELECT release_id FROM plex_release_parts WHERE rating_key=?`, item)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var release string
		if err := rows.Scan(&release); err != nil {
			return "", err
		}
		for _, selector := range []string{release, partids.ReleaseChoicePrefix + release} {
			if selector != "" && len(selector) <= 512 && v.matchesVersion(handle, claims, selector) {
				return selector, nil
			}
		}
	}
	return "", rows.Err()
}

func (v *versionHandles) versionClaims(handle string) versionClaims {
	if compactVersionID(v.protocol) {
		return compactVersionClaims(handle, v.broker.deps.Now())
	}
	return decodeVersionClaims(v.key, v.protocol, handle)
}

func (v *versionHandles) matchesVersion(handle string, claims versionClaims, release string) bool {
	if len(v.key) < 16 || release == "" || len(release) > 512 {
		return false
	}
	if claims.release != "" {
		return claims.release == release
	}
	claims.release = release
	return hmac.Equal([]byte(handle), []byte(encodeVersionHandle(v.key, v.protocol, claims)))
}

type versionRowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (v *versionHandles) liveVersionClaims(ctx context.Context, lookup versionRowReader, handle string, parent core.RatingKey) (versionClaims, error) {
	claims := v.versionClaims(handle)
	now := v.broker.deps.Now()
	if parent == 0 || claims.item != parent || !claims.live(now) {
		return versionClaims{}, core.ErrNotFound
	}
	if v.db != nil {
		var revoked int
		err := lookup.QueryRowContext(ctx, `SELECT 1 FROM sessions_version_revocations
			WHERE surface=? AND handle=? AND expires>?`, string(v.protocol), handle, now.Unix()).Scan(&revoked)
		switch {
		case err == nil:
			return versionClaims{}, core.ErrNotFound
		case !errors.Is(err, sql.ErrNoRows):
			return versionClaims{}, err
		}
	}
	return claims, nil
}

func (v *versionHandles) lookupLegacyVersion(ctx context.Context, handle string) (core.RatingKey, string, bool, error) {
	if v.db == nil {
		return 0, "", true, core.ErrNotFound
	}
	return v.readLegacyVersion(ctx, v.db, handle)
}

func (v *versionHandles) readLegacyVersion(ctx context.Context, lookup versionRowReader, handle string) (core.RatingKey, string, bool, error) {
	var item core.RatingKey
	var release string
	err := lookup.QueryRowContext(ctx, `SELECT item_id,release_id FROM sessions_version_ids
		WHERE handle=? AND surface=? AND seen_at>?`, handle, string(v.protocol), v.broker.deps.Now().Add(-versionLifetime).Unix()).Scan(&item, &release)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", true, core.ErrNotFound
	}
	if err != nil {
		return 0, "", false, err
	}
	if len(v.key) < 16 || legacyVersionID(v.key, v.protocol, item, release) != handle {
		return 0, "", false, core.ErrNotFound
	}
	return item, release, false, nil
}

// RevokeVersionHandle retires one exact ID on this surface. This host-side
// operation runs only on explicit retirement, never when listing or resolving.
func (v *versionHandles) RevokeVersionHandle(ctx context.Context, handle string) error {
	handle = normalizeVersionHandle(handle)
	if v.db == nil || handle == "" {
		return core.ErrNotFound
	}
	tx, err := v.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions_version_ids WHERE handle=? AND surface=?`, handle, string(v.protocol)); err != nil {
		return err
	}
	expires := v.broker.deps.Now().Add(versionLifetime).Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions_version_revocations(surface,handle,expires)
		VALUES(?,?,?) ON CONFLICT(surface,handle) DO UPDATE SET expires=excluded.expires
		WHERE sessions_version_revocations.expires<excluded.expires`, string(v.protocol), handle, expires); err != nil {
		return err
	}
	return tx.Commit()
}

// versionOfferSelector checks the version half of an offer at each admission
// boundary. The offer already supplies the parent, including for listed IDs.
func (v *versionHandles) versionOfferSelector(ctx context.Context, lookup versionRowReader, item core.RatingKey, handle string) (string, int64, error) {
	if strings.HasPrefix(handle, versionTokenPrefix) {
		claims, err := v.liveVersionClaims(ctx, lookup, handle, item)
		if err != nil {
			return "", 0, err
		}
		return claims.release, claims.expires().UnixMilli(), nil
	}
	parent, release, _, err := v.readLegacyVersion(ctx, lookup, handle)
	if err != nil {
		return "", 0, err
	}
	if parent != item {
		return "", 0, core.ErrNotFound
	}
	return release, 0, nil
}

func (v *versionHandles) MatchSession(ctx context.Context, scope frontend.VersionScope, handle, sessionID string) error {
	handle = normalizeVersionHandle(handle)
	if handle == "" || scope.Protocol != v.protocol {
		return core.ErrNotFound
	}
	s, _, err := v.broker.access(ctx, frontend.SessionAccess{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol}, sessionID)
	if err != nil {
		return err
	}
	// The plan already authorized this exact handle for the opened source.
	// Rechecking a catalogue offer here would break streams after reranking
	// or failover. Kind playback still revalidates its source-specific offer.
	if s.versionHandle != handle {
		return core.ErrNotFound
	}
	if v.broker.isKindKey(s.public.Item) {
		if item, _, err := v.resolveItemVersion(ctx, scope, s.public.Item, handle, false); err != nil || item != s.public.Item {
			return core.ErrNotFound
		}
	}
	ps, ok := v.broker.deps.Playback.Session(s.playID)
	// An Auto entry may already have failed over to another release.
	if !ok || ps == nil || ps.Resolution == nil || (ps.Resolution.Release.ID != s.exactRelease && !s.autoRelease) {
		return core.ErrNotAvailable
	}
	return nil
}

func normalizeVersionHandle(handle string) string {
	if strings.HasPrefix(handle, versionTokenPrefix) {
		return normalizeVersionToken(handle)
	}
	return normalizeVersionUUID(handle)
}

func normalizeVersionUUID(handle string) string {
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
	return versionUUID(id)
}
