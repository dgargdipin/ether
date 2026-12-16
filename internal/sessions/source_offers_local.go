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
)

type sourceOfferWrite struct {
	wire     string
	item     core.RatingKey
	selector offerSelector
	header   capability.Header
	cutoff   int64
	limits   capability.Limits
	create   bool
	revoke   bool
}

func (w sourceOfferWrite) offer() frontend.SourceOffer {
	target := frontend.SourceOfferTarget{Item: w.item}
	if w.selector.kind == "detail" {
		target.DetailSource, target.ETag = w.selector.reference, w.selector.revision
	} else {
		target.VersionHandle, target.ListedRelease, target.LogicalAuto = parseSourceOfferVersionReference(w.selector.reference)
	}
	return frontend.SourceOffer{ID: w.wire, Target: target, ExpiresAt: time.UnixMilli(w.header.ExpiresMillis).UTC()}
}

func (s *sourceOffers) localOffers() bool {
	return s.broker.sourceOfferWrites != nil && s.db == s.broker.deps.DB && s.protocol == "silo"
}

func (s *sourceOffers) issueLocal(ctx context.Context, scope frontend.VersionScope, targets []frontend.SourceOfferTarget, allowed map[string]bool) ([]frontend.SourceOffer, error) {
	// Serialize local admissions, with a read-only snapshot of durable
	// reservations and an overlay of the writes that can still be in flight.
	b := s.broker
	b.sourceOfferMu.Lock()
	defer b.sourceOfferMu.Unlock()
	queue := b.sourceOfferWrites
	pending := queue.PendingValues()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := b.deps.Now().UnixMilli()
	hs := s.headerScope(scope)
	item := targets[0].Item
	reserved := make(map[string]sourceOfferWrite, len(pending)+len(targets))
	bySelector := make(map[offerSelector]sourceOfferWrite, len(targets))
	for _, w := range pending {
		reserved[w.wire] = w
		if !w.revoke && w.item == item && w.header.HeaderScope == hs && w.header.ExpiresMillis > now {
			bySelector[w.selector] = w
		}
	}
	result := make([]frontend.SourceOffer, 0, len(targets))
	writes := make(map[string]sourceOfferWrite, len(targets))
	newOffers := 0
	for _, target := range targets {
		selector, expires, err := s.selector(ctx, tx, scope, target, allowed, true)
		if err != nil {
			return nil, err
		}
		w, found := bySelector[selector]
		if !found {
			w = sourceOfferWrite{item: item, selector: selector, header: capability.Header{HeaderScope: hs}}
			err = tx.QueryRowContext(ctx, `SELECT s.id,h.digest FROM sessions_source_offers o
JOIN capability_headers h ON h.namespace=o.namespace AND h.digest=o.digest
JOIN silo_source_offer_ids s ON s.offer_id=o.id
WHERE o.item_id=? AND o.kind=? AND o.reference=? AND o.revision=?
AND h.viewer_id=? AND h.surface=? AND h.device_id=? AND h.expires>?`,
				int64(item), selector.kind, selector.reference, selector.revision, hs.ViewerID, hs.Surface, hs.DeviceID, now).Scan(&w.wire, &w.header.Digest)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && reserved[w.wire].revoke) {
				w.wire, err = allocateLocalSiloOfferID(ctx, tx, reserved)
				if err != nil {
					return nil, err
				}
				sum := sha256.Sum256([]byte(rand.Text()))
				w.header.Digest = hex.EncodeToString(sum[:])
				w.create = true
				newOffers++
			} else if err != nil {
				return nil, err
			}
		}
		w.header.ExpiresMillis = expires
		w.limits, w.cutoff = s.limits, now
		bySelector[selector], reserved[w.wire], writes[w.wire] = w, w, w
		result = append(result, w.offer())
	}
	if newOffers > 0 {
		if err = s.checkLocalOfferCapacity(ctx, tx, hs, now, reserved); err != nil {
			return nil, err
		}
	}
	if len(reserved) > maxSourceOffers {
		return nil, &capability.CapacityError{Domain: "source-offer", Scope: "source-offers"}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	// Enqueue in response order; duplicate targets share a reserved ID.
	for _, offer := range result {
		if w, ok := writes[offer.ID]; ok {
			if !queue.Enqueue(w.wire, w) {
				return nil, core.ErrNotAvailable
			}
			delete(writes, offer.ID)
		}
	}
	return result, nil
}

func allocateLocalSiloOfferID(ctx context.Context, tx *sql.Tx, reserved map[string]sourceOfferWrite) (string, error) {
	for range 32 {
		n, err := rand.Int(rand.Reader, big.NewInt((1<<30)-1))
		if err != nil {
			return "", err
		}
		id := n.Int64() + 1
		wire := strconv.FormatInt(id, 10)
		if _, used := reserved[wire]; used {
			continue
		}
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM silo_source_offer_ids WHERE id=?)`, id).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return wire, nil
		}
	}
	return "", core.ErrNotAvailable
}

func (s *sourceOffers) checkLocalOfferCapacity(ctx context.Context, tx *sql.Tx, hs capability.HeaderScope, now int64, reserved map[string]sourceOfferWrite) error {
	rows, err := tx.QueryContext(ctx, `SELECT digest,viewer_id,surface FROM capability_headers WHERE namespace=? AND expires>?`, hs.Namespace, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	total, shard, viewer := 0, 0, 0
	scopeShard := hs.ViewerID % capability.HeaderShardCount
	count := func(id int64, surface string) {
		total++
		if id%capability.HeaderShardCount == scopeShard {
			shard++
		}
		if id == hs.ViewerID && surface == hs.Surface {
			viewer++
		}
	}
	for rows.Next() {
		var digest, surface string
		var id int64
		if err := rows.Scan(&digest, &id, &surface); err != nil {
			return err
		}
		seen[digest] = true
		count(id, surface)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, w := range reserved {
		if w.create && !w.revoke && w.header.ExpiresMillis > now && !seen[w.header.Digest] {
			count(w.header.ViewerID, w.header.Surface)
		}
	}
	switch {
	case total > s.maxTotal:
		return &capability.CapacityError{Domain: "source-offer", Scope: "source-offers"}
	case viewer > s.limits.PerScope:
		return &capability.CapacityError{Scope: "viewer"}
	case shard > s.limits.PerShard:
		return &capability.CapacityError{Scope: "shard"}
	}
	return nil
}

func (b *Broker) saveSourceOffer(ctx context.Context, wire string, w sourceOfferWrite) error {
	db := b.deps.DB
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if w.revoke {
		if _, err = capability.ConsumeHeaderInTx(ctx, db, tx, w.header, w.cutoff); err != nil {
			return err
		}
		return tx.Commit()
	}
	renewed, err := capability.RenewHeaderInTx(ctx, db, tx, w.header, w.cutoff)
	if err != nil {
		return err
	}
	if renewed || !w.create {
		return tx.Commit()
	}
	w.limits.LiveAfterMillis = w.cutoff
	if err = capability.AdmitHeadersInTx(ctx, db, tx, []capability.Header{w.header}, w.limits); err != nil {
		return err
	}
	var id int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO sessions_source_offers(namespace,digest,item_id,kind,reference,revision)
VALUES(?,?,?,?,?,?) RETURNING id`, w.header.Namespace, w.header.Digest, int64(w.item), w.selector.kind, w.selector.reference, w.selector.revision).Scan(&id); err != nil {
		return err
	}
	n, _ := strconv.ParseInt(wire, 10, 64)
	if _, err = tx.ExecContext(ctx, `INSERT INTO silo_source_offer_ids(id,offer_id) VALUES(?,?)`, n, id); err != nil {
		return err
	}
	return tx.Commit()
}
