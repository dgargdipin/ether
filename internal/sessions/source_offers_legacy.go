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
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

const maxSourceOffers = 8192
const maxSourceOfferID int64 = 1<<53 - 1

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

// issueLegacy is required by Silo clients that only accept positive Int32
// file IDs. Those clients return no companion value with a selected ID.
func (s *sourceOffers) issueLegacy(ctx context.Context, scope frontend.VersionScope, targets []frontend.SourceOfferTarget, allowed map[string]bool) ([]frontend.SourceOffer, error) {
	item := targets[0].Item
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
		selector, expires, err := s.selectOffer(ctx, tx, scope, target, allowed, true)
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
		id, err = siloOfferID(ctx, tx, id)
		if err != nil {
			return nil, err
		}

		result = append(result, frontend.SourceOffer{ID: strconv.FormatInt(id, 10), ExpiresAt: time.UnixMilli(expires).UTC(), Target: selector.target(item)})
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}
