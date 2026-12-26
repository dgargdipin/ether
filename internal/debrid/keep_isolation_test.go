package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// keepLinkRefusalKinds answer a file link with a refusal of that file
// (Real-Debrid's unrestrict, AllDebrid's unlock); the other kinds hand
// out links with the item and have no refusal path at the link.
var keepLinkRefusalKinds = []string{"realdebrid", "alldebrid"}

// keepNoPrivateAddKinds send a private torrent only when the account
// already holds it: they have no cache check, and an add of a private
// torrent needs a cached verdict first.
var keepNoPrivateAddKinds = []string{"realdebrid", "alldebrid"}

// keepHashOnlyNotCached read the refusal of a bare-hash add as "not
// cached": Debrid-Link refuses a hash-only add for a torrent it does not
// hold. A private Keep add is hash-only, so there the answer is a cache
// answer (shared on purpose), not a refusal.
var keepHashOnlyNotCached = []string{"debridlink"}

// keepNoRefusalKinds have no refusal answer to an add: Debridge answers
// only cached or not.
var keepNoRefusalKinds = []string{"debridge"}

// keepFixtureOnlyRefusalKinds refuse only in the fixture: the HTTP plugin
// contract has no refusal answer (its 409 is "not cached" and does not say
// whether an upstream add was made, so it holds the hash for the window,
// K1). The fixture's plugin is a Go provider returning ErrAddRefused, a
// shape only a provider registered in Go can produce. Its rows prove the
// mechanism, not a real plugin's answer.
var keepFixtureOnlyRefusalKinds = []string{"plugin"}

// unresolvedSends is 1 while the account holds evidence of an unresolved
// Keep send of hash (which holds a Play on that hash), else 0.
func unresolvedSends(e *entry, hash string) int {
	p := e.api
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.keepSends[hash]; ok {
		return 1
	}
	return 0
}

// health is the provider health Play's breaker reads.
func health(e *entry) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fmt.Sprintf("failures=%d breaker=%q", e.failures, e.state)
}

func seedFailures(e *entry, n int) {
	e.mu.Lock()
	e.failures = n
	e.mu.Unlock()
}

// keepRemembered reports whether Keep's own state holds the refusal: a
// mark, a counted refusal or a wait.
func keepRemembered(t *testing.T, s *Service, now time.Time) bool {
	t.Helper()
	st, err := s.readKeepState(t.Context(), s.active()[0])
	if err != nil {
		t.Fatal(err)
	}
	return len(st.Marks) > 0 || st.Refusals > 0 || st.Rung > 0 || st.Until.After(now)
}

// Item: a Keep refusal is classified where the provider answered, before
// any conversion on the way back (a private release's not-cached
// conversion, the answer cache's blocked-hash and blocked-file rewrites).
// One row per kind, public and private, at the add and at the file link:
// the refusal reaches Keep as a refusal, Keep remembers it, and Play's
// state (marks, answers, known-uncached, pause, health) is unchanged.
func TestKeepRefusalBeforeConversion(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, private := range []bool{false, true} {
			for _, at := range []string{"add", "link"} {
				for _, side := range []string{"memory", "database"} {
					name := fmt.Sprintf("%s/private=%v/%s/%s", kind, private, at, side)
					t.Run(name, func(t *testing.T) {
						if at == "link" && !slices.Contains(keepLinkRefusalKinds, kind) {
							t.Skip("no refusal path at the link on this kind")
						}
						if slices.Contains(keepFixtureOnlyRefusalKinds, kind) {
							t.Log("fixture-only refusal: the plugin contract has no refusal answer; this row tests the mechanism")
						}
						if slices.Contains(keepNoRefusalKinds, kind) {
							t.Skip("no refusal answer to an add on this kind")
						}
						state := "refuse"
						if at == "link" {
							state = "blockfile"
						}
						if private && slices.Contains(keepNoPrivateAddKinds, kind) && at == "add" {
							t.Skip("no private add on this kind without the account holding it")
						}
						if private && kind == "premiumize" {
							t.Skip("a cached private torrent is served without an add on this kind")
						}
						f := newLifecycle(t, kind, state)
						f.cached.Store(private) // a private torrent is only sent when cached
						held := private && slices.Contains(keepNoPrivateAddKinds, kind)
						f.listed.Store(held) // there: the account holds it, so only its link is asked
						var s *Service
						if side == "database" {
							s = keepAll(f.service(store.OpenTest(t), nil))
						} else {
							s = keepAll(f.service(nil, nil))
						}
						e := s.active()[0]
						seedFailures(e, 2)
						h := keepHash(1)
						f.hash.Store(h)
						before := playState(t, s, f.clock.now(), h)
						// Without a database Keep sends no uncached TorBox add.
						download := kind != "torbox" || side == "database"
						_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: h, Name: "Film", Private: private}, Download: download}))
						if f.adds.Load() == 0 && !held {
							t.Fatalf("no add sent: %v", err)
						}
						if private && slices.Contains(keepHashOnlyNotCached, kind) {
							if keepRefused(err) || !errors.Is(err, core.ErrNotCached) || keepRemembered(t, s, f.clock.now()) {
								t.Errorf("hash-only add refused: want a not-cached answer, got %v", err)
							}
							return
						}
						if !keepRefused(err) {
							t.Errorf("Keep got %v, not the refusal", err)
						}
						if !keepRemembered(t, s, f.clock.now()) {
							t.Errorf("Keep did not remember its refusal (%v)", err)
						}
						if n := unresolvedSends(e, h); n != 0 {
							t.Errorf("a refused Keep add left its send evidence: Play on this hash would be held")
						}
						if after := playState(t, s, f.clock.now(), h); after != before {
							t.Errorf("Keep's refusal changed Play's state:\n before %s\n after  %s", before, after)
						}
						// At the link the add itself succeeded: a real success may
						// reset the failure count (the success direction).
						if at == "add" && health(e) != `failures=2 breaker=""` {
							t.Errorf("Keep's refusal moved Play's health: %s", health(e))
						}
						if at == "link" && !healthNoWorse(`failures=2 breaker=""`, health(e)) {
							t.Errorf("Keep's file refusal made Play's health worse: %s", health(e))
						}
					})
				}
			}
		}
	}
}

// Item: the last check before an add leaves (the class still on, no Play
// waiting at the account) runs after all the blocking work of the send,
// right before the request, on every kind. A refused last check leaves
// no unresolved-send record and no claim of a send.
func TestKeepLastCheckBeforeSend(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, what := range []string{"switched-off", "play-waiting"} {
			t.Run(kind+"/"+what, func(t *testing.T) {
				f := newLifecycle(t, kind, "pending")
				db := store.OpenTest(t)
				s := keepAll(f.service(db, nil))
				e := s.active()[0]
				fired := 0
				s.keepBeforeSend = func() {
					fired++
					if what == "switched-off" {
						s.keepAdds.set(false, keepClass(kind))
						return
					}
					e.sem.mu.Lock()
					e.sem.waiting++
					e.sem.mu.Unlock()
				}
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: true}))
				want := ErrKeepAddsOff
				if what == "play-waiting" {
					want = core.ErrWaitingForSlot
				}
				if fired == 0 || f.adds.Load() != 0 || !errors.Is(err, want) {
					t.Fatalf("last check fired %d times; %v, sent %d", fired, err, f.adds.Load())
				}
				if p := e.api; p != nil {
					p.mu.Lock()
					n := len(p.keepSends)
					p.mu.Unlock()
					if n != 0 {
						t.Errorf("%d unresolved sends left", n)
					}
				}
				flushClaims(t, s.claims)
				var sent int
				if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_torrents WHERE claimed_by LIKE 'sent/%'`).Scan(&sent); err != nil {
					t.Fatal(err)
				}
				var claims int
				if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_claims WHERE state NOT IN ('not-added','refused')`).Scan(&claims); err != nil {
					t.Fatal(err)
				}
				if sent != 0 || claims != 0 {
					t.Errorf("a refused last check left %d sent claims and %d claim rows", sent, claims)
				}
			})
		}
	}
}

// A refusal Play already learned (a blocked or too-large answer, a
// refused mark) that a Keep add on the same hash meets is Keep's too, from
// the point it is answered from memory: Keep's add writes nothing for Play
// on top of it (no known-uncached mark once Play's own has run out), and
// a private release's conversion does not turn it into a cache answer.
func TestKeepMeetsPlaysRemembered(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, private := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/private=%v", kind, private), func(t *testing.T) {
				if slices.Contains(keepNoRefusalKinds, kind) {
					t.Skip("no refusal answer to an add on this kind")
				}
				if private && kind == "premiumize" {
					t.Skip("a cached private torrent is served without an add on this kind")
				}
				if private && slices.Contains(keepHashOnlyNotCached, kind) {
					t.Skip("a refused bare-hash add is a not-cached answer on this kind (shared on purpose)")
				}
				f := newLifecycle(t, kind, "refuse")
				f.cached.Store(private)
				s := keepAll(f.service(store.OpenTest(t), nil))
				e := s.active()[0]
				if err := f.run(core.WithExplicitPlay(t.Context()), s); err == nil {
					t.Fatal("Play's add was not refused")
				}
				// Past Play's own short marks (the fixture's uncached TTL is
				// one second), inside the remembered answer.
				f.clock.add(2 * time.Second)
				clearWallWindows(t, s)
				before := playState(t, s, f.clock.now(), f.cur())
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: f.cur(), Name: "Film", Private: private}, Download: kind != "torbox"}))
				if after := playState(t, s, f.clock.now(), f.cur()); after != before {
					t.Errorf("Keep on a hash Play saw refused changed Play's state (%v):\n before %s\n after  %s", err, before, after)
				}
				switch {
				case private && kind == "plugin":
					// The fixture plugin's refusal is remembered as a cold answer
					// (a cache answer, shared); a cached-only private Keep add
					// takes it as not cached and sends nothing.
					if keepRefused(err) || !errors.Is(err, core.ErrNotCached) || f.adds.Load() != 1 {
						t.Errorf("Keep on a remembered cold answer: %v, sent %d", err, f.adds.Load()-1)
					}
				case !keepRefused(err) || !keepRemembered(t, s, f.clock.now()):
					t.Errorf("Keep met Play's refusal but recorded nothing: %v", err)
				}
			})
		}
	}
	// A blocked-hash or too-large answer the account remembers is answered
	// before any request: Keep records it as its own refusal too.
	for _, kind := range lifecycleKinds {
		for _, verdict := range []string{answerBlockedHash, answerTooLarge} {
			t.Run(fmt.Sprintf("%s/remembered-%v", kind, verdict), func(t *testing.T) {
				f := newLifecycle(t, kind, "pending")
				s := keepAll(f.service(store.OpenTest(t), nil))
				e := s.active()[0]
				if e.api == nil || kind == "debridge" {
					t.Skip("no remembered answers on this kind")
				}
				e.api.writeAnswer(t.Context(), answerKey{hash: testHash}, learnedAnswer{verdict: verdict, expires: f.clock.now().Add(time.Hour)}, f.clock.now())
				before := playState(t, s, f.clock.now(), testHash)
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: kind != "torbox"}))
				if f.adds.Load() != 0 || !keepRefused(err) {
					t.Fatalf("Keep on a remembered refusal: %v, sent %d", err, f.adds.Load())
				}
				if !keepRemembered(t, s, f.clock.now()) {
					t.Errorf("Keep met a remembered refusal but recorded nothing: %v", err)
				}
				if after := playState(t, s, f.clock.now(), testHash); after != before {
					t.Errorf("Play's state changed:\n before %s\n after  %s", before, after)
				}
			})
		}
	}
}

// K1: a Keep send the provider did not answer (a server error, a transport
// error) is unknown: its evidence stays for up to three minutes and holds
// a Play on the same hash, which sends nothing meanwhile (accepted, and on
// R9's allowlist). This row shows the hold is the evidence's, not a mark.
func TestKeepUnansweredSendHoldsSameHash(t *testing.T) {
	for _, kind := range lifecycleKinds {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "broken")
			s := keepAll(f.service(store.OpenTest(t), nil))
			e := s.active()[0]
			_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: kind != "torbox"}))
			held := unresolvedSends(e, testHash)
			f.state.Store("pending")
			clearWallWindows(t, s)
			adds := f.adds.Load()
			perr := f.run(core.WithExplicitPlay(t.Context()), s)
			t.Logf("Keep %v; evidence %d; Play %v, sent %d", err, held, perr, f.adds.Load()-adds)
			if held != 1 || f.adds.Load() != adds {
				t.Errorf("an unanswered Keep send: evidence %d, Play on the same hash sent %d (want held)", held, f.adds.Load()-adds)
			}
			f.clock.add(keepSendWindow + time.Second)
			clearWallWindows(t, s)
			adds = f.adds.Load()
			err = f.run(core.WithExplicitPlay(t.Context()), s)
			if f.adds.Load() == adds || unresolvedSends(e, testHash) != 0 {
				t.Errorf("after the window Play is still held: %v, sent %d, evidence %d", err, f.adds.Load()-adds, unresolvedSends(e, testHash))
			}
		})
	}
}

// Torrin's two answers about a private torrent ("not supported yet", "needs
// a paid plan") are answers about the torrent on that provider, like a
// not-cached answer (shared on purpose, as Debrid-Link's bare-hash one):
// not a refusal for Keep, no refusal mark for Play, and the send's
// evidence clears (the provider answered).
func TestKeepTorrinPrivateAnswers(t *testing.T) {
	for _, state := range []string{"private-unsupported", "private-paid"} {
		t.Run(state, func(t *testing.T) {
			f := newLifecycle(t, "torrin", state)
			f.cached.Store(true)
			s := keepAll(f.service(store.OpenTest(t), nil))
			e := s.active()[0]
			_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film", Private: true}}))
			if f.adds.Load() == 0 || !errors.Is(err, core.ErrPrivateUncached) || keepRefused(err) || keepRemembered(t, s, f.clock.now()) {
				t.Fatalf("Torrin's private answer: %v (sent %d)", err, f.adds.Load())
			}
			st := playState(t, s, f.clock.now(), testHash)
			if strings.Contains(st, "refused:") || strings.Contains(st, "=blocked") || strings.Contains(st, "=too_large") || unresolvedSends(e, testHash) != 0 {
				t.Errorf("Torrin's private answer left a refusal for Play or the send's evidence: %s", st)
			}
		})
	}
}

// Torrin answers a job submit with 409 in two ways. "not cached" is a
// definitive answer and clears the Keep send's record; "job not complete"
// reads as a job for the torrent already existing, so for Keep it is not
// proof that nothing was added: the record stays and a Play on the same
// hash is held for the window (Keep may only be more conservative than
// Play). Both stay "not cached" for Play.
func TestKeepTorrinConflictAnswers(t *testing.T) {
	for _, c := range []struct {
		state string
		held  int
	}{{"conflict-not-cached", 0}, {"job-not-complete", 1}} {
		t.Run(c.state, func(t *testing.T) {
			f := newLifecycle(t, "torrin", c.state)
			s := keepAll(f.service(store.OpenTest(t), nil))
			e := s.active()[0]
			_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: true}))
			if f.adds.Load() != 1 || !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("Keep: %v (sent %d)", err, f.adds.Load())
			}
			if got := unresolvedSends(e, testHash); got != c.held {
				t.Errorf("send record %d, want %d", got, c.held)
			}
		})
	}
	// Play sees both answers exactly as before: the provider error is the
	// not-cached sentinel itself, and a Play add gets the same error text for
	// either 409.
	if err := torrinStatusError(http.StatusConflict, "job not complete"); err != core.ErrNotCached { //nolint:errorlint // identity with the base value is the point
		t.Errorf("Torrin's job-not-complete answer is %v, want the not-cached sentinel", err)
	}
	var texts []string
	for _, state := range []string{"conflict-not-cached", "job-not-complete"} {
		f := newLifecycle(t, "torrin", state)
		s := f.service(store.OpenTest(t), nil)
		err := f.run(core.WithExplicitPlay(t.Context()), s)
		if !errors.Is(err, core.ErrNotCached) {
			t.Errorf("Play on %s: %v", state, err)
		}
		texts = append(texts, fmt.Sprint(err))
	}
	const base = "not cached by any debrid provider: not available yet" // Play's error for either 409 before this change
	for _, got := range texts {
		if got != base {
			t.Errorf("Play's error for a Torrin 409 is %q, want %q as before", got, base)
		}
	}
}

// A Keep add stopped by the last check after its sent claim was written
// was never sent. With two nodes, a Play on the same hash may take that
// claim over (to reconcile) before Keep withdraws it, or after; either way
// nothing may stay to hold Play. Here the Play released the claim already
// (to sent/keep/pending) or runs on Keep's own node; a later Play adds at
// once. dispatch-guard checks the last guard alone: a request that took the
// claim over and still holds it as a reconciler when it reaches the
// dispatch goes on once Keep withdrew. The Play still reconciling through
// its real acquisition is TestKeepHandBackThroughAcquire.
func TestKeepWithdrawAfterTakeover(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, when := range []string{"play-released", "same-node", "dispatch-guard"} {
			t.Run(kind+"/"+when, func(t *testing.T) {
				f := newLifecycle(t, kind, "pending")
				a, b := f.nodes(true)
				keepAll(a)
				ea, eb := a.active()[0], b.active()[0]
				var playCtx context.Context
				var release func()
				a.keepBeforeSend = func() {
					if when == "dispatch-guard" {
						playCtx = context.WithValue(core.WithExplicitPlay(t.Context()), keepGuardKey{}, &keepGuard{db: b.db, provider: eb.config().ID, hash: testHash})
						var err error
						if _, release, err = b.claimAdd(playCtx, eb, testHash); err != nil || !clusterGuard(playCtx).reconciling() {
							t.Fatalf("Play did not take the sent claim over: %v", err)
						}
						a.keepAdds.set(false, keepClass(kind))
						return
					}
					// same-node: the Play on Keep's own node also takes the
					// hash from Keep there, which cancels Keep's context; the
					// withdrawal must not depend on it.
					node := b
					if when == "same-node" {
						node = a
					}
					if err := f.run(core.WithExplicitPlay(t.Context()), node); !errors.Is(err, errKeepUnconfirmed) {
						t.Errorf("Play during Keep's send: %v (want held)", err)
					}
					a.keepAdds.set(false, keepClass(kind))
				}
				_, err := a.AcquireForKeep(t.Context(), ea.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: kind != "torbox"}))
				// The add stops at the last check; Keep then sees its claim taken
				// over, so it may report that instead of the switch.
				if err == nil || f.adds.Load() != 0 {
					t.Fatalf("Keep: %v, sent %d", err, f.adds.Load())
				}
				if when == "dispatch-guard" {
					if err := guardDispatch(playCtx); err != nil {
						t.Errorf("the request that took the claim over is held at its dispatch after Keep withdrew: %v", err)
					}
					release()
				}
				if held := sendClaims(t, b); held != 0 {
					t.Errorf("%d send or reconcile claims left after a withdrawn Keep add", held)
				}
				f.state.Store("ready")
				adds := f.adds.Load()
				// (A Premiumize hit is served without an add.)
				if err := f.run(core.WithExplicitPlay(t.Context()), b); err != nil || f.adds.Load() == adds && kind != "premiumize" {
					t.Errorf("a later Play is held: %v, sent %d", err, f.adds.Load()-adds)
				}
			})
		}
	}
}

// sendClaims counts the claims that hold a hash as sent: a Keep send's own,
// or one a Play took over to reconcile it.
func sendClaims(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_torrents WHERE claimed_by LIKE 'sent/%' OR claimed_by LIKE 'reconcile/%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// holdHash parks every acquisition of hash on s's account at the hash lock
// (as a Play already acquiring it would) until the returned func runs.
func holdHash(t *testing.T, s *Service, hash string) func() {
	t.Helper()
	p := s.active()[0].api
	o := &hashOwner{p: p, hash: hash, done: make(chan struct{})}
	p.mu.Lock()
	if p.acquiring == nil {
		p.acquiring = make(map[string]*hashOwner)
	}
	if p.acquiring[hash] != nil {
		p.mu.Unlock()
		t.Fatal("hash already held")
	}
	p.acquiring[hash] = o
	p.mu.Unlock()
	return o.release
}

// A Keep send withdrawn before it left (stopped by the last check) hands the
// claim back to the Play on another node that took it over, wherever that
// Play is in its real acquisition: before it reconciles, or while its
// reconciling request is out (the account list or Find, Premiumize's cache
// check). That Play then goes on as an ordinary acquisition under its own
// permissions: it adds once, reuses an item the list shows, serves a
// Premiumize cache hit, and a cached-only Play still never transfers. A
// Debridge stream refresh likewise. A Keep send that left and got no answer
// is not handed back: the Play is held and sends nothing.
func TestKeepHandBackThroughAcquire(t *testing.T) {
	type form struct {
		kind, when  string
		cached      bool  // the account's cache check reports the hash cached
		cachedOnly  bool  // the Play is a cached-only acquisition
		private     bool  // a private torrent: cached at first, then the reconciling cache check misses
		unsupported bool  // the plugin's Find cannot answer
		refresh     bool  // a Debridge stream refresh instead of an acquisition
		then        bool  // afterwards the cache misses and another Play comes inside the window
		adds        int32 // provisioning requests the Play sends
		err         error // the Play's error; nil: served
	}
	var forms []form
	for _, kind := range lifecycleKinds {
		served := error(nil)
		if kind == "premiumize" {
			served = core.ErrNotCached // a transfer is queued; Play never waits for it
		}
		forms = append(forms, form{kind: kind, when: "before", adds: 1, err: served},
			form{kind: kind, when: "unanswered", err: errKeepUnconfirmed})
		switch kind {
		case "debridge":
			// Debridge has no reconciling request: it refuses at once.
			forms = append(forms, form{kind: kind, when: "before", refresh: true, adds: 1})
		case "premiumize":
			forms = append(forms, form{kind: kind, when: "miss", adds: 1, err: served},
				form{kind: kind, when: "miss", cached: true},
				form{kind: kind, when: "miss", cachedOnly: true, err: core.ErrNotCached},
				// Private: preparation made it cached-only; it stays so.
				form{kind: kind, when: "miss", cached: true, private: true, err: core.ErrPrivateUncached},
				// A cache hit serves the Play but says nothing about Keep's
				// unanswered transfer, which keeps holding the next Play.
				form{kind: kind, when: "unanswered", cached: true, then: true})
		default:
			forms = append(forms, form{kind: kind, when: "miss", adds: 1}, form{kind: kind, when: "found"})
		}
		switch kind {
		case "realdebrid":
			// The Play remembers a torrent that is gone, so it re-adds under
			// the claim it already holds.
			forms = append(forms, form{kind: kind, when: "readd", adds: 1})
		case "plugin":
			forms = append(forms, form{kind: kind, when: "miss", unsupported: true, adds: 1})
		}
	}
	for _, c := range forms {
		name := fmt.Sprintf("%s/%s/cached=%t/cached-only=%t/private=%t/unsupported=%t/refresh=%t/then=%t", c.kind, c.when, c.cached, c.cachedOnly, c.private, c.unsupported, c.refresh, c.then)
		t.Run(name, func(t *testing.T) {
			f := newLifecycle(t, c.kind, "pending")
			a, b := f.nodes(true)
			keepAll(a)
			ea, eb := a.active()[0], b.active()[0]
			took := func() bool { // a Play on b took Keep's sent claim over
				var n int
				err := b.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM debrid_torrents WHERE claimed_by LIKE 'reconcile/%'`).Scan(&n)
				return err == nil && n == 1
			}
			wait := func(what string, done func() bool) {
				for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("no %s", what)
					}
				}
			}
			play := make(chan error, 1)
			startPlay := func() {
				ctx := core.WithExplicitPlay(t.Context())
				go func() {
					var err error
					switch {
					case c.refresh:
						_, err = b.relink(ctx, eb, Payload{Provider: eb.config().ID, Kind: c.kind, InfoHash: testHash, TorrentID: testHash, Magnet: bareMagnet(testHash), Path: "Film.mkv", Size: 2000000000})
					case c.cachedOnly, c.private:
						_, err = b.acquireOn(ctx, eb, Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), Private: c.private}, acquireReq(false).Choose, !c.cachedOnly, false)
					default:
						err = f.run(ctx, b)
					}
					play <- err
				}()
			}
			withdrawn := make(chan struct{})
			var release func()
			a.keepBeforeSend = func() {
				// Keep's own checks are behind it: from here the account
				// answers as the form needs.
				if c.kind != "premiumize" {
					f.state.Store("ready")
				}
				f.cached.Store(c.cached)
				f.unsupported.Store(c.unsupported)
				if c.when == "readd" {
					eb.api.writeAnswer(t.Context(), answerKey{hash: testHash}, learnedAnswer{verdict: answerPending, torrentID: "88"}, f.clock.now())
				}
				if c.when == "miss" || c.when == "found" {
					var once atomic.Bool
					out := make(chan struct{})
					hold := func() {
						if !took() || !once.CompareAndSwap(false, true) {
							return
						}
						close(out)
						<-withdrawn
						f.listed.Store(c.when == "found")
						if c.private {
							f.cached.Store(false)
						}
					}
					f.hold.Store(&hold)
					startPlay()
					select {
					case <-out:
					case err := <-play:
						t.Fatalf("the Play ended before its reconciling request: %v", err)
					case <-time.After(10 * time.Second):
						t.Fatal("no reconciling request")
					}
				} else if c.when == "unanswered" {
					// Keep's add leaves; while it is in flight the Play takes
					// the sent claim over, and the add gets no answer.
					var once atomic.Bool
					hold := func() {
						if !once.CompareAndSwap(false, true) {
							return
						}
						release = holdHash(t, b, testHash)
						startPlay()
						wait("takeover", took)
						f.state.Store("broken")
					}
					f.hold.Store(&hold)
					return
				} else {
					release = holdHash(t, b, testHash)
					startPlay()
					wait("takeover", took)
				}
				a.keepAdds.set(false, keepClass(c.kind))
			}
			_, kerr := a.AcquireForKeep(t.Context(), ea.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: c.kind != "torbox"}))
			keepAdds := f.adds.Load()
			want := int32(0) // Keep's send is withdrawn before it leaves
			if c.when == "unanswered" {
				want = 1
			}
			if keepAdds != want || kerr == nil {
				t.Fatalf("Keep: %v, sent %d (want %d)", kerr, keepAdds, want)
			}
			close(withdrawn)
			if release != nil {
				release()
			}
			var err error
			select {
			case err = <-play:
			case <-time.After(30 * time.Second):
				t.Fatal("the Play did not finish")
			}
			sent := f.adds.Load() - keepAdds
			if sent != c.adds || !errors.Is(err, c.err) || c.err == nil && err != nil {
				t.Errorf("the Play that took Keep's claim over: %v, sent %d (want %v, sent %d)", err, sent, c.err, c.adds)
			}
			held := sendClaims(t, b)
			switch {
			case c.when != "unanswered" && held != 0:
				t.Errorf("%d send or reconcile claims left after the hand-back", held)
			case c.when == "unanswered" && held != 1:
				t.Errorf("%d send claims after the Play (want Keep's unanswered send still held)", held)
			}
			if c.then {
				f.cached.Store(false)
				before := f.adds.Load()
				if err := f.run(core.WithExplicitPlay(t.Context()), b); !errors.Is(err, errKeepUnconfirmed) || f.adds.Load() != before {
					t.Errorf("a later Play inside the window: %v, sent %d (want held, nothing sent)", err, f.adds.Load()-before)
				}
			}
		})
	}
}

// The last check reads the provider switch after the check for a waiting
// Play, which takes the account's locks and may wait for them: a switch
// turned off meanwhile is still seen.
func TestKeepLastCheckReadsSwitchLast(t *testing.T) {
	sw := &keepSwitch{}
	sw.set(true, "")
	ticket := &keepTicket{purpose: KeepPurposeNew, sw: sw, authorize: func(context.Context, KeepDispatch) error { return nil }, waiting: func() bool {
		sw.set(false, "")
		return false
	}}
	ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, ticket)
	if err := keepLastCheck(ctx); !errors.Is(err, ErrKeepAddsOff) {
		t.Fatalf("switch turned off while the Play check ran: %v", err)
	}
}

// Debridge answers two things about the account itself, whatever the
// request: no upstream provider is configured, or the month's byte cap is
// used up. Either stops every stream request on the account until an
// account check (or the next month) clears it, Play's too. They stay
// shared on purpose (R9 allowlist): Play's own first request would get the
// same answer, so a Keep add only lets Play learn it without asking.
func TestKeepDebridgeAccountAnswers(t *testing.T) {
	for _, c := range []struct {
		state string
		want  error
	}{{"no-upstream", errDebridgeNoUpstream}, {"quota", errDebridgeQuota}} {
		t.Run(c.state, func(t *testing.T) {
			f := newLifecycle(t, "debridge", c.state)
			s := keepAll(f.service(store.OpenTest(t), nil))
			e := s.active()[0]
			_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: true}))
			if f.adds.Load() != 1 || !errors.Is(err, c.want) {
				t.Fatalf("Keep: %v, sent %d", err, f.adds.Load())
			}
			f.state.Store("ready")
			f.hash.Store(strings.Repeat("cd", 20)) // another torrent: the answer is the account's
			if err := f.run(core.WithExplicitPlay(t.Context()), s); !errors.Is(err, c.want) || f.adds.Load() != 1 {
				t.Errorf("Play after Keep learned the account answer: %v, sent %d (want the same answer, nothing sent)", err, f.adds.Load()-1)
			}
		})
	}
}
