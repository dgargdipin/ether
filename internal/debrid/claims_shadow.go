package debrid

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// The removal counts. Every automatic delete goes through the gate keyed on
// claims (removeProviderItem), which decides it; these count, by provider
// and reason, what the gate decided next to what was done (removed, failed
// or kept).

// claimFacts is the part of a claim the gate looks at.
type claimFacts struct {
	kind         string
	mismatch     bool
	shared       bool
	proofPending bool
	claimed      bool // an add answer named the item (state acked)
	queued       bool // the answer named a queued entry (TorBox)
	origin       string
	proof        string
	ownInstall   bool // written by this installation
	withinWindow bool // still inside the cleanup window
}

// Only this installation's own uncached trial can qualify. AllDebrid
// needs the bounded baseline and exact upload receipt; other providers
// need a creation receipt. A listing or timestamp alone is insufficient.
func gateWouldRemove(reason claimReason, f claimFacts) (bool, string) {
	switch {
	case reason != reasonUncachedTrial && reason != reasonQueuedTrial:
		return false, "reason keeps"
	case !f.claimed:
		return false, "no claim"
	case !f.ownInstall:
		return false, "other installation"
	case reason == reasonQueuedTrial || f.queued:
		return false, "queued entry unmeasured"
	case f.origin != originCreated:
		return false, "not created"
	case f.mismatch:
		return false, "different item"
	case f.shared:
		return false, "sharing possible"
	case f.proofPending:
		return false, "creation not committed"
	case f.kind == config.DebridAllDebrid && f.proof != proofADFresh,
		f.kind != config.DebridAllDebrid && f.proof != proofStrong:
		return false, "proof not strong"
	case !f.withinWindow:
		return false, "window passed"
	}
	return true, "proven trial"
}

// snapshotFacts reads the removal gate's facts and ack commitment under
// one lock; pending is an ack or proof write whose fate is not known yet.
func (a *claimAttempt) snapshotFacts(id string) (f claimFacts, known, committed, pending bool) {
	if a == nil {
		return claimFacts{}, true, false, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	f = claimFacts{
		kind:         a.scope.kind,
		mismatch:     id == "" || a.itemID != id,
		proofPending: a.proofGen > 0 && !a.proofCommitted,
		claimed:      a.sent && a.state == claimAcked,
		queued:       a.itemKind == itemQueued,
		origin:       a.origin,
		proof:        a.proof,
		ownInstall:   a.scope.installID != "",
	}
	if a.scope.cachedOnly && a.scope.purpose == purposeTrial && !a.ackedAt.IsZero() {
		now := a.scope.now()
		f.withinWindow = !now.Before(a.ackedAt) && !now.After(a.ackedAt.Add(claimCleanupWindow))
	}
	return f, !a.ackPending, a.ackCommitted, a.ackPending || a.proofDone != a.proofGen
}

// removalSnapshot is what an inline gate that never waits knows at the
// moment of a removal decision, taken before the removal runs: the
// claim's facts, its window, and whether its ack row had committed. A lost
// row never committed, so the gate keeps its item.
type removalSnapshot struct {
	att      *claimAttempt
	known    bool // the ack's fate was known at the decision
	pending  bool // the ack or a proof write was still queued
	deferred bool // the decision waits until they are known
	facts    claimFacts
	reason   claimReason
	key      ClaimShadowKey
}

func snapshotRemoval(ctx context.Context, att *claimAttempt, reason claimReason, id string) removalSnapshot {
	facts, known, committed, pending := att.snapshotFacts(id)
	if reason == reasonUncachedTrial && facts.claimed && facts.ownInstall && !facts.queued && facts.origin == originCreated && !facts.mismatch {
		facts.shared = att.scope.sharingPossible(ctx, id, att.offCaller())
	}
	policy, why := gateWouldRemove(reason, facts)
	return removalSnapshot{att: att, known: known, pending: pending, facts: facts, reason: reason, key: ClaimShadowKey{
		Reason: string(reason), Policy: policy, Why: why, Committed: committed,
	}}
}

// mayDefer reports a removal the rule would allow once the writes still
// queued at the decision commit.
func (snap removalSnapshot) mayDefer() bool {
	if !snap.pending {
		return false
	}
	f := snap.facts
	f.proofPending = false
	policy, _ := gateWouldRemove(snap.reason, f)
	return policy
}

// The existing MayRemove checks cover cluster leases and Play protection.
// Also look for parallel or superseded acquisitions and items another Play
// has already taken. A busy lock means unknown. Never wait for this sample
// on a caller's path; off it (patient: a deferred or start decision, which
// runs right behind the acquisition that still holds the pacer's lock for
// a moment) a busy lock is tried again for a short while.
func (s *claimScope) sharingPossible(ctx context.Context, id string, patient bool) bool {
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil {
		if !lockSoon(ctx, &o.p.mu, patient) {
			return true
		}
		// The owner may have finished by the time a deferred removal is
		// decided; any other acquisition of the hash shares the item.
		cur := o.p.acquiring[o.hash]
		shared := o.parallel > 1 || cur != nil && cur != o
		o.p.mu.Unlock()
		if shared {
			return true
		}
	} else if p := s.pacer; p != nil {
		if !lockSoon(ctx, &p.mu, patient) {
			return true
		}
		running := p.acquiring[strings.ToLower(s.hash)] != nil
		p.mu.Unlock()
		if running {
			return true
		}
	}
	if s.svc == nil {
		return false
	}
	if !lockSoon(ctx, &s.svc.playTrialsMu, patient) {
		return true
	}
	tracked := s.svc.playTrials[leaseKey{s.providerID, id}] != nil
	s.svc.playTrialsMu.Unlock()
	return tracked
}

// lockRetries are the pauses before each further try of a busy lock off a
// caller's path: about a second in all.
var lockRetries = []time.Duration{5 * time.Millisecond, 20 * time.Millisecond, 75 * time.Millisecond, 200 * time.Millisecond, 600 * time.Millisecond}

// lockSoon takes mu if it is free; if patient, it tries again after each
// of lockRetries before giving up. It never blocks on mu itself.
func lockSoon(ctx context.Context, mu *sync.Mutex, patient bool) bool {
	if mu.TryLock() {
		return true
	}
	if !patient {
		return false
	}
	for _, d := range lockRetries {
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
		if mu.TryLock() {
			return true
		}
	}
	return false
}

// report counts the removal with today's outcome. An ack still queued at
// the decision counts as not committed; the removal stays pending until
// the ack's fate is known and is then counted, with late set when the ack
// committed after the decision.
func (snap removalSnapshot) report(kind string, removed bool) {
	key := snap.key
	key.Kind = shadowKind(kind)
	key.Today = todayWord(key.Veto, removed)
	if snap.known {
		removalShadow.note(key)
		return
	}
	removalShadow.pending.Add(1)
	snap.att.whenAckKnown(func(committed bool) {
		removalShadow.pending.Add(-1)
		key.Late = committed
		removalShadow.note(key)
	})
}

func shadowKind(kind string) string {
	if strings.HasPrefix(kind, "plugin:") {
		return "plugin"
	}
	return kind
}

// ClaimShadowKey is one combination counted by the removal shadow.
type ClaimShadowKey struct {
	Kind      string // provider kind ("plugin" for every plugin provider)
	Reason    string
	Policy    bool   // the gate's policy would remove it
	Why       string // the policy's reason
	Committed bool   // the claim's ack row had committed at the decision
	Late      bool   // it committed only after the decision
	Veto      string // what kept it today before any delete: "config", "in-use", "rule" or ""
	Today     string // what today's code did: removed, remove-failed or kept
}

// Would is the gate's whole answer: policy, a committed claim, no veto.
func (k ClaimShadowKey) Would() bool { return k.Policy && k.Committed && k.Veto == "" }

// WouldIfCommitted is the answer if the claim's row had committed.
func (k ClaimShadowKey) WouldIfCommitted() bool { return k.Policy && k.Veto == "" }

// Differs is a removal the gate would decide otherwise than today's code
// tried to.
func (k ClaimShadowKey) Differs() bool { return k.Would() != (k.Today != todayKept) }

// ClaimShadowCount is how often one combination was seen.
type ClaimShadowCount struct {
	ClaimShadowKey
	Count uint64
}

type removalRecorder struct {
	mu      sync.Mutex
	counts  map[ClaimShadowKey]uint64
	quiet   map[ClaimShadowKey]time.Time // a difference's next line
	lines   chan ClaimShadowCount
	dropped uint64
	running bool
	pending atomic.Int64 // removals waiting for their claim's ack
}

var removalShadow = &removalRecorder{counts: map[ClaimShadowKey]uint64{}, quiet: map[ClaimShadowKey]time.Time{}, lines: make(chan ClaimShadowCount, 64)}

// shadowNow is the clock behind the hourly line limit; tests replace it.
var shadowNow = time.Now

func (r *removalRecorder) note(k ClaimShadowKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[k]++
	if !k.Differs() {
		return
	}
	now := shadowNow()
	if now.Before(r.quiet[k]) {
		return
	}
	r.quiet[k] = now.Add(time.Hour)
	select {
	case r.lines <- ClaimShadowCount{ClaimShadowKey: k, Count: r.counts[k]}:
	default:
		r.dropped++
	}
}

// ClaimShadowCounts reports every combination the removal shadow counted
// since start, sorted.
func ClaimShadowCounts() []ClaimShadowCount {
	return removalShadow.snapshot()
}

func (r *removalRecorder) snapshot() []ClaimShadowCount {
	r.mu.Lock()
	out := make([]ClaimShadowCount, 0, len(r.counts))
	for k, n := range r.counts {
		out = append(out, ClaimShadowCount{ClaimShadowKey: k, Count: n})
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func (c ClaimShadowCount) String() string {
	veto := c.Veto
	if veto == "" {
		veto = "none"
	}
	return fmt.Sprintf("%s/%s today=%s veto=%s policy=%s (%s) committed=%t late=%t gate=%s", c.Kind, c.Reason, c.Today, veto,
		removeWord(c.Policy), c.Why, c.Committed, c.Late, removeWord(c.Would()))
}

func removeWord(remove bool) string {
	if remove {
		return "remove"
	}
	return "keep"
}

// RunClaimShadow logs the removal shadow until ctx ends: a Debug line per
// distinct difference at most hourly, and an hourly summary (Info when a
// new difference appeared) that also carries the claim counters (adds by
// provider, lane, site and outcome, provisioning without a claim,
// statements dropped by kind, refused by the database, abandoned at
// shutdown), and a last summary on the way out.
// Only one runs at a time; a second returns at once.
func RunClaimShadow(ctx context.Context, log *slog.Logger) {
	r := removalShadow
	r.mu.Lock()
	if log == nil || r.running {
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	r.run(ctx, log, t.C)
}

func (r *removalRecorder) run(ctx context.Context, log *slog.Logger, tick <-chan time.Time) {
	var last map[ClaimShadowKey]uint64
	for {
		select {
		case c := <-r.lines:
			why := c.Why
			if c.Policy && !c.Committed {
				why = "ack not committed"
			}
			log.DebugContext(ctx, "debrid claims shadow: differs", "provider", c.Kind, "reason", c.Reason,
				"today", c.Today, "veto", c.Veto, "policy", removeWord(c.Policy), "why", why,
				"committed", c.Committed, "late", c.Late, "gate", removeWord(c.Would()), "count", c.Count)
		case <-tick:
			last = r.summarize(ctx, log, last)
		case <-ctx.Done():
			r.summarize(context.WithoutCancel(ctx), log, last)
			return
		}
	}
}

// summarize logs the hour's removals and the totals since start. It logs
// at Info only when a combination that differs was seen for the first time
// since the last summary; known differences (failed trials, say) stay at
// Debug.
func (r *removalRecorder) summarize(ctx context.Context, log *slog.Logger, last map[ClaimShadowKey]uint64) map[ClaimShadowKey]uint64 {
	all := r.snapshot()
	cur := make(map[ClaimShadowKey]uint64, len(all))
	var total, differ, hourDiffer, ifCommitted, late uint64
	fresh := false
	parts := make([]string, 0, len(all))
	for _, c := range all {
		cur[c.ClaimShadowKey] = c.Count
		total += c.Count
		if c.WouldIfCommitted() && !c.Committed {
			ifCommitted += c.Count
			if c.Late {
				late += c.Count
			}
		}
		if c.Differs() {
			differ += c.Count
			hourDiffer += c.Count - last[c.ClaimShadowKey]
			if last[c.ClaimShadowKey] == 0 {
				fresh = true
			}
		}
		parts = append(parts, fmt.Sprintf("%s=%d", c.String(), c.Count))
	}
	r.mu.Lock()
	dropped := r.dropped
	r.mu.Unlock()
	level := slog.LevelDebug
	if fresh {
		level = slog.LevelInfo
	}
	log.Log(ctx, level, "debrid claims shadow: summary", "removals", total, "differ", differ, "differ_hour", hourDiffer,
		"would_if_committed", ifCommitted, "would_if_committed_late", late, "pending", r.pending.Load(), "dropped", dropped, "counts", strings.Join(parts, "; "),
		"adds", claimAdds.String(),
		"claims_untracked", claimsUntracked.Load(), "claims_dropped", claimDrops.String(), "claims_failed", claimsFailed.Load(),
		"claims_abandoned", claimsAbandoned.Load(), "claims_gate_busy", claimsGateBusy.Load())
	return cur
}
