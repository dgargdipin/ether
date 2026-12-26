package debrid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The add hooks: every add request a provider sends is one claimAttempt of
// the acquisition's claimScope. See claims_store.go for the table and the
// contract: the hooks record only; they never wait and never refuse.

// claimsUntracked counts provisioning requests that reached call() without
// a claim: Debridge link refreshes, and plugin adds of an item the
// acquisition already named.
var claimsUntracked atomic.Uint64

// claimAdds counts settled adds by provider kind, lane, site and outcome.
var claimAdds = &keyedCounter{n: map[string]uint64{}}

// NoteUntrackedAdd counts a plugin answer that says it added although no
// claim was made for it.
func NoteUntrackedAdd() { claimsUntracked.Add(1) }

// claimScope is what the service knows about one acquisition on one
// provider. Each add the provider sends during it is one claimAttempt. A
// nil scope records nothing.
type claimScope struct {
	svc        *Service
	w          *claimWriter // nil: no database, rows are not written
	now        func() time.Time
	providerID string
	kind       string
	entry      *entry
	accountFP  string
	hash       string
	nodeID     string
	installID  string
	purpose    string
	cachedOnly bool
	// pacer, for a start's scope (no acquisition owns the hash there): an
	// acquisition of the hash running on it shares the item.
	pacer *accountPacer

	mu       sync.Mutex
	site     string
	attempts []*claimAttempt
	removals sync.WaitGroup // deferred removal decisions still running
}

// accountFingerprint names an account without its key, the same way the
// account pacer does.
func accountFingerprint(kind, key string) string {
	id := sha256.Sum256([]byte(kind + "\x00" + key))
	return hex.EncodeToString(id[:])
}

// setSite names where the next attempt comes from.
func (s *claimScope) setSite(site string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.site = site
	s.mu.Unlock()
}

// begin starts one add attempt. Nothing is written until call() sends it.
func (s *claimScope) begin() *claimAttempt {
	return s.beginAttempt(false)
}

// beginExtra starts an attempt whose rows are creation records added after
// the record's first release (Torrin, a plugin's add recorded after the
// fact): their statements have their own room in the writer's queue, so
// they never take one an existing claim or removal could use, and the
// attempt never makes its item a Play trial.
func (s *claimScope) beginExtra() *claimAttempt {
	return s.beginAttempt(true)
}

func (s *claimScope) beginAttempt(extra bool) *claimAttempt {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := &claimAttempt{scope: s, id: newClaimID(), site: s.site, extra: extra}
	s.attempts = append(s.attempts, a)
	return a
}

// attemptFor is the attempt whose answer named item id.
func (s *claimScope) attemptFor(id string) *claimAttempt {
	if s == nil || id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.attempts) - 1; i >= 0; i-- {
		a := s.attempts[i]
		a.mu.Lock()
		match := a.itemID == id || a.altID == id
		a.mu.Unlock()
		if match {
			return a
		}
	}
	return nil
}

// settle records how one provider Acquire ended for the attempts it made:
// the outcome and the file chosen, and "unclear" for an add that was sent
// and never answered.
func (s *claimScope) settle(acq *Acquired, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	attempts := append([]*claimAttempt(nil), s.attempts...)
	s.mu.Unlock()
	outcome := claimOutcome(err)
	selection := ""
	if err == nil && acq != nil {
		selection = fileKey(acq.File)
	}
	for _, a := range attempts {
		a.settle(outcome, selection)
	}
}

// failedPlayItems returns only acknowledged items this acquisition created
// and still owns. Reconciled, reused and provider-queue IDs are ineligible.
func (s *claimScope) failedPlayItems() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, a := range s.attempts {
		a.mu.Lock()
		if a.origin == originCreated && (a.itemKind == itemTorrent || a.itemKind == itemPlugin) &&
			a.itemID != "" && !a.removedOK && !a.deferred && !a.extra {
			ids = append(ids, a.itemID)
		}
		a.mu.Unlock()
	}
	return ids
}

// safeFileID is f's id, or "" when the id is a provider link (AllDebrid
// identifies files by a provider-side URL), as answerFiles reads it.
func safeFileID(f File) string {
	if f.ID == f.Link || strings.Contains(f.ID, "://") {
		return ""
	}
	return f.ID
}

// fileKey names a file without a provider link: its id unless the id is a
// URL (AllDebrid), else its path.
func fileKey(f File) string {
	if id := safeFileID(f); id != "" {
		return id
	}
	return f.Path
}

func claimOutcome(err error) string {
	var q *queuedPending
	var u *untrackedPending
	switch {
	case err == nil:
		return "ready"
	case errors.As(err, &q), errors.As(err, &u), pendingTorrent(err) != "", errors.Is(err, ErrPending):
		return "pending"
	case errors.Is(err, core.ErrNotCached):
		return "not-cached"
	}
	return "failed"
}

// claimAttempt is one add request and its row.
type claimAttempt struct {
	scope *claimScope
	id    string

	mu        sync.Mutex
	site      string
	lane      string // the lane that sent it
	sent      bool   // the row was written or queued
	sentAt    time.Time
	answered  bool
	state     string
	itemID    string
	itemKind  string
	altID     string
	origin    string
	proof     string
	evidence  map[string]string
	ackedAt   time.Time
	settled   bool
	date      time.Time // the answer's Date header
	status    int       // the answer's HTTP status
	removedOK bool
	// trial is why the provider wanted the trial's item gone (not cached,
	// failed, queued), noted whether or not today's cleanup removed it.
	trial claimReason

	// The ack row's fate, for the removal shadow: pending until the writer
	// ran the ack; then committed or not. waiters run when it is known.
	proofGen       uint64 // incremented by prove(); proofCommitted tracks the latest write
	proofCommitted bool
	proofDone      uint64 // the latest proof write whose fate is known
	ackPending     bool
	ackCommitted   bool
	ackRows        int64
	waiters        []func(bool)
	known          []func() // run once neither the ack nor a proof write is pending

	// The removal gate's state (claims_removal.go): deferred while a
	// removal waits for the claim to be known; issued once a delete may
	// have left, so the settlement never arms the startup cleanup after it.
	deferred bool
	issued   bool
	taken    *atomic.Bool // set by a Play's take-up while a delete is pending (pend)
	kept     bool         // a removal decision kept the item: never armed for a start

	// inline: a removal recorded and decided on its caller's goroutine
	// (recordsHere); owns: this attempt committed the removing record
	// (markRemoving).
	inline, owns bool
	// noRestart: a Play trial whose protection (owner choice, owner pins)
	// lives in its session; a start could not check it again.
	noRestart bool
	extra     bool // see beginExtra

	saved atomic.Bool // the "sent" row committed
	lost  atomic.Bool // a statement of this row failed or was dropped
}

type claimAttemptKey struct{}

// bind carries a into ctx for call().
func (a *claimAttempt) bind(ctx context.Context) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, claimAttemptKey{}, a)
}

func claimFrom(ctx context.Context) *claimAttempt {
	a, _ := ctx.Value(claimAttemptKey{}).(*claimAttempt)
	return a
}

// claimSend is called by call() right before a provisioning request leaves.
// It queues the row and never waits.
func claimSend(ctx context.Context) {
	a := claimFrom(ctx)
	if a == nil {
		claimsUntracked.Add(1)
		return
	}
	a.send(ctx)
}

// write queues one statement of this row. Once a statement of the row was
// lost, later ones may only mark it unclear: a completion that ran after a
// lost ack must not make the row look answered.
func (a *claimAttempt) write(kind, query string, after func(error), args ...any) {
	a.writeOp(claimOp{kind: kind, query: query, args: args, after: after})
}

// writeOp queues op as a statement of this row (see write).
func (a *claimAttempt) writeOp(op claimOp) {
	w := a.scope.w
	after := op.after
	if w == nil {
		if after != nil {
			after(errClaimDropped)
		}
		return
	}
	op.gate = a.gate
	op.extra = a.extra
	op.after = func(err error) {
		if err != nil && !a.lost.Swap(true) && a.saved.Load() {
			// The row exists but missed a statement: mark it unclear now,
			// so nothing later (a bulk removal record) treats it as sound.
			w.enqueue(claimOp{kind: "lost", query: `UPDATE debrid_claims SET state=?, revision=revision+1 WHERE claim_id=? AND state NOT IN (?, ?)`,
				args: []any{claimUnclear, a.id, claimRefused, claimNotAdded}, extra: a.extra})
		}
		if after != nil {
			after(err)
		}
	}
	w.enqueue(op)
}

func (a *claimAttempt) gate(op *claimOp) {
	if !a.lost.Load() {
		return
	}
	if op.kind == "insert" {
		// A later statement was lost while the row was still queued: the
		// row is written all the same, as unclear, so the add stays on
		// record.
		op.args = slices.Clone(op.args)
		op.args[claimInsertState] = claimUnclear
		return
	}
	if !a.saved.Load() {
		op.query, op.args = "", nil // no row to complete
		return
	}
	op.query = `UPDATE debrid_claims SET state=?, revision=revision+1 WHERE claim_id=? AND state NOT IN (?, ?)`
	op.args = []any{claimUnclear, a.id, claimRefused, claimNotAdded}
}

// send records that the add is about to leave: the row is queued, never
// waited for. A second send of the same attempt writes nothing.
func (a *claimAttempt) send(ctx context.Context) {
	if a == nil {
		return
	}
	s := a.scope
	a.mu.Lock()
	if a.sent {
		a.mu.Unlock()
		return
	}
	a.sent = true
	a.state = claimSent
	a.sentAt = s.now()
	a.lane = laneOf(ctx).Lane.String()
	args := []any{a.id, s.providerID, s.kind, s.accountFP, strings.ToLower(s.hash), s.nodeID, s.installID,
		a.lane, a.site, s.purpose, boolInt(s.cachedOnly), claimSent, a.sentAt.UnixMilli()}
	a.mu.Unlock()
	if s.w != nil {
		a.write("insert", claimInsert, a.inserted, args...)
	}
}

// inserted hears the insert's result. A statement of the row lost while
// the insert was already being written (its gate saw nothing lost) found no
// row to mark unclear: the writer marks it next, so the row does not stay
// "sent".
func (a *claimAttempt) inserted(err error) {
	if err != nil {
		return
	}
	a.saved.Store(true)
	if a.lost.Load() {
		a.scope.w.next(claimOp{kind: "lost", query: `UPDATE debrid_claims SET state=?, revision=revision+1 WHERE claim_id=? AND state=?`,
			args: []any{claimUnclear, a.id, claimSent}})
	}
}

// claimInsertState is the position of the state among claimInsert's
// arguments.
const claimInsertState = 11

const claimInsert = `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, lane, site, purpose, cached_only, state, sent_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// answer records the response's status and Date header (call()).
func (a *claimAttempt) answer(status int, date time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.status == 0 {
		a.status, a.date = status, date
	}
	a.mu.Unlock()
}

// answerStatus is the add answer's HTTP status, 0 before one arrived.
func (a *claimAttempt) answerStatus() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

// claimAnswer is what a provider learned from its add answer.
type claimAnswer struct {
	itemID, itemKind, altID string
	origin, proof           string
	evidence                map[string]string
	baselineAt              time.Time
	baselineComplete        bool
	// noDate leaves the answer's Date out of the evidence (AllDebrid,
	// where no date says anything about who made an item).
	noDate bool
}

// ack completes the row with the item the answer named.
func (a *claimAttempt) ack(ans claimAnswer) {
	if a == nil {
		return
	}
	s := a.scope
	if s.entry != nil {
		key := s.entry.config().APIKey
		if providerCredentialEcho(key, ans.itemID) || providerCredentialEcho(key, ans.altID) {
			// The receipt supplies no usable item identity or removal authority.
			ans = claimAnswer{}
		}
		for field, value := range ans.evidence {
			if providerCredentialEcho(key, field) || providerCredentialEcho(key, value) {
				ans = claimAnswer{}
				break
			}
		}
	}
	a.mu.Lock()
	if !a.sent || a.answered {
		a.mu.Unlock()
		return
	}
	a.answered = true
	if ans.itemID == "" && ans.altID == "" {
		// An answer that names no item cannot be acknowledged: nobody
		// knows what the add made.
		a.state = claimUnclear
		a.mu.Unlock()
		a.write("fail", `UPDATE debrid_claims SET state=?, revision=revision+1 WHERE claim_id=?`, nil, claimUnclear, a.id)
		return
	}
	a.state = claimAcked
	a.ackedAt = s.now()
	a.itemID, a.itemKind, a.altID = ans.itemID, ans.itemKind, ans.altID
	a.origin, a.proof = orDefault(ans.origin, originUnknown), orDefault(ans.proof, proofNone)
	a.evidence = map[string]string{}
	if !a.date.IsZero() && !ans.noDate {
		a.evidence["date"] = a.date.UTC().Format(time.RFC3339)
	}
	for k, v := range ans.evidence {
		a.evidence[k] = v
	}
	var baselineAt int64
	if !ans.baselineAt.IsZero() {
		baselineAt = ans.baselineAt.UnixMilli()
	}
	args := []any{claimAcked, a.ackedAt.UnixMilli(), a.itemID, a.itemKind, a.altID, a.origin, a.proof,
		encodeEvidence(a.evidence), baselineAt, boolInt(ans.baselineComplete), a.id}
	a.ackPending = true
	a.mu.Unlock()
	// An add whose answer names an item adopts it: a delete of that item
	// still pending (another acquisition's trial) is taken up.
	s.svc.takeUp(s.accountFP, ans.itemID)
	a.writeOp(claimOp{kind: "ack", query: `UPDATE debrid_claims SET state=?, acked_at=?, item_id=?, item_kind=?, alt_id=?, origin=?, proof=?, evidence=?, baseline_at=?, baseline_complete=?, revision=revision+1 WHERE claim_id=?`,
		args: args, after: a.ackDone, rows: func(n int64) {
			a.mu.Lock()
			a.ackRows = n
			a.mu.Unlock()
		}})
}

// ackDone settles the ack row's fate and runs whoever waited for it.
func (a *claimAttempt) ackDone(err error) {
	a.mu.Lock()
	a.ackPending = false
	// Committed means the statement changed the row: a row that is gone
	// (restored or pruned) records nothing.
	a.ackCommitted = err == nil && a.saved.Load() && !a.lost.Load() && a.ackRows == 1
	waiters, committed := a.waiters, a.ackCommitted
	a.waiters = nil
	known := a.takeKnownLocked()
	a.mu.Unlock()
	for _, fn := range waiters {
		fn(committed)
	}
	for _, fn := range known {
		fn()
	}
}

// whenAckKnown runs fn with whether the ack row committed: now when that
// is known, else when the writer has run the ack.
func (a *claimAttempt) whenAckKnown(fn func(committed bool)) {
	if a == nil {
		fn(false)
		return
	}
	a.mu.Lock()
	if a.ackPending {
		a.waiters = append(a.waiters, fn)
		a.mu.Unlock()
		return
	}
	committed := a.ackCommitted
	a.mu.Unlock()
	fn(committed)
}

// prove updates origin and proof after the answer, from a later read the
// provider already made (TorBox's created_at), adding its evidence.
func (a *claimAttempt) prove(origin, proof string, evidence map[string]string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.state != claimAcked {
		a.mu.Unlock()
		return
	}
	a.proofGen++
	gen := a.proofGen
	a.proofCommitted = false
	a.origin, a.proof = origin, proof
	for k, v := range evidence {
		a.evidence[k] = v
	}
	args := []any{a.origin, a.proof, encodeEvidence(a.evidence), a.id}
	a.mu.Unlock()
	var rows int64
	a.writeOp(claimOp{kind: "prove", query: `UPDATE debrid_claims SET origin=?, proof=?, evidence=?, revision=revision+1 WHERE claim_id=?`,
		args: args, rows: func(n int64) { rows = n }, after: func(err error) {
			a.mu.Lock()
			if a.proofGen == gen {
				a.proofCommitted = err == nil && a.saved.Load() && !a.lost.Load() && rows == 1
			}
			a.proofDone = max(a.proofDone, gen)
			known := a.takeKnownLocked()
			a.mu.Unlock()
			for _, fn := range known {
				fn()
			}
		}})
}

// takeKnownLocked returns the callbacks waiting for the claim to be known,
// once neither the ack nor a proof write is pending.
func (a *claimAttempt) takeKnownLocked() []func() {
	if a.ackPending || a.proofDone != a.proofGen {
		return nil
	}
	known := a.known
	a.known = nil
	return known
}

// whenKnown runs fn once neither the ack nor a proof write is pending: now,
// or on the writer's goroutine when the last of them has run.
func (a *claimAttempt) whenKnown(fn func()) {
	a.mu.Lock()
	if a.ackPending || a.proofDone != a.proofGen {
		a.known = append(a.known, fn)
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	fn()
}

// cleanupDueLocked is the deadline for finishing a trial whose removal
// still waits for its claim, armed only by the settlement that records the
// uncached outcome: 0 for anything else, or once a delete may have left.
// With Keep's protection installed the removing record alone says that:
// the settlement arms the row until that record commits (markRemoving
// takes it over from due).
func (a *claimAttempt) cleanupDueLocked() int64 {
	s := a.scope
	if !a.deferred || a.issued && !a.hookedLocked() || a.kept || a.noRestart || a.trial != reasonUncachedTrial || !s.cachedOnly || s.purpose != purposeTrial || a.ackedAt.IsZero() {
		return 0
	}
	return a.ackedAt.Add(claimCleanupWindow).UnixMilli()
}

// Only an explicit rejection of the add rules out sharing. Older refused
// claims and unresolved duplicates carry no such evidence.
const claimNoAdd = `{"answer":"rejected"}`

// fail completes the row from a failed add request: refused when the
// provider answered, unclear when no answer arrived.
func (a *claimAttempt) fail(err error) {
	if a == nil || err == nil {
		return
	}
	a.mu.Lock()
	if !a.sent || a.answered {
		a.mu.Unlock()
		return
	}
	a.answered = true
	a.state = claimRefused
	evidence := ""
	if errors.Is(err, ErrTransport) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		a.state = claimUnclear
	} else if (a.status/100 == 2 || a.status/100 == 4 && a.status != 408 && a.status != 429) &&
		!errors.Is(err, errDuplicateTorrent) && (keepRefused(err) || errors.Is(err, core.ErrReleaseRejected)) {
		evidence = claimNoAdd
	}
	state := a.state
	a.mu.Unlock()
	a.write("fail", `UPDATE debrid_claims SET state=?, evidence=?, revision=revision+1 WHERE claim_id=?`, nil, state, evidence, a.id)
}

// notAdded completes the row from an answer that says the call added
// nothing (a plugin that reused an item, or added none): the row is no add
// and retention may delete it.
func (a *claimAttempt) notAdded(itemID string) {
	if a == nil {
		return
	}
	if e := a.scope.entry; e != nil && providerCredentialEcho(e.config().APIKey, itemID) {
		itemID = ""
	}
	a.mu.Lock()
	if !a.sent || a.answered {
		a.mu.Unlock()
		return
	}
	a.answered = true
	a.state = claimNotAdded
	a.itemID = itemID
	if itemID != "" {
		a.itemKind = itemPlugin
	}
	args := []any{claimNotAdded, a.itemID, a.itemKind, a.id}
	a.mu.Unlock()
	a.write("not-added", `UPDATE debrid_claims SET state=?, item_id=?, item_kind=?, revision=revision+1 WHERE claim_id=?`, nil, args...)
}

// settle writes the outcome and selection once, and marks an add that was
// sent and never answered as unclear.
func (a *claimAttempt) settle(outcome, selection string) {
	a.mu.Lock()
	if !a.sent || a.settled {
		a.mu.Unlock()
		return
	}
	a.settled = true
	if outcome != "ready" {
		switch a.trial {
		case reasonUncachedTrial, reasonQueuedTrial:
			outcome = "not-cached"
		case reasonFailedTrial:
			outcome = "failed"
		}
	}
	if !a.answered {
		a.answered = true
		a.state = claimUnclear
	}
	state, site := a.state, a.site
	if state != claimNotAdded {
		claimAdds.add(a.scope.kind + "/" + a.lane + "/" + site + "/" + outcome)
	}
	// Only this failed settlement arms the startup cleanup, and only for a
	// removal still waiting for its claim (claims_removal.go).
	due, mark := a.cleanupDueLocked(), ""
	if due > 0 && outcome == "not-cached" && state == claimAcked {
		mark = removeDue
	} else {
		due = 0
	}
	a.mu.Unlock()
	// The settlement may be decided before a delete's record and written
	// after it: a row that already says a delete may have left, or that it
	// was kept, is never armed again.
	a.write("settle", `UPDATE debrid_claims SET state=?, outcome=?, selection=?, site=?, cleanup_due=CASE WHEN remove_state='' THEN ? ELSE cleanup_due END, remove_state=CASE WHEN ?='' OR remove_state<>'' THEN remove_state ELSE ? END, revision=revision+1 WHERE claim_id=?`,
		nil, state, outcome, selection, site, due, mark, mark, a.id)
}

// Why an item a caller wanted gone was kept, and what happened.
const (
	vetoConfig = "config" // removal of uncached adds is off
	vetoInUse  = "in-use" // a node streams from it, or Play protects it
	vetoRule   = "rule"   // the removal rule does not prove it is ours

	todayRemoved = "removed"
	todayFailed  = "remove-failed"
	todayKept    = "kept"
)

func todayWord(veto string, removed bool) string {
	switch {
	case removed:
		return todayRemoved
	case veto != "":
		return todayKept
	}
	return todayFailed
}

// removeProviderItem is the only automatic provider delete. The caller
// establishes eligibility (added here, unprotected loser, blocked link);
// the existing checks run in their order, then the removal rule decides
// (gateWouldRemove with a committed claim). While the claim's ack or proof
// is still queued a removal the rule would allow is deferred until they
// are known, and the caller treats it as done; Keep work may wait
// keepClaimWait first. In a cluster, and with Keep's protection installed,
// the delete is recorded and checked again after its record committed:
// off the caller for Play and work it can join. Other callers yielding
// to Play may record the decision themselves and wait for claim writes.
func removeProviderItem(ctx context.Context, att *claimAttempt, reason claimReason, id string, enabled bool, mayRemove func(context.Context, string) bool, remove func(context.Context, string) error) (removalSnapshot, error) {
	snap := snapshotRemoval(ctx, att, reason, id)
	switch {
	case !enabled:
		snap.key.Veto = vetoConfig
	case att.isTaken():
		// Taken up while its delete was pending: nothing is read or sent.
		snap.key.Veto = vetoRule
	case mayRemove != nil && !mayRemove(ctx, id):
		snap.key.Veto = vetoInUse
	default:
		here := att.recordsHere(ctx)
		wait := keepClaimWait // a decision recorded on its caller: as long as the caller
		if here {
			wait = 0
		}
		if snap.pending && (here || core.KeepWork(ctx)) && att.waitKnown(ctx, wait) {
			snap = snapshotRemoval(ctx, att, reason, id)
		}
		switch {
		case snap.key.Would() && !att.mustRecord():
			// A take-up from here on keeps the item.
			done := att.pend(id)
			defer done()
			if att.isTaken() || !att.issue(ctx) || !att.recheck(ctx, id, mayRemove) {
				snap.key.Veto = vetoRule
				break
			}
			err := remove(att.lastCheck(ctx, reason, id), id)
			if err == nil {
				att.auditRemoval(ctx, reason)
			}
			if !errors.Is(err, errRemovalKept) {
				return snap, err
			}
			snap.key.Veto = vetoRule
		case !here && (snap.key.Would() || snap.mayDefer()): // recorded on its caller: never deferred
			snap.deferred = true
		default:
			snap.key.Veto = vetoRule
		}
	}
	// Every veto is final: a start never reverses it. While the Service
	// closes, only a veto that needed no read (the switch, a take-up) is:
	// another may come from the cancellation, so that row stays due and
	// the next start decides it again. With Keep's protection installed an
	// interrupted decision writes nothing: its record stays as it is.
	switch {
	case snap.key.Veto == "":
	case att.interrupted(ctx):
	case att.ownsIntent() || !att.closing() || snap.key.Veto == vetoConfig || att.isTaken():
		att.settleKept()
	}
	return snap, nil
}

func (r AcquireRequest) removeTrial(ctx context.Context, att *claimAttempt, reason claimReason, id string, inUse func(context.Context, string) bool, remove func(context.Context, string) error) bool {
	att.noteTrial(reason)
	snap, err := removeProviderItem(ctx, att, reason, id, r.RemoveUncached, inUse, remove)
	removed := snap.key.Veto == "" && err == nil
	if removed {
		// A delete that is only deferred may still be kept or fail: the
		// send stays unresolved until it succeeds (settleDeleted).
		if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil && o.sent && !snap.deferred {
			o.noItem = true
		}
		if snap.deferred {
			r.deferRemoval(ctx, att, reason, id, inUse, remove)
			return true
		}
		att.removed(reason)
	}
	if r.claims != nil {
		snap.report(r.claims.kind, removed)
	}
	return removed
}

// noteTrial records why the provider wanted the trial's item gone, before
// today's cleanup runs; the first reason stands.
func (a *claimAttempt) noteTrial(reason claimReason) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.trial == "" {
		a.trial = reason
	}
	a.mu.Unlock()
}

// removed records a removal today's code made of the attempt's item.
func (a *claimAttempt) removed(reason claimReason) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.removedOK = true
	at := a.scope.now().UnixMilli()
	a.mu.Unlock()
	a.write("removed", `UPDATE debrid_claims SET remove_state=?, removed_at=?, removed_by=?, remove_confirmed=1, revision=revision+1 WHERE claim_id=?`,
		nil, "removed", at, string(reason), a.id)
}

func encodeEvidence(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// claimScope starts the claim record of one acquisition on e.
func (s *Service) claimScope(e *entry, hash string, download, cachedOnly bool) *claimScope {
	cfg := e.config()
	purpose := purposeTrial
	if download {
		purpose = purposeDownload
	}
	return &claimScope{svc: s, w: s.claims, now: s.now, providerID: cfg.ID, kind: cfg.Kind, entry: e, accountFP: e.accountFP(), hash: hash,
		nodeID: s.claimNodeID(), installID: s.opts.InstallID, purpose: purpose, cachedOnly: cachedOnly, site: "acquire"}
}

func (s *Service) claimNodeID() string {
	if n := s.clusterNode(); n != nil {
		return n.NodeID()
	}
	return ""
}

// accountFP names e's account on claims: the account pacer's identity, or
// the same digest of kind and key.
func (e *entry) accountFP() string {
	if e.api != nil && e.api.identity != "" {
		return e.api.identity
	}
	cfg := e.config()
	return accountFingerprint(cfg.Kind, cfg.APIKey)
}

// claimRemoval records a removal site outside a provider's Acquire, where
// no claim is in hand: a removal today's code made is recorded on the
// item's claims.
func (s *Service) claimRemoval(e *entry, itemID string, snap removalSnapshot, removed bool) {
	snap.report(e.config().Kind, removed)
	if !removed || s.claims == nil {
		return
	}
	// Only sound rows: a row that missed a statement is unclear.
	kind := itemTorrent
	if strings.HasPrefix(e.config().Kind, "plugin:") {
		kind = itemPlugin
	}
	s.claims.write("removed-item", `UPDATE debrid_claims SET remove_state=?, removed_at=?, removed_by=?, remove_confirmed=1, revision=revision+1 WHERE account_fp=? AND item_id=? AND item_kind=? AND removed_at=0 AND state=?`,
		"removed", s.now().UnixMilli(), snap.key.Reason, e.accountFP(), itemID, kind, claimAcked)
}

// AddClaim is the claim of one add a plugin provider asks its service for.
// A nil AddClaim records nothing.
type AddClaim struct {
	a *claimAttempt
}

// ClaimAdd records that a plugin provider is about to ask its service to
// add the torrent, as call() does for the built-in providers. The row is
// queued, never waited for.
func (r AcquireRequest) ClaimAdd(ctx context.Context) *AddClaim {
	a := r.claims.begin()
	if a == nil {
		return nil
	}
	a.send(ctx)
	return &AddClaim{a: a}
}

// Answered completes the claim from the plugin's answer: the item id and
// whether the plugin says the add made it. A plugin declares no proof, so
// the claim proves nothing about who made the item.
func (c *AddClaim) Answered(itemID string, added bool, err error) {
	if c == nil {
		return
	}
	if err != nil {
		c.a.fail(err)
		return
	}
	if !added {
		c.a.notAdded(itemID)
		return
	}
	c.a.ack(claimAnswer{itemID: itemID, itemKind: itemPlugin, evidence: map[string]string{"added": "true"}})
}

// ClaimAnswered completes c from the plugin's answer and returns the claim
// that names the answer's item. With no claim (the acquisition named an
// item, so none was opened) an answer that says it added is recorded after
// the fact, or counted as untracked when the request has no claims at all.
func (r AcquireRequest) ClaimAnswered(ctx context.Context, c *AddClaim, itemID string, added bool, err error) *AddClaim {
	// Plugin errors do not disclose which upstream calls completed.
	if err == nil && !added && itemID == "" {
		if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil && o.sent {
			o.noItem = true
		}
	}
	if c != nil {
		c.Answered(itemID, added, err)
		return c
	}
	if err != nil || !added {
		return nil
	}
	a := r.claims.beginExtra()
	if a == nil {
		NoteUntrackedAdd()
		return nil
	}
	a.send(ctx)
	c = &AddClaim{a: a}
	c.Answered(itemID, true, nil)
	return c
}

// RemoveAdded is today's removal of an item a cached-only plugin add left
// not ready, recorded on c: the same checks and the same request.
func (r AcquireRequest) RemoveAdded(ctx context.Context, c *AddClaim, id string, remove func(context.Context, string) error) bool {
	var a *claimAttempt
	if c != nil {
		a = c.a
	}
	return r.removeTrial(ctx, a, reasonUncachedTrial, id, r.mayRemove, remove)
}
