package runner

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Reconcile settles what interrupted Keep requests left, in the leader's
// turn after lease recovery and before the job walk: removing records
// first, then the open adds whose reading is due. It reads accounts only:
// nothing it calls adds, deletes or selects on a provider, and it never
// publishes (a verified item is left to the job as an adoption).
type Reconcile struct {
	// Removals works one page of removing records after a cursor with the
	// database clock: debrid.Service.RecoverKeepRemovals. Nil: none.
	Removals func(ctx context.Context, clock func(context.Context) (time.Time, error), after string, limit int, fence debrid.KeepRemovalFence) (debrid.KeepRemovalPage, error)
	// SubscribeRemovals wakes the leader when a removal intent commits locally.
	SubscribeRemovals func(func()) func()
	// Evidence starts one pass and returns its reader: for one due open
	// add, the settlement its account's evidence gives (keep/match: Reduce
	// over the Evidence of one Accounts per pass), and, when the evidence
	// could not decide because a read failed (the claims record, the
	// account), that failure for the pass's report. Nil: no open add is
	// read, and their deadlines are not the runner's.
	Evidence func() func(context.Context, keep.Dispatch) (keep.Settlement, error)
}

// reconState is what a term's passes carry from turn to turn: the removal
// walk's cursor and earliest deadline so far, and the earliest deadline
// of the last walk that reached its end.
type reconState struct {
	after   string
	walking time.Time
	next    time.Time
}

// reconciled is what one pass did: rows it settled or deferred and
// removing records it settled, and whether the removal walk has another
// page.
type reconciled struct {
	progress int
	more     bool
}

// reconcile runs one pass. A store error on one row does not stop the
// pass; it is returned with the others. No SQL statement is open while
// the evidence or a removal lookup reads a provider: every page read is
// complete before them, and each settlement is its own transaction.
func (w worker) reconcile(ctx context.Context) (reconciled, error) {
	var out reconciled
	var errs error
	if f := w.rec.Removals; f != nil {
		w.seams.note("removals")
		page, err := f(ctx, w.store.DatabaseTime, w.rs.after, pageSize, w.store.WithLeaderTx)
		// A later write can fail after these claims settled. Retrying
		// the page will no longer see them.
		for _, l := range page.Leftovers {
			slog.Warn("keep reconciliation: removal settled kept", "reason", leftoverReason(l.Reason),
				"claim", l.ClaimID, "provider", l.ProviderID, "item", l.ItemID)
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err != nil {
			errs = err
		} else {
			out.progress += page.Removed + len(page.Leftovers)
			w.rs.walking = earliest(w.rs.walking, page.NextAt)
			w.rs.after, out.more = page.Next, page.Next != ""
			if !out.more {
				w.rs.next, w.rs.walking = w.rs.walking, time.Time{}
			}
		}
	}
	if w.rec.Evidence == nil {
		return out, errs
	}
	evidence := w.rec.Evidence()
	var notes passNotes
	by := keep.Settler{Node: w.node, Epoch: w.epoch}
	// One page of rows it can work on: rows of running jobs, which it
	// skips, do not count, so they never hide the rows after them.
	cursor, handled := keep.DueCursor{}, 0
	for handled < pageSize {
		w.seams.note("due-dispatches")
		rows, next, err := w.store.DueDispatches(ctx, cursor, pageSize)
		if err != nil {
			errs = errors.Join(errs, err)
			break
		}
		for _, d := range rows {
			if handled == pageSize {
				break
			}
			worked, moved, err := w.reconcileRow(ctx, by, evidence, d, &notes)
			if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
				return out, errors.Join(err, ctx.Err())
			}
			errs = errors.Join(errs, err)
			if worked {
				handled++
			}
			if moved {
				out.progress++
			}
		}
		if len(rows) < pageSize {
			break
		}
		cursor = next
	}
	notes.report()
	return out, errs
}

func leftoverReason(reason debrid.KeepLeftoverReason) string {
	switch reason {
	case debrid.KeepLeftoverPresent:
		return "item is still on its account"
	case debrid.KeepLeftoverNoAccount:
		return "no matching account"
	case debrid.KeepLeftoverNoLookup:
		return "no by-id lookup for this provider or item kind"
	case debrid.KeepLeftoverOtherItem:
		return "id names another item"
	case debrid.KeepLeftoverBadID:
		return "invalid item id"
	}
	return "removal could not be resolved"
}

// reconcileRow settles d, or defers it when it cannot be settled: a row
// that does not decode, or one whose settlement is refused (evidence
// naming another item, a job whose attempts cannot be read). A running
// job's row is left for its owner or lease recovery (worked false).
// moved: the row was settled or deferred.
func (w worker) reconcileRow(ctx context.Context, by keep.Settler, evidence func(context.Context, keep.Dispatch) (keep.Settlement, error), d keep.Dispatch, notes *passNotes) (worked, moved bool, err error) {
	if !d.Unreadable {
		in, why := evidence(ctx, d)
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if why != nil {
			notes.waiting = append(notes.waiting, d.ID)
		}
		in.DispatchID, in.Jitter = d.ID, rand.Float64()
		w.seams.note("settle")
		s, err := w.store.SettleDispatch(ctx, by, in, Continuation(Result{}))
		switch {
		case err == nil:
			if s.SelectionStopped != "" {
				slog.Warn("keep: selection stopped", "dispatch", d.ID, "reason", s.SelectionStopped)
			}
			if s.Malformed {
				notes.malformed = append(notes.malformed, d.ID)
			}
			return true, true, nil
		case errors.Is(err, keep.ErrNotFound):
			return true, false, nil // closed since the page was read
		case errors.Is(err, keep.ErrNotLeader):
			return false, false, err
		case !errors.Is(err, keep.ErrStale) && !errors.Is(err, keep.ErrInvalidJob):
			return true, false, err
		}
		// Refused, or the job is running: the deferral tells them apart.
		notes.refused = append(notes.refused, d.ID)
	} else {
		notes.unreadable = append(notes.unreadable, d.ID)
	}
	w.seams.note("defer")
	_, err = w.store.DeferDispatch(ctx, by, d.ID, rand.Float64())
	switch {
	case err == nil:
		return true, true, nil
	case errors.Is(err, keep.ErrStale):
		// A running job's row: left to its owner and not reported.
		for _, l := range []*[]string{&notes.unreadable, &notes.refused, &notes.waiting} {
			if n := len(*l); n > 0 && (*l)[n-1] == d.ID {
				*l = (*l)[:n-1]
			}
		}
		return false, false, nil
	case errors.Is(err, keep.ErrNotFound):
		return true, false, nil
	}
	return true, false, err
}

// passNotes collects, for one report per pass, the open adds it could not
// settle: rows that do not decode, rows without an authorization time,
// refused settlements (each deferred), and rows waiting on a failed read.
type passNotes struct {
	unreadable, malformed, refused, waiting []string
}

func (n passNotes) report() {
	if len(n.unreadable)+len(n.malformed)+len(n.refused)+len(n.waiting) == 0 {
		return
	}
	slog.Warn("keep reconciliation: open adds it could not settle",
		"unreadable", n.unreadable, "no_authorization_time", n.malformed, "refused", n.refused, "read_failed", n.waiting)
}

// due merges a reconciliation deadline into d: true when it is at or
// before d.Now (work is due), else it becomes d.Next when earlier.
func due(d *keep.Deadlines, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	if !at.After(d.Now) {
		return true
	}
	d.Next = earliest(d.Next, at)
	return false
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}
