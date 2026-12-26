package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/store"
)

const sourceOfferNamespace = "sessions.source-offer"
const sourceOfferRevocationNamespace = "sessions.source-offer-revoked"
const sourceOfferTTL = time.Hour
const sourceOfferTokenPrefix = "so1_"

type sourceOffers struct {
	db       *sql.DB
	broker   *Broker
	protocol frontend.Protocol
	limits   capability.Limits
	maxTotal int
}

type offerSelector struct{ kind, reference, revision string }

func parseSourceOfferVersionReference(reference string) (handle, listed string, logicalAuto bool) {
	parts := strings.Split(reference, "|")
	handle = parts[0]
	if len(parts) > 1 {
		listed = parts[1]
	}
	if len(parts) > 2 && parts[2] == "auto" {
		logicalAuto = true
	}
	return handle, listed, logicalAuto
}

type sourceOfferClaims struct {
	Target  frontend.SourceOfferTarget
	Expires int64
}

func NewSourceOffers(db *sql.DB, b *Broker, protocol frontend.Protocol) (frontend.SourceOffers, error) {
	if db == nil || b == nil || protocol != "silo" || len(b.versionHandles(protocol).key) < 16 {
		return nil, errors.New("sessions: missing source offer dependency")
	}
	return &sourceOffers{db: db, broker: b, protocol: protocol, limits: capability.Limits{PerScope: 256, PerShard: 4096}, maxTotal: maxSourceOffers}, nil
}

func (s *sourceOffers) authorize(ctx context.Context, scope frontend.VersionScope, item core.RatingKey) (frontend.VersionScope, error) {
	if scope.Protocol != s.protocol || scope.Device.ID == "" || len(scope.Device.ID) > 512 || item == 0 {
		return scope, core.ErrNotFound
	}
	viewer, err := s.broker.viewer(ctx, scope.Viewer)
	if err != nil {
		return scope, err
	}
	scope.Viewer = viewer
	scope.Caps.Protocol = s.protocol
	scope.Caps.ClientID = clientKey(s.protocol, scope.Device)
	if err := s.broker.playbackAccess(viewer, scope.Caps); err != nil {
		return scope, err
	}
	lookup := s.broker.deps.MediaLookup
	if lookup == nil {
		lookup = s.broker.deps.Lookup
	}
	title, err := lookup(core.WithLiveApp(ctx, string(scope.Protocol)), viewer, scope.Device, item)
	if err != nil || title == nil || title.Key != item || title.Type == core.TypeShow || title.Type == core.TypeSeason || s.broker.titleUnreleased(ctx, title) {
		return scope, core.ErrNotFound
	}
	return scope, nil
}

func (s *sourceOffers) headerScope(scope frontend.VersionScope) capability.HeaderScope {
	return capability.HeaderScope{Namespace: sourceOfferNamespace, ViewerID: scope.Viewer.ID, Surface: string(s.protocol), DeviceID: scope.Device.ID}
}

func (s *sourceOffers) selector(ctx context.Context, scope frontend.VersionScope, target frontend.SourceOfferTarget, allowed map[string]bool, validateOffer bool) (offerSelector, int64, error) {
	return s.selectOffer(ctx, nil, scope, target, allowed, validateOffer)
}

func (s *sourceOffers) selectOffer(ctx context.Context, tx *sql.Tx, scope frontend.VersionScope, target frontend.SourceOfferTarget, allowed map[string]bool, validateOffer bool) (offerSelector, int64, error) {
	until := s.broker.deps.Now().Add(sourceOfferTTL).UnixMilli()
	now := s.broker.deps.Now().UnixMilli()
	if (target.VersionHandle == "") == (target.DetailSource == "") {
		return offerSelector{}, 0, core.ErrNotFound
	}
	kind, reference, revision := "version", normalizeVersionHandle(target.VersionHandle), ""
	var item, expires int64
	var lookup versionRowReader = s.db
	if tx != nil && !s.localOffers() {
		lookup = tx
	}
	if target.DetailSource != "" {
		kind, reference, revision = "detail", normalizeDetailSource(target.DetailSource), target.ETag
		if reference == "" || revision == "" || len(revision) > 512 || target.ListedRelease != "" || target.EstimatedAudio != "" {
			return offerSelector{}, 0, core.ErrNotFound
		}
		if strings.HasPrefix(reference, detailSourceTokenPrefix) {
			claims, err := s.broker.openDetailSourceToken(scope, reference)
			if err != nil {
				return offerSelector{}, 0, err
			}
			if claims.Revision != revision {
				return offerSelector{}, 0, frontend.ErrSourceGone
			}
			item, expires = int64(claims.Item), claims.Expires
		} else {
			query := `SELECT item_id,expires FROM sessions_detail_sources WHERE handle=? AND viewer_id=? AND surface=? AND device_id=? AND revision=? AND expires>?`
			if tx != nil && !s.localOffers() && store.DialectOf(s.db) == store.Postgres {
				query += ` FOR SHARE`
			}
			if p, pending := s.broker.pendingDetailSource(reference, scope.Viewer.ID, s.protocol, scope.Device.ID); pending && p.revision == revision && p.expires > now {
				item, expires = int64(p.item), p.expires
			} else {
				err := lookup.QueryRowContext(ctx, query, reference, scope.Viewer.ID, string(s.protocol), scope.Device.ID, revision, now).Scan(&item, &expires)
				if err != nil {
					return offerSelector{}, 0, offerLookupError(err)
				}
			}
		}
	} else {
		if reference == "" || target.ETag != "" {
			return offerSelector{}, 0, core.ErrNotFound
		}
		handles := s.broker.versionHandles(s.protocol)
		handles.db = s.db
		release, versionExpires, err := handles.versionOfferSelector(ctx, lookup, target.Item, reference)
		if errors.Is(err, core.ErrNotFound) {
			return offerSelector{}, 0, frontend.ErrSourceGone
		}
		if err != nil {
			return offerSelector{}, 0, err
		}
		listed := ""
		item, expires = int64(target.Item), until
		if versionExpires != 0 {
			expires = min(expires, versionExpires)
		}
		if validateOffer && !allowed[release] {
			// A concrete release shown for a slot stays resolvable under its
			// scoped offer grant even after the slot menu reranks; admission
			// still rechecks policy and exact-source availability at Plan.
			if scope.Viewer == nil || s.broker.shownVersionOffer(s.protocol, scope.Viewer.ID, scope.Device.ID, reference).Release.ID != release {
				return offerSelector{}, 0, core.ErrNotFound
			}
		}
		if target.ListedRelease != "" {
			if s.protocol != "silo" || len(target.ListedRelease) > 512 || core.IsAutoVersionSelector(target.ListedRelease) || core.IsExplicitVersionSlotSelector(target.ListedRelease) {
				return offerSelector{}, 0, core.ErrNotFound
			}
			// Include the advertised release in the identity so reranking issues a new ID
			// and leaves the previous offer usable until it expires.
			listed = "|" + target.ListedRelease
		}
		// The audio list is part of the identity too: once the version is
		// probed it gets a new ID, and the previous one keeps its meaning.
		if target.EstimatedAudio != "" {
			if !validEstimatedAudio(target.EstimatedAudio) {
				return offerSelector{}, 0, core.ErrNotFound
			}
			reference += "~" + target.EstimatedAudio
		}
		reference += listed
		if target.LogicalAuto {
			if s.protocol != "silo" {
				return offerSelector{}, 0, core.ErrNotFound
			}
			if target.ListedRelease == "" {
				reference += "|"
			}
			reference += "|auto"
		}
	}
	if core.RatingKey(item) != target.Item {
		return offerSelector{}, 0, core.ErrNotFound
	}
	return offerSelector{kind, reference, revision}, min(until, expires), nil
}

func offerLookupError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return frontend.ErrSourceGone
	}
	return err
}

func (s *sourceOffers) Issue(ctx context.Context, scope frontend.VersionScope, target frontend.SourceOfferTarget) (frontend.SourceOffer, error) {
	offers, err := s.IssueBatch(ctx, scope, []frontend.SourceOfferTarget{target})
	if err != nil {
		return frontend.SourceOffer{}, err
	}
	return offers[0], nil
}

func (s *sourceOffers) IssueBatch(ctx context.Context, scope frontend.VersionScope, targets []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if len(targets) == 0 || len(targets) > 128 {
		return nil, core.ErrNotAvailable
	}
	item := targets[0].Item
	for _, target := range targets {
		if target.Item != item {
			return nil, core.ErrNotFound
		}
	}
	scope, err := s.authorize(ctx, scope, item)
	if err != nil {
		return nil, err
	}
	var allowed map[string]bool
	for _, target := range targets {
		if target.VersionHandle != "" {
			handles := s.broker.versionHandles(s.protocol)
			_, allowed, err = handles.allowedOffers(frontend.WithQuietIdentity(ctx), scope, item)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	return s.issueAuthorizedBatch(ctx, scope, item, targets, allowed)
}

func (s *sourceOffers) IssueListedSourceOffers(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, versions []frontend.Version) ([]frontend.Version, []frontend.SourceOffer, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if len(versions) == 0 || len(versions) > 128 {
		return nil, nil, core.ErrNotAvailable
	}
	handles := s.broker.versionHandles(s.protocol)
	_, allowed, err := handles.allowedOffers(frontend.WithQuietIdentity(ctx), scope, item)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	kept := make([]frontend.Version, 0, len(versions))
	targets := make([]frontend.SourceOfferTarget, 0, len(versions))
	week := versionWeek(s.broker.deps.Now())
	for _, version := range versions {
		if version.ID == "" || len(version.ID) > 512 || !allowed[version.ID] {
			continue
		}
		target := frontend.SourceOfferTarget{Item: item,
			VersionHandle:  encodeVersionHandle(handles.key, s.protocol, versionClaims{item: item, release: version.ID, week: week}),
			EstimatedAudio: frontend.EstimatedAudioLanguages(version.Media)}
		if version.ReleaseID != version.ID && !strings.HasPrefix(version.ReleaseID, frontend.VersionSelectorPrefix) {
			target.ListedRelease = version.ReleaseID
		}
		targets = append(targets, target)
		kept = append(kept, version)
	}
	if len(targets) == 0 {
		return nil, nil, nil
	}
	scope, err = s.authorize(ctx, scope, item)
	if err != nil {
		return nil, nil, err
	}
	offers, err := s.issueAuthorizedBatch(ctx, scope, item, targets, allowed)
	if err != nil {
		return nil, nil, err
	}
	return kept, offers, nil
}

func (s *sourceOffers) issueAuthorizedBatch(ctx context.Context, scope frontend.VersionScope, item core.RatingKey, targets []frontend.SourceOfferTarget, allowed map[string]bool) ([]frontend.SourceOffer, error) {
	if frontend.LegacySourceOffers(ctx) {
		return s.issueLegacy(ctx, scope, targets, allowed)
	}
	// Batch validation is all-or-nothing. The batch limit bounds request work
	// and there are no stored live offers to allocate or quota.
	result := make([]frontend.SourceOffer, 0, len(targets))
	issued := make(map[frontend.SourceOfferTarget]frontend.SourceOffer, len(targets))
	for _, target := range targets {
		selector, expires, err := s.selector(ctx, scope, target, allowed, true)
		if err != nil {
			return nil, err
		}
		target = selector.target(item)
		if previous, ok := issued[target]; ok {
			result = append(result, previous)
			continue
		}
		id, err := sealSourceToken(s.broker.versionHandles(s.protocol).key, sourceOfferTokenPrefix, scope, sourceOfferClaims{Target: target, Expires: expires})
		if err != nil {
			return nil, err
		}
		offer := frontend.SourceOffer{ID: id, Target: target, ExpiresAt: time.UnixMilli(expires).UTC()}
		issued[target] = offer
		result = append(result, offer)
	}
	return result, nil
}

func (s offerSelector) target(item core.RatingKey) frontend.SourceOfferTarget {
	out := frontend.SourceOfferTarget{Item: item}
	if s.kind == "detail" {
		out.DetailSource, out.ETag = s.reference, s.revision
	} else {
		var version string
		version, out.ListedRelease, _ = strings.Cut(s.reference, "|")
		if listed, rest, ok := strings.Cut(out.ListedRelease, "|"); ok && rest == "auto" {
			out.ListedRelease, out.LogicalAuto = listed, true
		}
		out.VersionHandle, out.EstimatedAudio, _ = strings.Cut(version, "~")
	}
	return out
}

func validEstimatedAudio(languages string) bool {
	if len(languages) > 512 {
		return false
	}
	for _, language := range strings.Split(languages, ",") {
		if language == "" || langtag.CanonicalBCP47(language) != language {
			return false
		}
	}
	return true
}

func sourceOfferDigest(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// read accepts existing numeric IDs for the remainder of their lifetime.
func (s *sourceOffers) read(ctx context.Context, scope frontend.VersionScope, id string) (frontend.SourceOffer, capability.Header, error) {
	var out frontend.SourceOffer
	var header capability.Header
	if scope.Protocol != s.protocol || scope.Viewer == nil || scope.Device.ID == "" || len(scope.Device.ID) > 512 {
		return out, header, core.ErrNotFound
	}
	now := s.broker.deps.Now().UnixMilli()
	if strings.HasPrefix(id, sourceOfferTokenPrefix) {
		var claims sourceOfferClaims
		if !openSourceToken(s.broker.versionHandles(s.protocol).key, sourceOfferTokenPrefix, scope, id, &claims) ||
			!claims.Target.Item.Valid() || claims.Expires <= now {
			return out, header, frontend.ErrSourceGone
		}
		var revoked bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capability_headers WHERE namespace=? AND digest=?)`,
			sourceOfferRevocationNamespace, sourceOfferDigest(id)).Scan(&revoked); err != nil {
			return out, header, err
		}
		if revoked {
			return out, header, frontend.ErrSourceGone
		}
		return frontend.SourceOffer{ID: id, Target: claims.Target, ExpiresAt: time.UnixMilli(claims.Expires).UTC()}, header, nil
	}
	if s.localOffers() {
		if pending, found := s.broker.sourceOfferWrites.Pending(id); found {
			if pending.revoke || pending.header.HeaderScope != s.headerScope(scope) || pending.header.ExpiresMillis <= now {
				return out, header, frontend.ErrSourceGone
			}
			return pending.offer(), pending.header, nil
		}
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || n >= 1<<30 || strconv.FormatInt(n, 10) != id {
		return out, header, frontend.ErrSourceGone
	}
	var item int64
	var selector offerSelector
	header.HeaderScope = s.headerScope(scope)
	err = s.db.QueryRowContext(ctx, `SELECT o.item_id,o.kind,o.reference,o.revision,h.digest,h.expires
		FROM silo_source_offer_ids w JOIN sessions_source_offers o ON o.id=w.offer_id
		JOIN capability_headers h ON h.namespace=o.namespace AND h.digest=o.digest
		WHERE w.id=? AND h.viewer_id=? AND h.surface=? AND h.device_id=? AND h.expires>?`,
		n, scope.Viewer.ID, string(s.protocol), scope.Device.ID, now).
		Scan(&item, &selector.kind, &selector.reference, &selector.revision, &header.Digest, &header.ExpiresMillis)
	if err != nil {
		return out, header, offerLookupError(err)
	}
	return frontend.SourceOffer{ID: id, Target: selector.target(core.RatingKey(item)), ExpiresAt: time.UnixMilli(header.ExpiresMillis).UTC()}, header, nil
}

func (s *sourceOffers) Resolve(ctx context.Context, scope frontend.VersionScope, id string) (frontend.SourceOffer, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	viewer, err := s.broker.viewer(ctx, scope.Viewer)
	if err != nil {
		return frontend.SourceOffer{}, err
	}
	scope.Viewer = viewer
	out, header, err := s.read(ctx, scope, id)
	if err != nil {
		return out, err
	}
	scope, err = s.authorize(ctx, scope, out.Target.Item)
	if err != nil {
		return frontend.SourceOffer{}, err
	}
	// Catalogue playback can recover a stale version through source admission.
	// Plugin and personal local sources still require their current offer.
	validateOffer := out.Target.VersionHandle != "" && s.broker.isKindKey(out.Target.Item)
	var allowed map[string]bool
	if validateOffer {
		h := s.broker.versionHandles(s.protocol)
		_, allowed, err = h.allowedOffers(frontend.WithQuietIdentity(ctx), scope, out.Target.Item)
		if err != nil {
			return frontend.SourceOffer{}, err
		}
	}
	if _, _, err = s.selector(ctx, scope, out.Target, allowed, validateOffer); err != nil {
		return frontend.SourceOffer{}, err
	}
	// Recheck expiry and revocation after the policy/selector lookup. The
	// legacy digest also fences replacement of a numeric ID by an older node.
	current, currentHeader, err := s.read(ctx, scope, id)
	if err != nil {
		return frontend.SourceOffer{}, err
	}
	if currentHeader.Digest != header.Digest || current.Target != out.Target {
		return frontend.SourceOffer{}, frontend.ErrSourceGone
	}
	return current, nil
}

func (s *sourceOffers) Revoke(ctx context.Context, scope frontend.VersionScope, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	viewer, err := s.broker.viewer(ctx, scope.Viewer)
	if err != nil {
		return err
	}
	scope.Viewer = viewer
	legacyLocal := !strings.HasPrefix(id, sourceOfferTokenPrefix) && s.localOffers()
	if legacyLocal {
		s.broker.sourceOfferMu.Lock()
		defer s.broker.sourceOfferMu.Unlock()
	}
	out, header, err := s.read(ctx, scope, id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(id, sourceOfferTokenPrefix) {
		res, err := s.db.ExecContext(ctx, `INSERT INTO capability_headers(namespace,digest,shard,viewer_id,surface,device_id,expires)
			VALUES(?,?,0,?,?,?,?) ON CONFLICT DO NOTHING`, sourceOfferRevocationNamespace, sourceOfferDigest(id),
			viewer.ID, string(s.protocol), scope.Device.ID, out.ExpiresAt.UnixMilli())
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err == nil && count == 0 {
			return frontend.ErrSourceGone
		}
		return err
	}
	if legacyLocal {
		if !s.broker.sourceOfferWrites.Enqueue(id, sourceOfferWrite{
			wire: id, header: header, revoke: true, cutoff: s.broker.deps.Now().UnixMilli(),
		}) {
			return core.ErrNotAvailable
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	removed, err := capability.ConsumeHeaderInTx(ctx, s.db, tx, header, s.broker.deps.Now().UnixMilli())
	if err != nil {
		return err
	}
	if !removed {
		return frontend.ErrSourceGone
	}
	return tx.Commit()
}

// playbackAccess applies the viewer's playback access rules with a specific
// refusal reason.
func (b *Broker) playbackAccess(v *core.Viewer, caps core.ClientCaps) error {
	at := b.deps.Now()
	if b.deps.PlaybackAccessError != nil {
		return b.deps.PlaybackAccessError(v, caps.Remote, at)
	}
	if b.deps.CanPlay != nil && !b.deps.CanPlay(v, caps.Remote, at) {
		return core.PlaybackPolicyDenied
	}
	return nil
}
