package debrid

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Keep add admission.
//
// AcquireForKeep is the one way a Keep add reaches a provider account: a
// title kept at keep time (keep-new) and a kept item put back after it was
// lost (restore). Nothing calls it yet, and every provider class is
// switched off, so it adds nothing.
//
// The rules it holds:
//   - A Keep refusal is Keep's alone. It never pauses Play's adds on the
//     account, never marks a release for Play and never moves Play's
//     Real-Debrid refusal ladder; Keep keeps its own marks and its own
//     waits (keepRefusals).
//   - A Keep refusal is classified where the provider answered, before
//     any conversion on the way back (keepNoteAnswer), and a Keep add's
//     failure never counts toward Play's provider health; only a real
//     success may reset it.
//   - A Keep add waits while anyone plays on the account: it makes no
//     request while a Play waits there.
//   - The add gate itself refuses a Keep add that did not come through
//     here, or whose provider class is switched off.
//   - A Keep caller may re-check its job once, at the first gate, before
//     any add request; a refusal there sends nothing.
//   - The checks (the class still on, no Play waiting, the hash and the
//     claim still this add's) run before the caller's Authorize, and the
//     memory-only part again after the sent claim is written, right before
//     the add request leaves, on every kind (guardDispatch). The add then
//     commits when the hash lock marks it dispatched (beginDispatch, which
//     refuses a Play that took the hash meanwhile); a Close after the last
//     check does not stop it.

// Keep add purposes.
const (
	KeepPurposeNew     = "keep-new"
	KeepPurposeRestore = "restore"
)

// keepSendCap is the most adds one Keep job may send, backup copies
// included.
const keepSendCap = 10

var (
	// ErrKeepAddsOff is a Keep add on a provider class whose Keep adds are
	// switched off. Nothing was sent.
	ErrKeepAddsOff = fmt.Errorf("debrid: Keep adds are off for this provider: %w", core.ErrNotAvailable)
	// ErrKeepSendCap is a Keep job that already sent keepSendCap adds.
	ErrKeepSendCap = fmt.Errorf("debrid: this Keep job sent its %d adds: %w", keepSendCap, core.ErrNotAvailable)
	// ErrKeepBackupRefused is a backup copy the backup rule does not allow.
	ErrKeepBackupRefused = fmt.Errorf("debrid: a backup copy is not allowed here: %w", core.ErrNotAvailable)
	// ErrKeepVetoed is a Keep add its job withdrew (its Recheck said no)
	// before any add request. Nothing was sent.
	ErrKeepVetoed = errors.New("debrid: Keep add withdrawn before sending")
	// errKeepClosed is a Keep add refused because the Service is closing:
	// at entry, or at a check before the request leaves.
	errKeepClosed = fmt.Errorf("debrid: the service is closing: %w", core.ErrNotAvailable)
)

// KeepAdd is one Keep add request.
type KeepAdd struct {
	Purpose string
	Release core.Release
	// Download allows an uncached add (the server's uncached setting,
	// decided by the caller).
	Download bool
	// Hinted is a release a cache-hint source listed as cached here.
	Hinted bool
	// Backup is a second copy of a title already held on another account.
	Backup bool
	// Sends is how many adds the job already sent, backups included.
	Sends int
	// Recheck runs once, at the first add gate the add reaches, before
	// any add request. An error sends nothing and is returned; a panic in
	// it is its refusal (ErrKeepVetoed). Its context cannot run a Keep add.
	Recheck func(context.Context) error
	// Authorize is required. It runs once, for the one add request this
	// add may send, after the checks and before the add's sent claim is
	// written (guardDispatch), with the account's request slot, its pacing
	// slot and the hash held, so it should be bounded and honour ctx. The
	// context it receives cannot run a Keep add; calling no provider is the
	// caller's contract. It is given the request as the operation describes
	// it. An error or a panic sends nothing and is returned with
	// ErrKeepDenied. It is spent once called.
	Authorize func(context.Context, KeepDispatch) error
	// AuthorizeSelect is required on Real-Debrid. It runs before each file
	// selection request (at most two: the pack, then the chosen file
	// alone), only on the item this add's own answer created, and is given
	// the item and the exact file ids. An error or a panic sends nothing.
	AuthorizeSelect func(context.Context, KeepSelection) error
}

// keepClass is the Keep class of a provider kind: one per provider, the
// plugins together.
func keepClass(kind string) string {
	if strings.HasPrefix(kind, "plugin:") {
		return "plugin"
	}
	return kind
}

// keepSwitch holds which Keep classes may add. All are off; turning one
// on is its own change.
type keepSwitch struct {
	mu     sync.RWMutex
	on     map[string]bool
	backup bool // the backup-copy setting
}

func (k *keepSwitch) enabled(class string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.on[class]
}

func (k *keepSwitch) set(on bool, classes ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.on == nil {
		k.on = map[string]bool{}
	}
	for _, c := range classes {
		k.on[c] = on
	}
}

// SetKeepAdds switches Keep adds on or off for provider kinds. All
// plugins are one class: "plugin" and any plugin's own kind
// ("plugin:<name>") switch it alike. Nothing calls it yet: every kind
// stays off until the step that turns Keep on. A kind without measured
// numbers for Keep (keepPaceFor) cannot be switched on.
func (s *Service) SetKeepAdds(on bool, kinds ...string) error {
	classes := make([]string, len(kinds))
	for i, kind := range kinds {
		classes[i] = keepClass(kind)
		if _, measured := keepPaceFor(classes[i], false); on && !measured {
			return fmt.Errorf("%w: %s", ErrKeepUnmeasured, kind)
		}
	}
	s.keepAdds.set(on, classes...)
	return nil
}

// SetKeepBackup turns the backup-copy rule on or off (off by default).
func (s *Service) SetKeepBackup(on bool) {
	s.keepAdds.mu.Lock()
	s.keepAdds.backup = on
	s.keepAdds.mu.Unlock()
}

// keepTicket travels with an admitted Keep add. It is the only thing that
// lets a Keep add pass the add gate, and it tells the refusal sites that
// the request is Keep's.
type keepTicket struct {
	class   string
	purpose string
	sw      *keepSwitch // read again at the gate: a class switched off stops sends at once
	recheck func(context.Context) error
	mu      sync.Mutex
	vetoed  error
	granted bool  // an add request of this add left (keepDispatched)
	refused error // the provider's refusal, as it answered (keepNoteAnswer)
	// waiting reports a Play waiting at the account; beforeSend is a
	// test seam run at the last check.
	waiting    func() bool
	beforeSend func()

	// What the ticket was admitted for (newKeepTicket): every boundary
	// compares the operation in hand with it (admittedHere).
	providerID, credentialFP, hash string
	pacer                          *accountPacer // the account's pacer (e.api)
	cachedOnly                     bool
	closing                        func() bool // the Service is closing: checked after each callback

	// The mutation boundary (keep_receipt.go), under mu.
	authorize       func(context.Context, KeepDispatch) error
	authorizeSelect func(context.Context, KeepSelection) error
	slot            int          // the one add: free, held or spent (keepSlot*)
	selects         int          // selection requests on the created item
	resumeItem      string       // exact item proved by ResumeKeepSelection, with the add slot spent
	selectionCheck  func() error // live policy for a resumed selection
	denied          error        // why the boundary refused a mutation (the first cause)

	// The receipt (keep_receipt.go), under mu.
	sent   bool            // an add request left, in whatever lane
	adds   []*claimAttempt // the claim attempts of the add requests that left, in order
	mark   int             // adds before the attempt under way
	noItem bool            // the provider answered the add and made nothing
	result keepResult      // the last acquisition attempt's result
}

// errKeepPlayWaiting is a Keep add held back at its last check because a
// Play waits on the account. Nothing was sent.
var errKeepPlayWaiting = fmt.Errorf("debrid: a Play waits on the account: %w", core.ErrWaitingForSlot)

// keepLastCheck is the last check before a Keep add request leaves, run
// after Authorize and the sent claim write: finalCheck, memory only.
// It does not run the job's re-check again.
func keepLastCheck(ctx context.Context) error {
	t := keepTicketOf(ctx)
	if t == nil {
		return nil
	}
	if t.beforeSend != nil {
		t.beforeSend()
	}
	return t.finalCheck(ctx)
}

// keepDispatched marks the admitted Keep add in ctx as sent: its request
// passed every check and leaves now. The receipt notes the request and its
// claim attempt.
func keepDispatched(ctx context.Context) {
	t := keepTicketOf(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	if core.KeepWork(ctx) {
		t.granted = true
	}
	t.sent = true
	if a := claimFrom(ctx); a != nil {
		t.adds = append(t.adds, a)
	}
	t.mu.Unlock()
}

// keepNoteAnswer records a provider's refusal of an admitted Keep add
// where the provider answered, before any conversion of the error on the
// way back (a private release's not-cached conversion, the answer
// cache's rewrites).
func keepNoteAnswer(ctx context.Context, err error) {
	if err == nil || !keepRefused(err) || !keepSent(ctx) {
		return
	}
	t := keepTicketOf(ctx)
	t.mu.Lock()
	if t.refused == nil {
		t.refused = err
	}
	t.mu.Unlock()
}

// keepRefusedHere reports err as the refusal of the admitted Keep add in
// ctx: recorded where it was answered, or a refusal as it stands.
func keepRefusedHere(ctx context.Context, err error) bool {
	return err != nil && keepSent(ctx) && (keepRefusal(ctx) != nil || keepRefused(err))
}

// keepRefusal reports the provider's refusal of the admitted Keep add in
// ctx, as the provider answered it; nil when there was none.
func keepRefusal(ctx context.Context) error {
	if !keepSent(ctx) {
		return nil
	}
	t := keepTicketOf(ctx)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refused
}

type keepTicketKey struct{}

// keepOwnLane is ctx with no lane but the ticket's: no explicit-Play mark,
// and no add permission inherited from another request (a detached
// reader's), either of which a Play could promote later.
func keepOwnLane(ctx context.Context) context.Context {
	return context.WithValue(core.WithoutExplicitPlay(ctx), inheritedAddPermissionKey{}, nil)
}

// newKeepTicket makes the ticket of one admitted Keep add, bound to the
// account (provider id, credential fingerprint, pacer), the hash and
// whether the add is cached-only. A ticket without an account and a hash
// is refused at every boundary.
func newKeepTicket(providerID, credentialFP, hash string, pacer *accountPacer, cachedOnly bool) *keepTicket {
	return &keepTicket{providerID: providerID, credentialFP: credentialFP, hash: strings.ToLower(hash), pacer: pacer, cachedOnly: cachedOnly}
}

func keepTicketOf(ctx context.Context) *keepTicket {
	t, _ := ctx.Value(keepTicketKey{}).(*keepTicket)
	return t
}

// keepSent reports a request sent for an admitted Keep add: its refusals
// are Keep's alone. The ticket decides, whatever marks the context gained
// later: a Keep add never becomes Play's.
func keepSent(ctx context.Context) bool {
	return keepTicketOf(ctx) != nil
}

// keepAddGate is the add gate's answer for a Keep add (core.KeepAdd
// without explicit Play): the lane table's keep-add or kept-put-back cell,
// granted only to an admitted add whose job still wants it and whose class
// is switched on. The job's re-check runs once, at the first gate the add
// reaches, before any add request; the switch is read at every gate, after
// the re-check, and again at the last check (keepLastCheck). A Keep add
// that did not come through AcquireForKeep is in the ask lane and refused.
func keepAddGate(ctx context.Context, r *lane.Read, c lane.Class) lane.Cell {
	t := keepTicketOf(ctx)
	if t == nil {
		return lane.No
	}
	t.mu.Lock()
	recheck := t.recheck
	t.recheck = nil
	t.mu.Unlock()
	if recheck != nil {
		err := callGuarded(func() error { return recheck(keepCallbackCtx(ctx)) })
		if err == nil && t.closing != nil && t.closing() {
			err = errKeepClosed
		}
		if err != nil {
			t.mu.Lock()
			t.vetoed = err
			t.mu.Unlock()
		}
	}
	t.mu.Lock()
	vetoed := t.vetoed != nil
	t.mu.Unlock()
	r.Granted = !vetoed && t.sw.enabled(t.class)
	return lane.Decide(*r, lane.Add, c)
}

// keepGateRefusal is why the add gate refused the admitted Keep add in
// ctx: the job's re-check vetoed it, or its class is switched off.
func keepGateRefusal(ctx context.Context) error {
	t := keepTicketOf(ctx)
	t.mu.Lock()
	vetoed := t.vetoed
	t.mu.Unlock()
	switch {
	case vetoed != nil:
		return fmt.Errorf("%w: %w", ErrKeepVetoed, vetoed)
	case !t.sw.enabled(t.class):
		return ErrKeepAddsOff
	}
	return errBackgroundUndecided // the lane refused it
}

// AcquireForKeep admits one Keep add on the provider account providerID
// and runs it. Its receipt says what it did on every path; the error says
// why nothing was added or the add did not finish: switched off, over the
// job's cap, a Play waiting, Keep's own wait or mark, the job's re-check,
// the boundary's refusal (ErrKeepDenied), or the provider's answer.
func (s *Service) AcquireForKeep(ctx context.Context, providerID string, req KeepAdd) (KeepReceipt, error) {
	rcpt := KeepReceipt{ProviderID: providerID, Purpose: req.Purpose, Outcome: KeepUnsent}
	if req.Purpose != KeepPurposeNew && req.Purpose != KeepPurposeRestore {
		return rcpt, fmt.Errorf("debrid: unknown Keep purpose %q", req.Purpose)
	}
	switch {
	case req.Authorize == nil:
		return rcpt, keepInvalid("no authorization")
	case core.ExplicitPlay(ctx):
		// Explicit Play outranks a Keep mark in the lane table: its add
		// would leave as Play's, outside the one-add boundary.
		return rcpt, keepInvalid("an explicit Play context")
	}
	if req.Sends >= keepSendCap {
		return rcpt, ErrKeepSendCap
	}
	e := s.entryByID(providerID)
	if e == nil {
		return rcpt, ErrNoProvider
	}
	kind := e.config().Kind
	rcpt.Kind, rcpt.CredentialFP = kind, e.accountFP()
	if kind == config.DebridRealDebrid && req.AuthorizeSelect == nil {
		return rcpt, keepInvalid("no selection authorization")
	}
	rel := req.Release
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if rel.Protocol != core.ProtocolTorrent || releaseparse.HasExecutableName(rel) {
		return rcpt, fmt.Errorf("debrid: not a torrent release: %w", core.ErrReleaseRejected)
	}
	if !isInfoHashV1(hash) {
		return rcpt, fmt.Errorf("debrid: not a v1 info hash: %w", errors.Join(ErrKeepInvalid, core.ErrReleaseRejected))
	}
	rcpt.InfoHash = hash
	class := keepClass(kind)
	if !s.keepAdds.enabled(class) {
		return rcpt, ErrKeepAddsOff
	}
	if req.Backup {
		s.keepAdds.mu.RLock()
		on := s.keepAdds.backup
		s.keepAdds.mu.RUnlock()
		if !keepBackupAllowed(on, kind, req.Hinted, req.Download) {
			return rcpt, ErrKeepBackupRefused
		}
	}
	if e.playWaiting() {
		return rcpt, core.ErrWaitingForSlot
	}
	now := s.now()
	if err := s.keepRefusalWait(ctx, e, hash, now); err != nil {
		return rcpt, err
	}
	if err := ctx.Err(); err != nil {
		return rcpt, err // nothing reserved for an add that cannot run
	}
	base, download := keepPayload(rel, hash, req.Download)
	pace, _ := keepPaceFor(kind, req.Hinted)
	if s.closing() {
		return rcpt, errKeepClosed
	}
	reserved, err := s.reserveKeepAdd(ctx, e, pace, download, now)
	if err != nil {
		return rcpt, err
	}
	t := newKeepTicket(providerID, rcpt.CredentialFP, hash, e.api, !download)
	t.class, t.purpose, t.sw, t.recheck, t.waiting, t.beforeSend = class, req.Purpose, &s.keepAdds, req.Recheck, e.playWaiting, s.keepBeforeSend
	t.authorize, t.authorizeSelect = req.Authorize, req.AuthorizeSelect
	t.closing = s.closing
	parent := ctx
	// Once admitted, the ticket decides the lane: the add is Keep work for
	// the life of the ticket, whatever the caller's context does later (a
	// latch an explicit Play fires). A caller that wants Play cancels and
	// plays; Play takes the hash over as before.
	ctx = context.WithValue(core.WithKeepAdd(keepOwnLane(ctx)), keepTicketKey{}, t)
	if pace.spaced {
		ctx = context.WithValue(ctx, keepOwnPaceKey{}, true)
	}
	choose := func(files []File) (File, error) { return chooseKeepReleaseFile(files, rel) }
	p, err := s.acquireOn(hintedAdd(ctx, req.Hinted), e, base, choose, download, false)
	t.mu.Lock()
	vetoed, granted, refused, denied := t.vetoed, t.granted, t.refused, t.denied
	t.mu.Unlock()
	if err != nil && refused != nil {
		err = refused // as the provider answered
	}
	rcpt = t.receipt(rcpt, p, err, parent.Err() != nil)
	// Settlement does not depend on the caller still waiting.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(parent), keepSettleTimeout)
	defer cancel()
	var rerr error
	if !granted {
		// No add request went out: the allowance is given back.
		rerr = s.refundKeepAdd(wctx, e, reserved)
	}
	if vetoed != nil {
		return rcpt, errors.Join(fmt.Errorf("%w: %w", ErrKeepVetoed, vetoed), rerr)
	}
	err = errors.Join(err, rerr)
	// Only an add that was sent can reset Keep's ladder; a refusal is
	// recorded even when nothing was sent (a remembered answer).
	if granted || err != nil && refused != nil {
		if rerr := s.noteKeepOutcome(wctx, e, hash, err); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	if denied != nil {
		// The boundary's refusal wins over how the acquisition classified
		// it later (a takeover check's wait, say): the error always carries
		// ErrKeepDenied and the cause, joined only past every classifier.
		if errors.Is(err, ErrKeepDenied) {
			err = fmt.Errorf("%w: %w", err, denied)
		} else {
			err = errors.Join(fmt.Errorf("%w: %w", ErrKeepDenied, denied), err)
		}
	}
	return rcpt, err
}

// keepSettleTimeout bounds a Keep add's settlement writes.
const keepSettleTimeout = 5 * time.Second

// keepPayload is the release as Keep sends it. A private torrent (marked
// so by the release or by any source this process saw it from) is sent
// unattended only as a bare info hash and only where it is already cached:
// no tracker data is copied and nothing is downloaded.
func keepPayload(rel core.Release, hash string, download bool) (Payload, bool) {
	base := Payload{Key: payloadKey(rel), ReleaseID: rel.ID, InfoHash: hash, Magnet: rel.TorrentMagnet(), torrentData: rel.TorrentData(), Private: rel.Private || core.PrivateHashSeen(hash), Target: rel.Target, Release: rel.Name}
	if base.Private {
		base.Magnet, base.torrentData, download = "", nil, false
	}
	if base.Magnet == "" {
		base.Magnet = bareMagnet(hash)
	}
	return base, download
}

// keepBackupAllowed is the backup-copy rule (owner T91): only with the
// setting on, and only a copy that downloads nothing: a TorBox cached-only
// add or a Real-Debrid add with a cached hint. Never AllDebrid, never any
// other provider, never Usenet.
func keepBackupAllowed(setting bool, kind string, hinted, download bool) bool {
	if !setting || download {
		return false
	}
	switch kind {
	case config.DebridTorBox:
		return true
	case config.DebridRealDebrid:
		return hinted
	}
	return false
}

// playWaiting reports a Play queued at the account: at its request slots
// or its pacer. A Keep add then sends nothing.
func (e *entry) playWaiting() bool {
	e.sem.mu.Lock()
	waiting := e.sem.waiting > 0
	e.sem.mu.Unlock()
	if waiting || e.api == nil {
		return waiting
	}
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	return e.api.waiting > 0 || e.api.foreground > 0
}

// keepWaitError is Keep's own wait on an account: retryable at until.
func keepWaitError(kind string, until time.Time) error {
	return &core.SourceCooldownError{Account: kind, Until: until, Cause: errKeepRefusalWait}
}

var errKeepRefusalWait = fmt.Errorf("debrid: Keep waits after refused adds: %w", core.ErrWaitingForSlot)

// errKeepRDDeclined is Real-Debrid's add decline (451 or code 35) of a
// Keep add. It is a refusal of the add, not evidence about the torrent.
var errKeepRDDeclined = fmt.Errorf("real-debrid: add declined: %w", ErrAddRefused)

// keepRefused is an answer to a Keep add that Keep remembers on its own
// and Play's marks never see: the provider refused the add or blocked
// the torrent or its file, or the torrent is too large there.
func keepRefused(err error) bool {
	return errors.Is(err, ErrAddRefused) || errors.Is(err, ErrBlocked) || errors.Is(err, ErrTooLarge)
}

// keepCountsForPlay is a Keep add's outcome that the provider health Play
// reads may see: a real success (which may reset the failure count), or
// the provider's throttle (a limit on the account whoever sent; accepted
// as shared). Every other outcome of a Keep add, a refusal, a release-level
// answer or a failure, is Keep's alone and never moves Play's health.
func keepCountsForPlay(err error) bool {
	var rl *rateLimitError
	return err == nil || errors.As(err, &rl) || errors.Is(err, ErrRateLimited)
}
