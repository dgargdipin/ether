package debrid

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Removing records a delete may have left from, read and settled for Keep
// (the decision that wrote one stopped before its answer was recorded).

// Step 12 holds plain indexes only, so it is built after the server
// listens: on PostgreSQL by the deferred index builder (it is on its list),
// on SQLite by the upgrade's index-only path where that path exists. Keep
// waits for the receipt before walking the indexed removal records.
func init() {
	store.Register("debrid", 12, `CREATE INDEX debrid_claims_removing ON debrid_claims(claim_id) WHERE `+keepRemovingRows+`;
CREATE INDEX debrid_claims_queued ON debrid_claims(account_fp, alt_id, item_kind, item_id) WHERE `+removalQueuedRows+`;`)
	// A removing record's next lookup time (unix ms, database clock), on
	// the row so a restart and every node see it.
	store.Register("debrid", 13, `ALTER TABLE debrid_claims ADD COLUMN remove_lookup_at INTEGER NOT NULL DEFAULT 0;`)
}

// keepRemovingRows is a removing record, spelled with literals as the
// partial index and every read of it must be: SQLite uses a partial index
// only for the same literal terms.
const keepRemovingRows = `remove_state='removing' AND removed_at=0`

// keepRemovingQuery reads one page of removing records across installations
// in claim id order.
const keepRemovingQuery = `SELECT claim_id, provider_id, provider_kind, account_fp, info_hash, item_kind, item_id, alt_id, remove_started_at, remove_lookup_at FROM debrid_claims
WHERE ` + keepRemovingRows + ` AND claim_id>? ORDER BY claim_id LIMIT ?`

const (
	// keepRemovingAge is how long after its stamp a removing record may be
	// decided. Every recorded delete leaves within removalTimeout, the
	// timeout its decision runs under; the rest is a margin for the node
	// clock that wrote the stamp against the database clock it is compared
	// with, and for a request that left just before that timeout.
	keepRemovingAge = removalTimeout + 50*time.Second
	// keepRemovingBackoff is the wait after a lookup of a record that
	// decided nothing; the next lookup time is written on the record.
	keepRemovingBackoff = 5 * time.Minute
	// Retry the receipt while an online upgrade is building the index. Once
	// ready, recovery returns to the deadlines on actual removing records.
	keepRemovalUpgradeRetry = time.Minute
)

// KeepRemovalPage is one page of removing records RecoverKeepRemovals worked.
type KeepRemovalPage struct {
	Removed   int            // settled removed: the provider no longer has the item
	Leftovers []KeepLeftover // settled kept, each with its reason
	Next      string         // the cursor of the next page; "" after the last
	// NextAt is the earliest moment, on the clock given, at which a record
	// this page left removing may be decided, or when to recheck its schema.
	NextAt time.Time
}

// KeepLeftover is a removing record settled kept: the item may still be on
// the account, for Reason. State is the provider's state of the item only
// when Reason is KeepLeftoverPresent.
type KeepLeftover struct {
	ClaimID, ProviderID, CredentialFP, InfoHash, ItemID string
	State                                               ObservedState
	Reason                                              KeepLeftoverReason
}

// KeepLeftoverReason is why a removing record was settled kept. Every
// reason but Present is one no later lookup can change, so the record ends
// instead of being looked up for ever.
type KeepLeftoverReason uint8

const (
	// KeepLeftoverPresent: the provider still holds the item under the
	// record's id and hash.
	KeepLeftoverPresent KeepLeftoverReason = iota
	// KeepLeftoverNoAccount: the record's provider is no longer configured
	// (or not active) with the record's account and kind.
	KeepLeftoverNoAccount
	// KeepLeftoverNoLookup: the record's item kind, or its provider, has no
	// by-id lookup.
	KeepLeftoverNoLookup
	// KeepLeftoverOtherItem: the record's id now names an item with another
	// hash. Nothing is claimed about the original item.
	KeepLeftoverOtherItem
	// KeepLeftoverBadID: the provider cannot address the record's id.
	KeepLeftoverBadID
)

// KeepRemovalFence runs one recovery write under the current leader epoch.
type KeepRemovalFence func(context.Context, func(*sql.Tx) error) error

// TopicKeepRemoval wakes reconciliation when a removal intent commits.
const TopicKeepRemoval = "keep:removal"

// SubscribeKeepRemovals installs the local runner's wake callback.
func (s *Service) SubscribeKeepRemovals(wake func()) func() {
	s.keepRemovalWake.Store(&wake)
	return func() { s.keepRemovalWake.CompareAndSwap(&wake, nil) }
}

// RecoverKeepRemovals works one page, of at most limit records after the
// claim id after, of all installations' removing records, for the leader.
// clock must be the database clock. A record is decided only once
// keepRemovingAge has passed since its stamp, and then by one by-id lookup
// of its own item on its own account: gone settles it removed; present
// with the record's hash, or an answer no lookup can change
// (keepRemovingOutcome), settles it kept and reports it as a leftover with
// its reason; any other answer leaves it removing and writes its next
// lookup time on the row
// (keepRemovingBackoff later); a record is due at the later of its stamp
// plus keepRemovingAge and that time. A failed write is an error. It never
// sends a delete and never asks about another item.
func (s *Service) RecoverKeepRemovals(ctx context.Context, clock func(context.Context) (time.Time, error), after string, limit int, fence KeepRemovalFence) (KeepRemovalPage, error) {
	var page KeepRemovalPage
	if s == nil || s.db == nil || s.claims == nil || s.opts.InstallID == "" || clock == nil || limit <= 0 {
		return page, errors.New("debrid: removal recovery needs a database, an installation id, a clock and a page size")
	}
	if fence == nil && s.clusterNode() != nil {
		return page, errors.New("debrid: clustered removal recovery needs a leader fence")
	}
	ready, err := store.Applied(ctx, s.db, "debrid", 12)
	if err != nil {
		return page, err
	}
	if ready {
		// The page also reads the retry clock column from step 13.
		ready, err = store.Applied(ctx, s.db, "debrid", 13)
		if err != nil {
			return page, err
		}
	}
	now, err := clock(ctx)
	if err != nil {
		return page, err
	}
	if !ready {
		page.NextAt = now.Add(keepRemovalUpgradeRetry)
		return page, nil
	}
	var exec func(context.Context, string, ...any) (sql.Result, error)
	if fence != nil {
		exec = func(writeCtx context.Context, query string, args ...any) (sql.Result, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var result sql.Result
			err := fence(writeCtx, func(tx *sql.Tx) error {
				var err error
				result, err = tx.ExecContext(writeCtx, query, args...)
				return err
			})
			return result, err
		}
	}
	rows, err := s.db.QueryContext(ctx, keepRemovingQuery, after, limit)
	if err != nil {
		return page, err
	}
	type record struct {
		claim, provider, kind, account, hash, itemKind, item, alt string
		started, lookupAt                                         int64
	}
	var all []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.claim, &r.provider, &r.kind, &r.account, &r.hash, &r.itemKind, &r.item, &r.alt, &r.started, &r.lookupAt); err != nil {
			rows.Close()
			return page, err
		}
		all = append(all, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return page, err
	}
	if len(all) == limit {
		page.Next = all[limit-1].claim
	}
	for _, r := range all {
		due := time.UnixMilli(r.started).Add(keepRemovingAge)
		if next := time.UnixMilli(r.lookupAt); next.After(due) {
			due = next
		}
		if now.Before(due) {
			page.NextAt = earliest(page.NextAt, due)
			continue
		}
		kind, id := ObservedTorrent, r.item
		if r.itemKind == itemQueued {
			kind, id = ObservedQueue, r.alt
		}
		res := KeepLookup{Answer: KeepUnsupported, Err: ErrUnsupported}
		switch e := s.entryByID(r.provider); {
		case e == nil || e.config().Kind != r.kind:
			res = KeepLookup{Err: errKeepLookupAccount}
		case r.itemKind == itemTorrent || r.itemKind == itemQueued:
			res = s.LookupKeepItem(ctx, r.provider, r.account, kind, id)
		}
		gone, why, final := keepRemovingOutcome(res, r.hash)
		var settleErr error
		if final {
			changed, err := s.settleRemoving(ctx, r.claim, r.started, gone, now, exec)
			if err == nil {
				switch {
				case changed && gone:
					page.Removed++
				case changed:
					l := KeepLeftover{ClaimID: r.claim, ProviderID: r.provider, CredentialFP: r.account, InfoHash: strings.ToLower(r.hash), ItemID: id, Reason: why}
					if why == KeepLeftoverPresent {
						l.State = res.State
					}
					page.Leftovers = append(page.Leftovers, l)
				}
				continue
			}
			settleErr = err
		}
		next := now.Add(keepRemovingBackoff)
		if retry := core.SourceRetryAt(res.Err); retry.After(next) {
			next = retry
		}
		if stored := next.Truncate(time.Millisecond); stored.Before(next) {
			next = stored.Add(time.Millisecond)
		}
		if err := s.writeRemovingLookup(ctx, r.claim, r.started, next, exec); err != nil {
			return page, errors.Join(settleErr, err)
		}
		page.NextAt = earliest(page.NextAt, next)
		if settleErr != nil {
			return page, settleErr
		}
	}
	return page, nil
}

// keepRemovingOutcome is the one rule that ends a removing record from its
// lookup: gone settles it removed; the same id with the record's hash, or
// an answer no later lookup can change (the account or kind no longer
// configured, no lookup for the kind or provider, the id now naming
// another hash, an id the provider cannot address) settles it kept, for
// why. Anything else (transport, throttle, a temporary refusal, an answer
// that does not name the item) is not final: the record stays removing.
func keepRemovingOutcome(res KeepLookup, hash string) (gone bool, why KeepLeftoverReason, final bool) {
	switch {
	case res.Answer == KeepGone:
		return true, 0, true
	case res.Answer == KeepPresent && strings.EqualFold(res.Hash, hash):
		return false, KeepLeftoverPresent, true
	case res.Answer == KeepPresent:
		return false, KeepLeftoverOtherItem, true
	case res.Answer == KeepUnsupported:
		return false, KeepLeftoverNoLookup, true
	case errors.Is(res.Err, errKeepLookupAccount):
		return false, KeepLeftoverNoAccount, true
	case errors.Is(res.Err, errKeepLookupID):
		return false, KeepLeftoverBadID, true
	}
	return false, 0, false
}

// writeRemovingLookup writes when claim's record, which a lookup left
// undecided, may be looked up again, through the claims writer and only
// while it is still the record read (same stamp).
func (s *Service) writeRemovingLookup(ctx context.Context, claim string, started int64, next time.Time, exec func(context.Context, string, ...any) (sql.Result, error)) error {
	done := make(chan error, 1)
	s.claims.enqueue(claimOp{kind: "recover", query: `UPDATE debrid_claims SET remove_lookup_at=? WHERE claim_id=? AND ` + keepRemovingRows + ` AND remove_started_at=?`,
		args: []any{next.UnixMilli(), claim, started}, exec: exec, after: func(err error) { done <- err }})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// settleRemoving ends a removing record through the claims writer, only
// while it is still the record read (same stamp): removed, at now, when
// the provider no longer has the item; kept otherwise. false: another
// write ended it first.
func (s *Service) settleRemoving(ctx context.Context, claim string, started int64, gone bool, now time.Time, exec func(context.Context, string, ...any) (sql.Result, error)) (bool, error) {
	state, at, by, confirmed := removeKept, int64(0), "", 0
	if gone {
		state, at, by, confirmed = "removed", now.UnixMilli(), "recovered", 1
	}
	var n int64
	done := make(chan error, 1)
	s.claims.enqueue(claimOp{kind: "recover", query: `UPDATE debrid_claims SET remove_state=?, removed_at=?, removed_by=?, remove_confirmed=?, cleanup_due=0, revision=revision+1
WHERE claim_id=? AND ` + keepRemovingRows + ` AND remove_started_at=?`, args: []any{state, at, by, confirmed, claim, started}, exec: exec,
		rows: func(k int64) { n = k }, after: func(err error) { done <- err }})
	select {
	case err := <-done:
		return n == 1, err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// KeepClaim is one claims record as Keep reads it to link an add to the
// item it made.
type KeepClaim struct {
	ClaimID, InstallID, ProviderID, CredentialFP, InfoHash string
	Lane, State, Origin, Proof                             string
	ItemKind, ItemID                                       string
	QueueID                                                string // TorBox: the queue entry (alt id), its own namespace
}

var errKeepClaimOther = errors.New("debrid: claim does not match the dispatch")

// ReadKeepClaim reads claim claimID: ok false, with no error, when there
// is no such row; an error when the read fails or when the row does not match
// the dispatch's installation, provider, credentials and hash (any case).
// A match does not authorize removal.
func (s *Service) ReadKeepClaim(ctx context.Context, claimID, installID, providerID, credentialFP, hash string) (_ KeepClaim, ok bool, _ error) {
	if s == nil || s.db == nil || strings.TrimSpace(installID) == "" || claimID == "" || providerID == "" || credentialFP == "" {
		return KeepClaim{}, false, errKeepClaimOther
	}
	var c KeepClaim
	err := s.db.QueryRowContext(ctx, `SELECT claim_id, install_id, provider_id, account_fp, info_hash, lane, state, origin, proof, item_kind, item_id, alt_id
FROM debrid_claims WHERE claim_id=?`, claimID).Scan(&c.ClaimID, &c.InstallID, &c.ProviderID, &c.CredentialFP, &c.InfoHash, &c.Lane, &c.State,
		&c.Origin, &c.Proof, &c.ItemKind, &c.ItemID, &c.QueueID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return KeepClaim{}, false, nil
	case err != nil:
		return KeepClaim{}, false, err
	case c.InstallID != installID || c.ProviderID != providerID || c.CredentialFP != credentialFP || !strings.EqualFold(c.InfoHash, hash):
		return KeepClaim{}, false, errKeepClaimOther
	}
	return c, true, nil
}
