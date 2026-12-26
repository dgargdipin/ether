package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// DownloadRecheck is the minimum time a download or followed add waits
// before it is looked at again.
const DownloadRecheck = 5 * time.Minute

// Backoff is the wait after elapsed time in a streak of waits: 30 s,
// doubling up to 30 min. Measured from the start of the streak, restarts
// and lease renewals do not reset it. jitter in [0,1) picks the point
// between three and five quarters of the step, inside both bounds.
func Backoff(elapsed time.Duration, jitter float64) time.Duration {
	base := 30 * time.Second
	for elapsed >= base && base < 30*time.Minute {
		elapsed -= base
		base *= 2
	}
	low := max(30*time.Second, base*3/4)
	high := min(30*time.Minute, base*5/4)
	return low + time.Duration(float64(high-low)*jitter)
}

// FollowDelay backs off observations from the start of a download.
func FollowDelay(elapsed time.Duration, jitter float64) time.Duration {
	return max(DownloadRecheck, Backoff(elapsed, jitter))
}

// Publication is the verified reading of a usable item (its hold, route
// and the job's choice) that a settlement binds. The settlement sets the
// route's account from the dispatch and its origin from the decision.
type Publication struct {
	Hold    Hold
	Route   Route
	Binding Binding
	// Check revalidates local evidence under the publication locks.
	Check func() error
}

// Settlement is the evidence an open dispatch is settled from. Receipts
// are the owner's, from the request it sent: a reconciliation caller passes
// none it did not receive itself, and never a reused one.
type Settlement struct {
	// CanResume is the local eligibility check for the observed selection.
	CanResume  bool
	DispatchID string
	Receipt    Receipt
	Claim      Claim
	Reading    Reading
	// Publication binds a usable item, for the job's owner inline only:
	// reconciliation never publishes, and a settlement by the leader that
	// carries one is refused. Without one, the owner's Bind waits one
	// DownloadRecheck and reconciliation's becomes an adoption (Settled.Adopt).
	Publication *Publication
	// Jitter in [0,1) spreads a retry wait; RetryAt is a later retry time
	// the provider named; SentBy, when known, is the latest the request can
	// have left: no reading before SentBy + DispatchReadAfter shows absence.
	Jitter  float64
	RetryAt time.Time
	SentBy  time.Time
}

// Settler is who settles: the job's owner inline, with Owner the leased
// job as last renewed, or the leader (Owner zero) for reconciliation.
// Epoch fences as in BeginDispatch: an AsLeader view's epoch wins.
type Settler struct {
	Node  string
	Epoch int64
	Owner Job
}

// Settled is what a settlement applied.
type Settled struct {
	// SelectionStopped is set only on entry to an evidence park.
	SelectionStopped string
	Decision         DispatchDecision
	// Charged: this settlement counted the send in the job's adds.
	Charged bool
	// Bound: the item became the job's choice.
	Bound bool
	// Current: the job's settings and binding revisions are current.
	Current bool
	// ReadAt is the open row's next reading; zero once the row is closed.
	ReadAt time.Time
	// Unreadable: the settlement's account reading failed or was partial.
	Unreadable bool
	// Adopt: reconciliation verified a usable item for a job that can take
	// it; the row follows the item, and the job is due at the settlement's
	// time, ahead of the row's next reading, for the execution step to adopt
	// it.
	Adopt bool
	// Malformed: the row has no authorization time. It may have sent: it
	// waits with backoff, keeps its reserved send and is never released; the
	// caller reports it.
	Malformed bool
}

// errLeaderPublication refuses a publication from reconciliation: only the
// job's owner, inline, publishes.
var errLeaderPublication = errors.New("keep: reconciliation never publishes")

// errInlineLookup refuses lookup evidence from the job's owner: only
// reconciliation looks an add up.
var errInlineLookup = errors.New("keep: lookup evidence is reconciliation's")

// errTwoItems refuses evidence that names two items, or two queue entries,
// for one add: one add has one item, and nothing is written.
var errTwoItems = fmt.Errorf("keep: settlement evidence names two items: %w", ErrStale)

// The settlement's statements, each one row by a unique key or primary key.
// A job that ended is charged without a new revision (settleJobSQL); a
// release deletes only a row that shows no sign of a send.
const (
	settleRowSQL     = `SELECT ` + dispatchColumns + ` FROM keep_dispatches WHERE dispatch_id=?`
	settleBindingSQL = `SELECT COALESCE(hold_id,0),revision FROM keep_bindings WHERE keep_id=? AND title_key=?`
	settleRouteSQL   = `SELECT r.hold_id FROM keep_routes r JOIN keep_holds h ON h.id=r.hold_id WHERE h.protocol=? AND h.content_key=? AND r.provider_id=? AND r.account_fp=? AND r.item_id=?`
	settleChargeSQL  = `UPDATE keep_dispatches SET charged=1 WHERE dispatch_id=? AND charged=0`
	settleDeleteSQL  = `DELETE FROM keep_dispatches WHERE dispatch_id=?`
	settleReleaseSQL = settleDeleteSQL + ` AND state=? AND item_id='' AND queue_id='' AND select_count=0 AND charged=0`
	settleMoveSQL    = `UPDATE keep_dispatches SET state=?,item_id=?,queue_id=?,read_at=?,updated_at=? WHERE dispatch_id=?`
	settleSpentSQL   = `UPDATE keep_dispatches SET select_count=? WHERE dispatch_id=?`
	settleJobSQL     = `UPDATE keep_jobs SET adds=?,tried=?,attempts=?,updated_at=? WHERE id=?`
	settleChargeOnly = `UPDATE keep_jobs SET adds=adds+1,updated_at=? WHERE id=?`
)

// SettleDispatch is the one way an open dispatch is settled and the only
// place a dispatch is charged. In one transaction, with no provider call,
// it locks the rows (titles, job, binding, then the publication's hold and
// route, the dispatch, the leadership; the database time after the last
// wait, which every write then uses), refuses evidence naming two items,
// decides from the locked row
// (SettleDecision and settleRules) and applies everything or nothing: the
// row's change, at most one charge, the publication when the job may bind,
// and the job's continuation, which next computes under lock from the job
// with the charge applied and is written once. A job that is gone, ended
// or superseded is charged without a new revision and given nothing else;
// its row is settled all the same, also when the job's attempt list is
// unreadable (its adds still count). Inline, the job must be the owner's,
// running here under a live lease with current revisions; reconciliation
// never settles for a running job (its owner settles inline, or lease
// recovery comes first), and never with a publication. Any refusal or error
// leaves every row as it was, for a later settlement: there is nothing to
// undo. A row it cannot decode is refused; DeferDispatch moves it.
func (s *Store) SettleDispatch(ctx context.Context, by Settler, in Settlement, next func(Job, Settled, time.Time) (Job, error)) (Settled, error) {
	epoch := by.Epoch
	if s.epoch != 0 {
		if s.leader != by.Node || epoch != 0 && epoch != s.epoch {
			return Settled{}, ErrNotLeader
		}
		epoch = s.epoch
	}
	if by.Node == "" || epoch < 0 || next == nil {
		return Settled{}, fmt.Errorf("keep: invalid settlement")
	}
	inline := by.Owner.ID != 0
	if !inline && in.Publication != nil {
		return Settled{}, errLeaderPublication
	}
	if inline && in.Reading.State == ReadLookup {
		return Settled{}, errInlineLookup
	}
	var out Settled
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = s.quiet || inline
		lock := store.ForUpdate(store.DialectOf(s.pool))
		d, err := scanDispatch(tx.QueryRowContext(ctx, settleRowSQL, in.DispatchID))
		if err != nil {
			return err
		}
		k, err := lockKeep(ctx, tx, d.KeepID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, d.JobID))
		invalid := errors.Is(err, ErrInvalidJob) && !j.active()
		if err != nil && !errors.Is(err, ErrNotFound) && !invalid {
			return err
		}
		former, binding := int64(0), int64(-1)
		if j.ID != 0 && j.KeepID == k.ID {
			err = tx.QueryRowContext(ctx, settleBindingSQL+lock, j.KeepID, j.TitleKey).Scan(&former, &binding)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var r Route
		described, descriptorPrivate := false, false
		if p := in.Publication; p != nil {
			if p.Hold.Protocol != core.ProtocolTorrent || strings.ToLower(strings.TrimSpace(p.Hold.ContentKey)) != d.ContentKey {
				return fmt.Errorf("keep: publication of other content")
			}
			r = p.Route
			r.ProviderID, r.AccountFP = d.ProviderID, d.AccountFP
			// Whatever origin the decision gives the route later, its live
			// descriptor is locked now, in order.
			if p.Hold.VaultKey != "" {
				if described, descriptorPrivate, err = st.lockLive(ctx, p.Hold.VaultKey); err != nil {
					return err
				}
			}
			if err := s.lockContent(ctx, tx, former, core.ProtocolTorrent, d.ContentKey); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, settleRouteSQL+lock, core.ProtocolTorrent, d.ContentKey, r.ProviderID, r.AccountFP, r.ItemID); err != nil {
				return err
			}
		}
		if d, err = scanDispatch(tx.QueryRowContext(ctx, settleRowSQL+lock, in.DispatchID)); err != nil {
			return err
		}
		if !oneItem(d, in) {
			return errTwoItems
		}
		if err := dispatchLeader(ctx, tx, s.pool, by.Node, epoch); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// One clock: every write below (row, job, publication) uses at, so
		// the job can take a handoff now while the dispatch waits to be read.
		st.clock = func(context.Context) (time.Time, error) { return at, nil }
		current := j.ID != 0 && j.KeepID == k.ID && k.Revision == j.KeepRevision && binding == j.BindingRevision
		dec, adopt := settleRules(d, in, at, !inline, j.active() && current)
		if in.Reading.State == ReadAdoption && (!inline || dec.Action != DispatchBind) {
			return ErrStale
		}
		// What happened to the send, before any rewrite below.
		outcome := attemptOutcome(dec, in, d)
		if !j.active() && (dec.Action == DispatchFollow || dec.Action == DispatchResume) {
			// No job wants the item any more: it stays on the account as a
			// possible match, and the row closes.
			dec.Action = DispatchClose
		}
		// Only a fresh, locally actionable selection can leave a passive
		// wait. Keep blocked items pending so newly available proof or
		// permission can make the same item actionable on a later reading.
		selection := !inline && in.Reading.Item == ItemSelect && (dec.Action == DispatchResume || dec.Action == DispatchFollow)
		resume := selection && dec.Action == DispatchResume && dec.Created && in.CanResume && !(d.SelectCount > 0 && d.ItemID != dec.ItemID)
		if selection && !resume {
			dec.Action = DispatchFollow
		}
		unreadable := in.Reading.State == ReadFailed || in.Reading.State == ReadPartial
		out = Settled{Decision: dec, Unreadable: unreadable, Current: current, Adopt: adopt, Malformed: ms(d.AuthorizedAt) == 0}
		live := j.Status == JobRunning && ms(j.LeaseUntil) > ms(at)
		if inline && (j.ID != by.Owner.ID || j.Revision != by.Owner.Revision || !live || j.OwnerNode != by.Node || !out.Current) || !inline && j.Status == JobRunning {
			return ErrStale
		}
		if dec.Charge && j.ID != 0 {
			n, err := changedRows(tx.ExecContext(ctx, settleChargeSQL, d.ID))
			if err != nil {
				return err
			}
			out.Charged = n == 1
		}
		closes := dec.Action == DispatchBind || dec.Action == DispatchClose
		id := d.ReleaseID
		if id == "" {
			id = d.ContentKey
		}
		// A charge records the send; a close on a row charged before
		// records only new information.
		appended := j.ID != 0 && !invalid && (out.Charged || closes && outcome != lastOutcome(j.Attempts, id))
		if out.Charged {
			j.Adds++
		}
		if appended {
			j = addAttempt(j, id, outcome)
		}
		if dec.Action == DispatchBind && j.active() && out.Current {
			if d.Private && !descriptorPrivate {
				return ErrStale
			}
			if r.ItemID != dec.ItemID {
				return ErrStale // the publication verified another item
			}
			if check := in.Publication.Check; check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			var claimID *string
			r.Origin = OriginMatched
			if dec.Created {
				r.Origin = OriginAdded
				claimID = &d.ClaimID
			} else if in.Publication.Hold.VaultKey != "" && !described {
				return ErrStale // a match needs its live descriptor
			}
			h, err := st.publishLocked(ctx, former, in.Publication.Hold, r, claimID, func(Hold) error { return nil })
			if err != nil {
				return err
			}
			b := in.Publication.Binding
			b.KeepID, b.TitleKey, b.HoldID, b.KeepRevision, b.Revision = k.ID, j.TitleKey, h.ID, j.KeepRevision, binding
			if err := st.bindLocked(ctx, k, b, former, nil); err != nil {
				return err
			}
			out.Bound = true
		}
		switch dec.Action {
		case DispatchRelease:
			err = st.releaseRow(ctx, d.ID)
		case DispatchBind, DispatchClose:
			err = changed(tx.ExecContext(ctx, settleDeleteSQL, d.ID))
		default:
			out.ReadAt = dec.ReadAt
			state, item, queue := d.State, d.ItemID, d.QueueID
			switch {
			case dec.Action == DispatchWait:
			case dec.ItemID != "":
				item, queue = dec.ItemID, ""
			case item == "" || in.Reading.State == ReadLookup:
				// A lookup may follow a queue entry in place of the row's item:
				// the row records what is followed.
				item, queue = "", dec.QueueID
			}
			if dec.Action == DispatchFollow {
				state = DispatchPending
			} else if dec.Action == DispatchResume {
				state = DispatchSelecting
				if resume {
					state = DispatchResumeReady
				}
			}
			updated := at
			if dec.Action == DispatchWait && ms(d.AuthorizedAt) == 0 {
				// Its backoff runs from updated_at (settleRules).
				updated = d.UpdatedAt
			}
			err = changed(tx.ExecContext(ctx, settleMoveSQL, state, item, queue, ms(dec.ReadAt), ms(updated), d.ID))
			if err == nil && in.Reading.State == ReadLookup && item != d.ItemID && d.SelectCount > 0 && d.SelectCount < MaxSelections {
				// A lookup found the content under another item than the one
				// the row's selections went to: their authority does not move
				// with it. The row is followed read-only from now on.
				err = changed(tx.ExecContext(ctx, settleSpentSQL, MaxSelections, d.ID))
			}
		}
		if err != nil {
			return err
		}
		switch {
		case j.active():
			n, err := next(j, out, at)
			if err != nil {
				return err
			}
			if n.Status != JobRunning {
				n.OwnerNode = j.OwnerNode
			}
			if !inline && current && (n.Status == JobParked || n.Status == JobQueued) {
				// The continuation normally follows the dispatch deadline. An
				// unchanged observation must not replace a selection wait.
				selectionState := d.State == DispatchSelecting || d.State == DispatchResumeReady
				same := selectionState && d.ItemID == dec.ItemID
				retry := j.Outcome == JobWaiting && (!j.WaitingSince.IsZero() || !j.RetryAt.IsZero())
				waiting := j.Park != "" || retry && selectionState
				switch {
				case out.Adopt || dec.Action == DispatchClose || resume && !(same && waiting):
					n.Park, n.RetryAt = "", time.Time{}
					if n.Status == JobParked {
						n.WaitUntil = at
					}
				case j.Park != "" || waiting && (resume || dec.Action == DispatchWait):
					if selection && j.Status == JobParked && !out.Charged && !appended {
						return st.notify(ctx, tx)
					}
					n = j
				case selection:
					n.Status, n.Outcome, n.Park, n.WaitUntil, n.RetryAt = JobParked, JobWaiting, ParkEvidence, Passive, time.Time{}
					out.SelectionStopped = "selection unavailable on this installation"
					if d.SelectCount >= MaxSelections {
						out.SelectionStopped = "selections spent"
					} else if !dec.Created {
						out.SelectionStopped = "creation not confirmed"
					}
				}
			}
			if _, err := st.updateJob(ctx, n); err != nil {
				return err
			}
		case invalid && out.Charged:
			if err := changed(tx.ExecContext(ctx, settleChargeOnly, ms(at), j.ID)); err != nil {
				return err
			}
		case appended:
			data, err := encodeAttempts(j.Attempts)
			if err != nil {
				return err
			}
			if err := changed(tx.ExecContext(ctx, settleJobSQL, j.Adds, j.Tried, string(data), ms(at), j.ID)); err != nil {
				return err
			}
		}
		return st.notify(ctx, tx)
	})
	if err != nil {
		return Settled{}, err
	}
	if !inline {
		s.wake(ctx)
	}
	return out, nil
}

// releaseRow deletes a row that shows no sign of a send; any other row is
// refused (ErrStale), whatever decided the release.
func (s *Store) releaseRow(ctx context.Context, id string) error {
	return changed(s.db.ExecContext(ctx, settleReleaseSQL, id, DispatchAuthorized))
}

// settleRules is SettleDecision for the locked row d with the settlement's
// own rules, in one place. recovery: reconciliation settles (Owner zero);
// canBind: the job is active and its settings and choice are current.
//   - a row without an authorization time may have sent: never released;
//   - reconciliation decides nothing from a reading begun before the row's
//     read_at or SentBy + DispatchReadAfter, whatever it shows (Bind, Follow,
//     Resume, a linked failure or a miss): it waits until then; a definite
//     receipt is not delayed;
//   - a Bind for a job that cannot bind closes the row unpublished;
//   - a Bind without a verified publication: reconciliation keeps the item
//     and the charge as a Follow for the execution step to adopt (adopt);
//     the owner inline waits one DownloadRecheck;
//   - inline, a reading begun before the row's read_at, or before SentBy +
//     DispatchReadAfter, never concludes that nothing of ours arrived (a
//     Close from it waits until then); a definite receipt, a bind and a
//     follow are not delayed;
//   - a dispatch whose selections are spent is never resumed: it is
//     followed read-only, read again no sooner than DownloadRecheck and the
//     backoff from authorization;
//   - a wait keeps a deadline still ahead of at; a passed deadline is kept
//     only for a complete reading with a time (merely early: it waits
//     exactly until a fresh reading can decide); a wait with any other
//     passed deadline, with none, or with no evidence at all (no receipt,
//     claim or reading) backs off from authorization, not before
//     authorization + DispatchReadAfter; without an authorization time,
//     from the row's updated_at, which such a wait leaves as it is, and
//     with neither the longest step: never a retry 1 ms after at;
//   - Follow and Resume back off from authorization with a DownloadRecheck floor;
//   - every transition that leaves the row open (Wait, Follow, Resume) is
//     due no earlier than the row's read_at, the provider's retry time and
//     SentBy + DispatchReadAfter, and always after at.
func settleRules(d Dispatch, in Settlement, at time.Time, recovery, canBind bool) (DispatchDecision, bool) {
	dec := SettleDecision(d, in.Receipt, in.Claim, in.Reading)
	after := DispatchReadAfter.Milliseconds()
	gate := ms(d.ReadAt)
	if recovery && dec.Action == DispatchClose && in.Receipt.Outcome == ReceiptNone && in.Reading.Item == ItemAbsent && !d.AuthorizedAt.IsZero() {
		gate = max(gate, ms(d.AuthorizedAt)+DispatchSendBound.Milliseconds()+after)
	}
	if !in.SentBy.IsZero() {
		gate = max(gate, ms(in.SentBy)+after)
	}
	// The table decides definite receipts before any reading, and a reading
	// never decides without one: so a receipt decided exactly when the same
	// evidence without the reading does not wait.
	byReceipt := SettleDecision(d, in.Receipt, in.Claim, Reading{}).Action != DispatchWait
	receipt := in.Receipt.Outcome == ReceiptRejected || in.Receipt.Outcome == ReceiptFailed
	failed := in.Reading.Item == ItemFailed && linkOf(d, in.Receipt, in.Claim, in.Reading.ItemID, in.Reading.QueueID) != LinkNone
	adopt := false
	switch {
	case dec.Action == DispatchRelease && ms(d.AuthorizedAt) == 0:
		dec = DispatchDecision{Action: DispatchWait}
	case recovery && !byReceipt && dec.Action != DispatchWait && ms(in.Reading.At) < gate:
		dec = DispatchDecision{Action: DispatchWait, ReadAt: fromMS(gate)}
	case dec.Action == DispatchBind && !canBind:
	case dec.Action == DispatchBind && in.Publication == nil && recovery:
		dec.Action, adopt = DispatchFollow, true
	case dec.Action == DispatchBind && in.Publication == nil:
		dec = DispatchDecision{Action: DispatchWait, ReadAt: at.Add(DownloadRecheck)}
	case dec.Action == DispatchClose && !receipt && !failed && ms(in.Reading.At) < gate:
		dec = DispatchDecision{Action: DispatchWait, ReadAt: fromMS(gate)}
	case dec.Action == DispatchResume && d.SelectCount >= MaxSelections:
		dec.Action = DispatchFollow
	}
	if dec.Action == DispatchFollow || dec.Action == DispatchResume {
		dec.ReadAt = at.Add(FollowDelay(at.Sub(d.AuthorizedAt), in.Jitter))
	}
	none := in.Receipt.Outcome == ReceiptNone && in.Claim.State == ClaimNone && in.Reading.State == ReadNone
	timed := in.Reading.State == ReadComplete && ms(in.Reading.At) != 0
	if dec.Action == DispatchWait && (ms(dec.ReadAt) == 0 || none || !timed && ms(dec.ReadAt) <= ms(at)) {
		from, floor := d.AuthorizedAt, int64(0)
		if ms(from) != 0 {
			floor = ms(from) + after
		} else {
			from = d.UpdatedAt
		}
		// With no stamp at all the row's age is unknown: it never waits less
		// than a well-formed row of unknown age.
		elapsed := time.Duration(1<<63 - 1)
		if ms(from) != 0 {
			elapsed = at.Sub(from)
		}
		dec.ReadAt = fromMS(max(ms(at.Add(Backoff(elapsed, in.Jitter))), floor))
	}
	if dec.Action == DispatchWait || dec.Action == DispatchFollow || dec.Action == DispatchResume {
		dec.ReadAt = fromMS(max(ms(dec.ReadAt), gate, ms(in.RetryAt), ms(at)+1))
	}
	return dec, adopt
}

// oneItem reports whether the row, the receipt and the reading name at
// most one item, and at most one queue entry, between them. A lookup with
// no receipt may find the content under another id than the row's: the
// row then follows that item (SettleDispatch spends its selections).
func oneItem(d Dispatch, in Settlement) bool {
	one := func(ids ...string) bool {
		var first string
		for _, id := range ids {
			if id != "" && first != "" && id != first {
				return false
			} else if first == "" {
				first = id
			}
		}
		return true
	}
	item, queue := in.Reading.ItemID, in.Reading.QueueID
	if in.Reading.State == ReadLookup && in.Receipt.ItemID == "" && in.Receipt.QueueID == "" {
		item, queue = "", ""
	}
	return one(d.ItemID, in.Receipt.ItemID, item) && one(d.QueueID, in.Receipt.QueueID, queue)
}

// lastOutcome is the outcome last recorded for release id, if any.
func lastOutcome(attempts []Attempt, id string) string {
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].ReleaseID == id {
			return attempts[i].Outcome
		}
	}
	return ""
}

// attemptOutcome is what the job's attempt record says of the send.
func attemptOutcome(dec DispatchDecision, in Settlement, d Dispatch) string {
	switch {
	case dec.Action == DispatchBind:
		return "arrived"
	case dec.Action != DispatchClose:
		return "sent"
	case in.Receipt.Outcome == ReceiptRejected:
		return "refused"
	case in.Reading.State == ReadLookup && in.Reading.Item == ItemNoAccount:
		return "no-account"
	case in.Receipt.Outcome == ReceiptFailed || in.Reading.Item == ItemFailed && linkOf(d, in.Receipt, in.Claim, in.Reading.ItemID, in.Reading.QueueID) != LinkNone:
		return "failed"
	}
	return "not-arrived"
}
