package sessions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

const sourceOfferNamespace = "sessions.source-offer"
const sourceOfferTTL = time.Hour
const maxSourceOffers = 8192
const maxSourceOfferID int64 = 1<<53 - 1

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

// siloOfferID allocates a bounded random wire identifier, distinct from the
// durable offer ID. The admission lock serializes allocation across nodes.
func siloOfferID(ctx context.Context, tx *sql.Tx, offerID int64) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM silo_source_offer_ids WHERE offer_id=?`, offerID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	for attempt := 0; attempt < 32; attempt++ {
		n, err := rand.Int(rand.Reader, big.NewInt((1<<30)-1))
		if err != nil {
			return 0, err
		}
		id = n.Int64() + 1
		result, err := tx.ExecContext(ctx, `INSERT INTO silo_source_offer_ids(id,offer_id) VALUES(?,?) ON CONFLICT DO NOTHING`, id, offerID)
		if err != nil {
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if count == 1 {
			return id, nil
		}
	}
	return 0, core.ErrNotAvailable
}

func NewSourceOffers(db *sql.DB, b *Broker, protocol frontend.Protocol) (frontend.SourceOffers, error) {
	if db == nil || b == nil || protocol == "" {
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
	if !s.broker.permitted(viewer, scope.Caps) {
		return scope, core.ErrUnauthorized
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

func (s *sourceOffers) selector(ctx context.Context, tx *sql.Tx, scope frontend.VersionScope, target frontend.SourceOfferTarget, allowed map[string]bool, validateOffer bool) (offerSelector, int64, error) {
	until := s.broker.deps.Now().Add(sourceOfferTTL).UnixMilli()
	now := s.broker.deps.Now().UnixMilli()
	if (target.VersionHandle == "") == (target.DetailSource == "") {
		return offerSelector{}, 0, core.ErrNotFound
	}
	kind, reference, revision := "version", normalizeVersionHandle(target.VersionHandle), ""
	var item, expires int64
	var lookup interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	} = tx
	if s.localOffers() {
		// A queued selector can commit after the offer's quota snapshot
		// starts. Use the latest committed selector if it left the queue.
		lookup = s.db
	}
	if target.DetailSource != "" {
		kind, reference, revision = "detail", normalizeVersionHandle(target.DetailSource), target.ETag
		if reference == "" || revision == "" || len(revision) > 512 || target.ListedRelease != "" {
			return offerSelector{}, 0, core.ErrNotFound
		}
		query := `SELECT item_id,expires FROM sessions_detail_sources WHERE handle=? AND viewer_id=? AND surface=? AND device_id=? AND revision=? AND expires>?`
		if store.DialectOf(s.db) == store.Postgres {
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
	} else {
		if reference == "" || target.ETag != "" {
			return offerSelector{}, 0, core.ErrNotFound
		}
		var release string
		queued := false
		if q := s.broker.versionWrites; q != nil {
			if pending, ok := q.Pending(reference); ok && pending.surface == s.protocol {
				item, release, queued = int64(pending.item), pending.release, true
			}
		}
		if !queued {
			err := lookup.QueryRowContext(ctx, `SELECT item_id,release_id FROM sessions_version_ids WHERE handle=? AND surface=?`, reference, string(s.protocol)).Scan(&item, &release)
			if err != nil {
				return offerSelector{}, 0, offerLookupError(err)
			}
		}
		// Version ids do not expire; the offer's own TTL bounds it.
		expires = until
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
			// A version reference starts with a normalized UUID. Include the
			// advertised release in its identity so reranking issues a new ID
			// and leaves the previous offer usable until it expires.
			reference += "|" + target.ListedRelease
		}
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
			handles := &versionHandles{db: s.db, broker: s.broker, protocol: s.protocol}
			_, allowed, err = handles.allowedOffers(ctx, scope, item)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	if s.localOffers() {
		return s.issueLocal(ctx, scope, targets, allowed)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = store.LockKey(ctx, store.DialectOf(s.db), tx, "sessions:source-offer-admission"); err != nil {
		return nil, err
	}
	hs := s.headerScope(scope)
	if err = capability.LockHeaderScopeInTx(ctx, s.db, tx, hs); err != nil {
		return nil, err
	}
	now := s.broker.deps.Now().UnixMilli()
	// Expired offers cannot be resolved. The existing maintenance pass
	// retires their durable rows; admission charges only live offers.
	limits := s.limits
	limits.LiveAfterMillis = now
	result := make([]frontend.SourceOffer, 0, len(targets))
	for _, target := range targets {
		selector, expires, err := s.selector(ctx, tx, scope, target, allowed, true)
		if err != nil {
			return nil, err
		}
		var id int64
		var digest string
		err = tx.QueryRowContext(ctx, `SELECT o.id,h.digest FROM sessions_source_offers o JOIN capability_headers h ON h.namespace=o.namespace AND h.digest=o.digest WHERE o.item_id=? AND o.kind=? AND o.reference=? AND o.revision=? AND h.viewer_id=? AND h.surface=? AND h.device_id=? AND h.expires>?`, int64(item), selector.kind, selector.reference, selector.revision, scope.Viewer.ID, string(s.protocol), scope.Device.ID, now).Scan(&id, &digest)
		if err == nil {
			renewed, renewErr := capability.RenewHeaderInTx(ctx, s.db, tx, capability.Header{HeaderScope: hs, Digest: digest, ExpiresMillis: expires}, now)
			if renewErr != nil {
				return nil, renewErr
			}
			if !renewed {
				return nil, frontend.ErrSourceGone
			}
		} else if errors.Is(err, sql.ErrNoRows) {
			var count int
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_headers WHERE namespace=? AND expires>?`, sourceOfferNamespace, now).Scan(&count); err != nil {
				return nil, err
			}
			if count >= s.maxTotal {
				return nil, &capability.CapacityError{Domain: "source-offer", Scope: "source-offers"}
			}
			token, tokenErr := randomUUID()
			if tokenErr != nil {
				return nil, tokenErr
			}
			sum := sha256.Sum256([]byte(token))
			digest = hex.EncodeToString(sum[:])
			if err = capability.AdmitHeadersInTx(ctx, s.db, tx, []capability.Header{{HeaderScope: hs, Digest: digest, ExpiresMillis: expires}}, limits); err != nil {
				return nil, err
			}
			err = tx.QueryRowContext(ctx, `INSERT INTO sessions_source_offers(namespace,digest,item_id,kind,reference,revision) VALUES(?,?,?,?,?,?) RETURNING id`, sourceOfferNamespace, digest, int64(item), selector.kind, selector.reference, selector.revision).Scan(&id)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
		if id <= 1<<31-1 || id > maxSourceOfferID {
			return nil, core.ErrNotAvailable
		}
		if s.protocol == frontend.Protocol("silo") {
			id, err = siloOfferID(ctx, tx, id)
			if err != nil {
				return nil, err
			}
		}
		resolved := frontend.SourceOfferTarget{Item: item}
		if selector.kind == "detail" {
			resolved.DetailSource, resolved.ETag = selector.reference, selector.revision
		} else {
			resolved.VersionHandle, resolved.ListedRelease, resolved.LogicalAuto = parseSourceOfferVersionReference(selector.reference)
		}
		result = append(result, frontend.SourceOffer{ID: strconv.FormatInt(id, 10), ExpiresAt: time.UnixMilli(expires).UTC(), Target: resolved})
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *sourceOffers) read(ctx context.Context, scope frontend.VersionScope, id string) (frontend.SourceOffer, capability.Header, error) {
	if s.localOffers() {
		if pending, found := s.broker.sourceOfferWrites.Pending(id); found {
			if pending.revoke || scope.Protocol != s.protocol || scope.Viewer == nil ||
				pending.header.HeaderScope != s.headerScope(scope) ||
				pending.header.ExpiresMillis <= s.broker.deps.Now().UnixMilli() {
				return frontend.SourceOffer{}, capability.Header{}, frontend.ErrSourceGone
			}
			return pending.offer(), pending.header, nil
		}
	}
	var out frontend.SourceOffer
	var h capability.Header
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || strconv.FormatInt(n, 10) != id || (s.protocol == frontend.Protocol("silo") && (n <= 0 || n >= 1<<30)) || (s.protocol != frontend.Protocol("silo") && (n <= 1<<31-1 || n > maxSourceOfferID)) {
		return out, h, frontend.ErrSourceGone
	}
	if s.protocol == frontend.Protocol("silo") {
		if err = s.db.QueryRowContext(ctx, `SELECT offer_id FROM silo_source_offer_ids WHERE id=?`, n).Scan(&n); err != nil {
			return out, h, offerLookupError(err)
		}
	}
	if scope.Protocol != s.protocol || scope.Viewer == nil || scope.Device.ID == "" {
		return out, h, core.ErrNotFound
	}
	var item, expires int64
	var kind, reference, revision string
	h.HeaderScope = s.headerScope(scope)
	err = s.db.QueryRowContext(ctx, `SELECT o.item_id,o.kind,o.reference,o.revision,h.digest,h.expires FROM sessions_source_offers o JOIN capability_headers h ON h.namespace=o.namespace AND h.digest=o.digest WHERE o.id=? AND h.viewer_id=? AND h.surface=? AND h.device_id=? AND h.expires>?`, n, scope.Viewer.ID, string(s.protocol), scope.Device.ID, s.broker.deps.Now().UnixMilli()).Scan(&item, &kind, &reference, &revision, &h.Digest, &expires)
	if err != nil {
		return out, h, offerLookupError(err)
	}
	out.ID, out.ExpiresAt, out.Target.Item = id, time.UnixMilli(expires).UTC(), core.RatingKey(item)
	h.ExpiresMillis = expires
	if kind == "detail" {
		out.Target.DetailSource, out.Target.ETag = reference, revision
	} else if kind == "version" {
		out.Target.VersionHandle, out.Target.ListedRelease, out.Target.LogicalAuto = parseSourceOfferVersionReference(reference)
	} else {
		return frontend.SourceOffer{}, h, frontend.ErrSourceGone
	}
	return out, h, nil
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
		h := &versionHandles{db: s.db, broker: s.broker, protocol: s.protocol}
		_, allowed, err = h.allowedOffers(ctx, scope, out.Target.Item)
		if err != nil {
			return frontend.SourceOffer{}, err
		}
	}
	// The selector and revocation checks are reads. SQLite's default
	// transaction mode would acquire the writer for them.
	opts := &sql.TxOptions{ReadOnly: store.DialectOf(s.db) == store.SQLite}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return frontend.SourceOffer{}, err
	}
	defer tx.Rollback()
	if _, _, err = s.selector(ctx, tx, scope, out.Target, allowed, validateOffer); err != nil {
		return frontend.SourceOffer{}, err
	}
	if s.localOffers() {
		if pending, found := s.broker.sourceOfferWrites.Pending(id); found {
			if pending.revoke || pending.header.Digest != header.Digest ||
				pending.header.ExpiresMillis <= s.broker.deps.Now().UnixMilli() {
				return frontend.SourceOffer{}, frontend.ErrSourceGone
			}
			return out, nil
		}
		// The pending offer may have committed after this read transaction's
		// snapshot. Recheck using a fresh read, including any queued revocation.
		if err = tx.Commit(); err != nil {
			return frontend.SourceOffer{}, err
		}
		_, current, err := s.read(ctx, scope, id)
		if err != nil {
			return frontend.SourceOffer{}, err
		}
		if current.Digest != header.Digest {
			return frontend.SourceOffer{}, frontend.ErrSourceGone
		}
		return out, nil
	}
	// Recheck header revocation after policy/selector lookup before publishing.
	var live int
	number, _ := strconv.ParseInt(id, 10, 64)
	if s.protocol == frontend.Protocol("silo") {
		if err = tx.QueryRowContext(ctx, `SELECT offer_id FROM silo_source_offer_ids WHERE id=?`, number).Scan(&number); err != nil {
			return frontend.SourceOffer{}, offerLookupError(err)
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM capability_headers WHERE namespace=? AND digest=? AND digest=(SELECT digest FROM sessions_source_offers WHERE id=?) AND viewer_id=? AND surface=? AND device_id=? AND expires>?`, sourceOfferNamespace, header.Digest, number, scope.Viewer.ID, string(s.protocol), scope.Device.ID, s.broker.deps.Now().UnixMilli()).Scan(&live)
	if err != nil {
		return frontend.SourceOffer{}, offerLookupError(err)
	}
	if err = tx.Commit(); err != nil {
		return frontend.SourceOffer{}, err
	}
	return out, nil
}

func (s *sourceOffers) Revoke(ctx context.Context, scope frontend.VersionScope, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	viewer, err := s.broker.viewer(ctx, scope.Viewer)
	if err != nil {
		return err
	}
	scope.Viewer = viewer
	if s.localOffers() {
		s.broker.sourceOfferMu.Lock()
		defer s.broker.sourceOfferMu.Unlock()
	}
	_, header, err := s.read(ctx, scope, id)
	if err != nil {
		return err
	}
	if s.localOffers() {
		if !s.broker.sourceOfferWrites.Enqueue(id, sourceOfferWrite{wire: id, header: header, revoke: true, cutoff: s.broker.deps.Now().UnixMilli()}) {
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
