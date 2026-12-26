package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// refuse answers an add with each provider's own refusal of that
// torrent, as its adapter classifies it: Real-Debrid's add decline (451),
// a blocked or infringing torrent, a too-large torrent (TorBox), a
// refused add (Debrid-Link).
func (f *lifecycleAccount) refuse(w http.ResponseWriter) {
	switch f.kind {
	case "realdebrid":
		w.WriteHeader(http.StatusUnavailableForLegalReasons)
		fmt.Fprint(w, `{"error":"infringing_file","error_code":35}`)
	case "alldebrid":
		fmt.Fprint(w, `{"status":"error","error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}`)
	case "torbox":
		fmt.Fprint(w, `{"success":false,"error":"DOWNLOAD_TOO_LARGE","detail":"too large for this plan"}`)
	case "debridlink":
		fmt.Fprint(w, `{"success":false,"error":"notAddTorrent"}`)
	case "offcloud":
		fmt.Fprint(w, `{"error":"blocked (dmca)"}`)
	case "torrin":
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"content blocked by safety policy"}`)
	default: // premiumize; Debridge has no refusal answer and reads this as an unexpected status
		w.WriteHeader(http.StatusUnavailableForLegalReasons)
		fmt.Fprint(w, `{}`)
	}
}

// keepAll switches every Keep class on: the admission rules are tested
// with adds on, since with them off nothing is ever sent.
func keepAll(s *Service) *Service {
	s.keepAdds.set(true, "realdebrid", "alldebrid", "torbox", "debridlink", "offcloud", "premiumize", "torrin", "debridge", "plugin")
	return s
}

// playState is the state Ether's own Play reads before an add on the
// account, for the given hashes: the account's add pause and its
// refusal count, every remembered refusal of a hash (in memory and in
// the account's answers), the Real-Debrid add wait, ladder and marks,
// and the account cooldown. Allowance windows are not in it: they are
// shared on purpose (see keepSharedState).
func playState(t *testing.T, s *Service, now time.Time, hashes ...string) string {
	t.Helper()
	e := s.active()[0]
	var b strings.Builder
	e.mu.Lock()
	fmt.Fprintf(&b, "pause=%v refusals=%d;", e.addsUntil.After(now), e.addRefusals)
	e.mu.Unlock()
	for _, h := range hashes {
		if s.refusedFor(e.config().ID, h) {
			fmt.Fprintf(&b, " refused:%s", h[:6])
		}
		if s.KnownUncached(h) {
			fmt.Fprintf(&b, " uncached:%s", h[:6])
		}
		if e.api == nil {
			continue
		}
		if a := e.api.answer(t.Context(), answerKey{hash: h}, now); a.refusal() != nil {
			fmt.Fprintf(&b, " answer:%s=%s", h[:6], a.verdict)
		}
	}
	if p := e.api; p != nil {
		fmt.Fprintf(&b, "; until=%v", p.retryAt().After(now))
		var st rdAddState
		if p.hasRDAddDB() {
			var err error
			if st, err = readRDAddState(t.Context(), p.answers.db, p.identity); err != nil {
				t.Fatal(err)
			}
		} else {
			p.mu.Lock()
			st = p.rdAdds
			p.mu.Unlock()
		}
		fmt.Fprintf(&b, "; rd wait=%v allowPlay=%v rung=%d marks=%d", st.Until.After(now), st.AllowPlay, st.Rung, len(st.Marks))
	}
	return b.String()
}

func keepHash(i int) string { return strings.Repeat(fmt.Sprintf("%02x", 0x10+i), 20) }

// R1: ten Keep refusals in a row on any provider leave Play's next add,
// on the same hash and on another one, neither delayed nor blocked, and
// leave Ether's own Play state and provider health exactly as they were.
// Play is checked right after the tenth refusal, before any of Play's
// short pauses (a refused add's 5-minute skip, the 3-minute unresolved
// send) could have run out, and again 16 minutes later. Between Keep's
// adds the clock steps past Keep's own waits; the shared per-minute
// windows are emptied throughout (allowlisted: they model the provider's
// rate), so no wait in this test is a permitted one.
func TestKeepRefusalsLeavePlayAlone(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, side := range []string{"memory", "database"} {
			t.Run(kind+"/"+side, func(t *testing.T) {
				if slices.Contains(keepFixtureOnlyRefusalKinds, kind) {
					t.Log("fixture-only refusal: the plugin contract has no refusal answer; this row tests the mechanism")
				}
				f := newLifecycle(t, kind, "refuse")
				var s *Service
				if side == "database" {
					s = f.service(store.OpenTest(t), nil)
				} else {
					s = f.service(nil, nil)
				}
				keepAll(s)
				e := s.active()[0]
				if p := e.api; p != nil {
					p.rdNow = f.clock.now
				}
				seedFailures(e, 2)
				others := []string{strings.Repeat("cd", 20), strings.Repeat("ce", 20)}
				var hashes []string
				for i := range 10 {
					hashes = append(hashes, keepHash(i))
				}
				all := append(slices.Clone(hashes), others...)
				before := playState(t, s, f.clock.now(), all...) + " " + health(e)
				sent := int32(0)
				for i, h := range hashes {
					f.hash.Store(h)
					adds := f.adds.Load()
					// Without a database Keep cannot count Play's uncached
					// TorBox adds, so it sends none: a cached add there.
					download := kind != "torbox" || side == "database"
					_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: h, Name: "Film"}, Download: download}))
					if err == nil || !keepRefused(err) && !slices.Contains(keepNoRefusalKinds, kind) {
						t.Fatalf("Keep add %d was not refused: %v", i, err)
					}
					sent += f.adds.Load() - adds
					if i < len(hashes)-1 {
						f.clock.add(16 * time.Minute)
					}
					clearWallWindows(t, s)
				}
				if sent != 10 {
					t.Fatalf("%d of ten Keep refusals reached the provider", sent)
				}
				if after := playState(t, s, f.clock.now(), all...) + " " + health(e); after != before {
					t.Errorf("Keep refusals changed Play's state:\n before %s\n after  %s", before, after)
				}
				f.state.Store("pending") // a Play add that must reach the provider
				for round, play := range [][]string{{hashes[9], others[0]}, {hashes[0], others[1]}} {
					if round == 1 {
						f.clock.add(16 * time.Minute)
					}
					for _, h := range play {
						clearWallWindows(t, s)
						f.hash.Store(h)
						adds := f.adds.Load()
						ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 5*time.Second)
						start := time.Now()
						err := f.run(ctx, s)
						cancel()
						if f.adds.Load() == adds || time.Since(start) > 2*time.Second {
							t.Errorf("round %d: Play on %s after Keep refusals: %v, sent %d, took %v", round, h[:6], err, f.adds.Load()-adds, time.Since(start))
						}
					}
				}
			})
		}
	}
}

func TestKeepAdmissionTable(t *testing.T) {
	if keep.MaxAdds != keepSendCap {
		t.Fatal("Keep send caps disagree")
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}
	for _, kind := range lifecycleKinds {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			s := f.service(nil, nil)
			id := s.active()[0].config().ID
			// Off by default: nothing is sent.
			if _, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel})); !errors.Is(err, ErrKeepAddsOff) || f.adds.Load() != 0 {
				t.Fatalf("switched off: %v, sent %d", err, f.adds.Load())
			}
			// An unadmitted Keep add is refused at the gate itself.
			// (A Premiumize cache hit adds nothing and is served.)
			if err := f.run(core.WithKeepAdd(t.Context()), s); err == nil && kind != "premiumize" || f.adds.Load() != 0 {
				t.Fatalf("unadmitted Keep add: %v, sent %d", err, f.adds.Load())
			}
			keepAll(s)
			for _, tc := range []struct {
				name string
				req  KeepAdd
				want error
			}{
				{"bad purpose", KeepAdd{Purpose: "play", Release: rel}, nil},
				{"cap", KeepAdd{Purpose: KeepPurposeRestore, Release: rel, Sends: keep.MaxAdds}, ErrKeepSendCap},
				{"backup with the setting off", KeepAdd{Purpose: KeepPurposeNew, Release: rel, Backup: true, Hinted: true}, ErrKeepBackupRefused},
				{"vetoed", KeepAdd{Purpose: KeepPurposeNew, Release: rel, Recheck: func(context.Context) error { return core.ErrNotAvailable }}, core.ErrNotAvailable},
			} {
				_, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(tc.req))
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || f.adds.Load() != 0 {
					t.Errorf("%s: %v, sent %d", tc.name, err, f.adds.Load())
				}
			}
		})
	}
}

func TestKeepBackupRule(t *testing.T) {
	kinds := slices.Concat(lifecycleKinds, []string{"plugin:x", "usenet"})
	for _, kind := range kinds {
		for _, setting := range []bool{false, true} {
			for _, hinted := range []bool{false, true} {
				for _, download := range []bool{false, true} {
					want := setting && !download && (kind == "torbox" || kind == "realdebrid" && hinted)
					if got := keepBackupAllowed(setting, kind, hinted, download); got != want {
						t.Errorf("%s setting=%v hinted=%v download=%v: %v, want %v", kind, setting, hinted, download, got, want)
					}
				}
			}
		}
	}
}

// R2: while a Play waits on the account, at its request slots or at its
// pacer, a Keep add makes no provider request at all.
func TestKeepYieldsToWaitingPlay(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, where := range []string{"slots", "pacer", "pacer-foreground"} {
			t.Run(kind+"/"+where, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				s := keepAll(f.service(nil, nil))
				e := s.active()[0]
				switch {
				case where == "slots":
					e.sem.mu.Lock()
					e.sem.waiting++
					e.sem.mu.Unlock()
				case e.api == nil:
					t.Skip("no account pacer")
				case where == "pacer":
					e.api.mu.Lock()
					e.api.waiting++
					e.api.mu.Unlock()
				default:
					e.api.mu.Lock()
					e.api.foreground++
					e.api.mu.Unlock()
				}
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}}))
				if !errors.Is(err, core.ErrWaitingForSlot) || f.requests.Load() != 0 {
					t.Fatalf("Keep with a Play waiting: %v, %d requests", err, f.requests.Load())
				}
			})
		}
	}
}

// Keep's own wait and marks: after a refusal Keep sends nothing more on
// the account until its wait ends, nor the refused release until its mark
// ends, and the state survives a restart (a new service on the same
// database).
func TestKeepOwnWaitsSurviveRestart(t *testing.T) {
	for _, kind := range lifecycleKinds {
		t.Run(kind, func(t *testing.T) {
			if kind == "debridge" {
				t.Skip("Debridge's API has no refusal of an add, only not-cached answers")
			}
			f := newLifecycle(t, kind, "refuse")
			db := store.OpenTest(t)
			s := keepAll(f.service(db, nil))
			id := s.active()[0].config().ID
			add := func(s *Service, h string) error {
				f.hash.Store(h)
				_, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeRestore, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: h, Name: "Film"}, Download: true}))
				return err
			}
			if err := add(s, keepHash(0)); err == nil || f.adds.Load() == 0 {
				t.Fatalf("first Keep add: %v, sent %d", err, f.adds.Load())
			}
			restarted := keepAll(f.service(db, nil))
			st, err := restarted.readKeepState(t.Context(), restarted.active()[0])
			if err != nil || len(st.Marks) != 1 {
				t.Fatalf("Keep state after restart: %+v %v", st, err)
			}
			sent := f.requests.Load()
			if err := add(restarted, keepHash(0)); !errors.Is(err, errKeepMarked) && core.SourceRetryAt(err).IsZero() || f.requests.Load() != sent {
				t.Fatalf("refused release after restart: %v, %d requests", err, f.requests.Load()-sent)
			}
		})
	}
}

func TestKeepRefusalLadders(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var rd keepAdmissionState
	var waits []time.Duration
	for i, step := range []time.Duration{0, 3 * time.Minute, 6 * time.Minute, 16 * time.Minute, 2*time.Hour + 32*time.Minute} {
		at := now.Add(step)
		rd.keepRDRefusal(keepHash(i), at)
		waits = append(waits, rd.Until.Sub(at))
	}
	if want := []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute, 2 * time.Minute}; !slices.Equal(waits, want) {
		t.Errorf("Real-Debrid Keep waits %v, want %v", waits, want)
	}
	// Only refusals with no wait before them mark: the first and the one
	// after the ladder ended.
	if len(rd.Marks) != 2 || rd.Marks[0].Hash != keepHash(0) || rd.Marks[1].Hash != keepHash(4) {
		t.Errorf("Real-Debrid Keep marks %+v", rd.Marks)
	}
	var other keepAdmissionState
	waits = waits[:0]
	for i := range 6 {
		at := now.Add(time.Duration(i) * time.Minute)
		other.keepRefusal(keepHash(i), at, addRefusedTTL, true)
		waits = append(waits, max(0, other.Until.Sub(at)))
	}
	if want := []time.Duration{0, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}; !slices.Equal(waits, want) {
		t.Errorf("other Keep waits %v, want %v", waits, want)
	}
}

// R9: generated sequences of Play adds, run once alone and once with Keep
// adds in between: Play's results and Play's state are identical, less
// the allowlist (keepAllowed). Keep's adds are refused at the add or at
// the file link, accepted, or fail; some are hinted; some are on a hash
// Play also adds (only refusals there: a refusal leaves nothing on the
// account, and only on a hash Play has not added yet). Every Keep step
// must reach the provider and get the answer its state gives, unless
// Play's own add pause on the account holds it (Keep reads Play's pause,
// never writes it), so a Keep add that silently sent nothing fails.
//
// Shared with Play on purpose, and so left out of the comparison:
//   - pacer windows: emptied before every step in both runs; the account's
//     per-minute windows model the provider's rate, and Keep takes at
//     most its background share of them (main's ruling);
//   - a provider's own throttle answer (429 or Retry-After), which holds
//     every caller because the provider holds every caller;
//   - provider health in the success direction: a Keep success may reset
//     Play's failure count, never raise it (compared as "never more");
//   - Debridge's two answers about the account itself (no upstream
//     configured, the month's byte cap used up): they stop every stream
//     request on the account, Play's too, as Play's own first request
//     would learn (TestKeepDebridgeAccountAnswers); the fixture here never
//     gives them;
//   - the evidence of a Keep send the provider did not answer (a server
//     or transport error): the send is unknown, so for up to three minutes
//     a Play on that same hash is held (K1; TestKeepUnansweredSendHoldsSameHash).
//     Keep's failing steps here are on hashes Play never adds. A refusal
//     the provider gave clears the evidence at once and is compared;
//   - the rows keepAllowed lists.
func TestKeepDifferentialPlay(t *testing.T) {
	playStates := []string{"ready", "refuse", "pending", "terminal", "blockfile"}
	keepStates := []string{"refuse", "refuse", "ready", "broken", "blockfile"}
	for _, kind := range lifecycleKinds {
		for _, side := range []string{"memory", "database"} {
			// The generated steps must cover each kind of Keep step.
			covered := map[string]int{}
			for seed := range uint64(6) {
				t.Run(fmt.Sprintf("%s/%s/%d", kind, side, seed), func(t *testing.T) {
					rng := rand.New(rand.NewPCG(seed, 0x6b656570))
					type step struct {
						keep   bool
						hash   string
						state  string
						hinted bool
						after  time.Duration
					}
					playHash := func() string { return strings.Repeat(fmt.Sprintf("%02x", 0xa0+rng.IntN(3)), 20) }
					var steps []step
					usedByPlay := map[string]bool{}
					plays, keeps := 0, 0
					for plays < 6 {
						after := time.Duration(rng.IntN(300)) * time.Second
						if keeps < 4 && rng.IntN(2) == 0 {
							st := step{keep: true, hash: keepHash(keeps), state: keepStates[rng.IntN(len(keepStates))], hinted: rng.IntN(2) == 0, after: after}
							if h := playHash(); rng.IntN(3) == 0 && !usedByPlay[h] {
								// A hash Play adds later: only a refusal at the add,
								// which leaves nothing on the account and clears the
								// send's evidence. (A refusal at the file link leaves
								// the added item; a send with no answer keeps its
								// evidence, which holds a Play on that hash: K1.)
								st.hash, st.state = h, "refuse"
							}
							steps = append(steps, st)
							keeps++
							continue
						}
						st := step{hash: playHash(), state: playStates[rng.IntN(len(playStates))], after: after}
						usedByPlay[st.hash] = true
						steps = append(steps, st)
						plays++
					}
					var hashes []string
					keepOnly, played := map[string]bool{}, map[string]bool{}
					for _, st := range steps {
						if !slices.Contains(hashes, st.hash) {
							hashes = append(hashes, st.hash)
						}
						if !st.keep {
							played[st.hash] = true
						}
					}
					for _, st := range steps {
						if st.keep && !played[st.hash] {
							keepOnly[st.hash] = true
						}
						if st.keep {
							covered[st.state]++
							if played[st.hash] {
								covered["same hash as Play"]++
							}
							if st.hinted {
								covered["hinted"]++
							}
						}
					}
					run := func(withKeep bool) (out, healths []string) {
						f := newLifecycle(t, kind, "ready")
						f.clock.t = time.Unix(1_800_000_000, 0)
						var s *Service
						if side == "database" {
							s = f.service(store.OpenTest(t), nil)
						} else {
							s = f.service(nil, nil)
						}
						keepAll(s)
						e := s.active()[0]
						if p := e.api; p != nil {
							p.rdNow = f.clock.now
						}
						seedFailures(e, 2)
						for i, st := range steps {
							f.state.Store(st.state)
							f.hash.Store(st.hash)
							clearWallWindows(t, s)
							if st.keep {
								if withKeep {
									forgetKeepState(t, s)
									adds := f.adds.Load()
									_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: st.hash, Name: "Film"}, Download: kind != "torbox" || side == "database", Hinted: st.hinted}))
									if msg := keepStepWrong(kind, st.state, err, f.adds.Load()-adds); msg != "" {
										t.Fatalf("Keep step %d (%s on %s): %s", i, st.state, st.hash[:4], msg)
									}
								}
							} else {
								adds := f.adds.Load()
								err := f.run(core.WithExplicitPlay(t.Context()), s)
								out = append(out, fmt.Sprintf("play %s %s: err=%v sent=%d | %s | %s", st.hash[:4], st.state, err, f.adds.Load()-adds, playState(t, s, f.clock.now(), hashes...), sharedRows(t, s, keepOnly)))
								healths = append(healths, health(e))
							}
							f.clock.add(st.after)
						}
						return out, healths
					}
					alone, aloneHealth := run(false)
					with, withHealth := run(true)
					for i := range alone {
						if alone[i] != with[i] {
							a, w := strings.Split(alone[i], "; "), strings.Split(with[i], "; ")
							t.Fatalf("Play step %d differs with Keep running:\n only alone %q\n only with  %q", i,
								slices.DeleteFunc(slices.Clone(a), func(x string) bool { return slices.Contains(w, x) }),
								slices.DeleteFunc(slices.Clone(w), func(x string) bool { return slices.Contains(a, x) }))
						}
						if !healthNoWorse(aloneHealth[i], withHealth[i]) {
							t.Fatalf("Play step %d: Keep made Play's provider health worse: alone %s, with %s", i, aloneHealth[i], withHealth[i])
						}
					}
				})
			}
			want := []string{"refuse", "ready", "broken", "blockfile", "hinted", "same hash as Play"}
			for _, w := range want {
				if covered[w] == 0 {
					t.Errorf("%s/%s: no generated Keep step is %q", kind, side, w)
				}
			}
		}
	}
}

// keepStepWrong checks that a Keep step reached the provider and got the
// answer its state gives.
func keepStepWrong(kind, state string, err error, sent int32) string {
	if sent == 0 && (errors.Is(err, errRDAddPaused) || errors.Is(err, errAddsPaused)) {
		return "" // held by Play's own pause on the account
	}
	if sent == 0 && !(kind == "premiumize" && (state == "ready" || state == "blockfile")) {
		return fmt.Sprintf("sent nothing (%v)", err)
	}
	switch {
	case state == "ready", state == "blockfile" && !slices.Contains(keepLinkRefusalKinds, kind):
		if err != nil {
			return fmt.Sprintf("want success, got %v", err)
		}
	case slices.Contains(keepNoRefusalKinds, kind) || state == "broken":
		if err == nil || keepRefused(err) {
			return fmt.Sprintf("want a failure, got %v", err)
		}
	default:
		if !keepRefused(err) {
			return fmt.Sprintf("want a refusal, got %v", err)
		}
	}
	return ""
}

// forgetKeepState clears Keep's own waits and marks, so the next Keep
// step is sent: Keep's state is not Play's, and is not compared.
func forgetKeepState(t *testing.T, s *Service) {
	t.Helper()
	if err := s.updateKeepState(t.Context(), s.active()[0], func(st *keepAdmissionState) bool {
		*st = keepAdmissionState{}
		return true
	}); err != nil {
		t.Fatal(err)
	}
}

// healthNoWorse: with Keep running, Play's failure count may only be
// lower (a Keep success reset it) and the breaker never in a state the
// run without Keep did not reach.
func healthNoWorse(alone, with string) bool {
	if alone == with {
		return true
	}
	var af, wf int
	var as, ws string
	if _, err := fmt.Sscanf(alone, "failures=%d breaker=%q", &af, &as); err != nil {
		return false
	}
	if _, err := fmt.Sscanf(with, "failures=%d breaker=%q", &wf, &ws); err != nil {
		return false
	}
	return wf <= af && (ws == "" || ws == as)
}

// keepTicketFor marks ctx as a Keep add that came through the admission
// with its class switched on, its ticket made by newKeepTicket for the
// account and hash given: the seam for tests of what happens after
// admission (dispatch evidence, yielding, recovery).
func keepTicketFor(ctx context.Context, providerID, credentialFP, hash string, p *accountPacer, cachedOnly bool) context.Context {
	t := newKeepTicket(providerID, credentialFP, hash, p, cachedOnly)
	sw := &keepSwitch{}
	sw.set(true, "")
	auth := keepAuthorized(KeepAdd{})
	t.purpose, t.sw, t.authorize, t.authorizeSelect = KeepPurposeNew, sw, auth.Authorize, auth.AuthorizeSelect
	return context.WithValue(core.WithKeepAdd(ctx), keepTicketKey{}, t)
}

// bindTicket gives the Keep add in ctx, if any, a ticket made by
// newKeepTicket for s's first account and hash, with the switch and the
// callbacks of the ticket it had. A Play stays a Play.
func bindTicket(ctx context.Context, s *Service, hash string) context.Context {
	old := keepTicketOf(ctx)
	if old == nil {
		return ctx
	}
	e := s.active()[0]
	t := newKeepTicket(e.config().ID, e.accountFP(), hash, e.api, false)
	t.class, t.purpose, t.sw, t.recheck, t.waiting, t.beforeSend = old.class, old.purpose, old.sw, old.recheck, old.waiting, old.beforeSend
	t.authorize, t.authorizeSelect = old.authorize, old.authorizeSelect
	return context.WithValue(ctx, keepTicketKey{}, t)
}

// keepAdmittedOn is ctx admitted for a request on the account paced by p
// (named providerID) for hash.
func keepAdmittedOn(ctx context.Context, p *accountPacer, providerID, hash string) context.Context {
	return keepTicketFor(ctx, providerID, "", hash, p, false)
}

// keepAdmitted is ctx admitted with a ticket that names no account: it
// counts as Keep's (lanes, pacing) and passes no mutation boundary.
func keepAdmitted(ctx context.Context) context.Context {
	return keepTicketFor(ctx, "", "", "", nil, false)
}

func TestKeepPrivatePayload(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + testHash + "&tr=https%3A%2F%2Ftracker.example%2Fannounce%2Fpasskey"
	for _, tc := range []struct {
		name     string
		rel      core.Release
		download bool
		private  bool
	}{
		{"public", core.Release{InfoHash: testHash, MagnetURL: magnet}, true, false},
		{"private release", core.Release{InfoHash: testHash, MagnetURL: magnet, Private: true}, false, true},
		{"private copy seen", core.Release{InfoHash: testHash, MagnetURL: magnet}, false, true},
	} {
		if tc.name == "private copy seen" {
			core.NotePrivateHashes(t.Context(), []string{strings.ToUpper(testHash)})
			t.Cleanup(core.ForgetPrivateHashes)
		}
		base, download := keepPayload(tc.rel, testHash, true)
		if base.Private != tc.private || download != tc.download || tc.private && (base.Magnet != bareMagnet(testHash) || base.torrentData != nil) {
			t.Errorf("%s: private=%v download=%v magnet=%q", tc.name, base.Private, download, base.Magnet)
		}
	}
}

// Once the add gate refuses an admitted Keep add, the add stops there: the
// job's re-check vetoed it, or its class was switched off during the
// re-check. No request reaches the provider after the re-check (no cache
// check, add or link; Premiumize's background cache read included), nothing
// is served, the re-check runs once and the last check is never reached.
// The veto keeps its cause; a switch turned off is reported as off. Both
// purposes, with the torrent cached on the account and not, and with a
// remembered torrent that is gone (the re-add's gate is then the first).
func TestKeepSwitchReadAtGate(t *testing.T) {
	cause := errors.New("the job no longer wants it")
	for _, kind := range lifecycleKinds {
		for _, purpose := range []string{KeepPurposeNew, KeepPurposeRestore} {
			for _, refusal := range []string{"veto", "switch-off"} {
				for _, account := range []string{"uncached", "cached", "stale"} {
					if account == "stale" && (kind == "debridge" || kind == "premiumize") {
						continue // no remembered torrent: they keep no torrent id
					}
					t.Run(fmt.Sprintf("%s/%s/%s/%s", kind, purpose, refusal, account), func(t *testing.T) {
						state := "pending"
						switch { // the remembered torrent is gone (RD: its id 88)
						case account != "stale" || kind == "realdebrid":
						case kind == "plugin":
							state = "terminal"
						default:
							state = "invisible"
						}
						f := newLifecycle(t, kind, state)
						f.cached.Store(account == "cached")
						s := keepAll(f.service(nil, nil))
						e := s.active()[0]
						id := e.config().ID
						if account == "stale" {
							tid := "77"
							if kind == "realdebrid" {
								tid = "88"
							}
							e.api.writeAnswer(t.Context(), answerKey{hash: testHash}, learnedAnswer{verdict: answerPending, torrentID: tid}, f.clock.now())
						}
						rechecks, lastChecks := 0, 0
						var atRecheck int32
						s.keepBeforeSend = func() { lastChecks++ }
						p, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: purpose, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: kind != "torbox",
							Recheck: func(context.Context) error {
								rechecks++
								atRecheck = f.requests.Load()
								if refusal == "veto" {
									return cause
								}
								s.keepAdds.set(false, keepClass(kind))
								return nil
							}}))
						want := ErrKeepAddsOff
						if refusal == "veto" {
							want = ErrKeepVetoed
						}
						after := f.requests.Load() - atRecheck
						if p.Sent || p.Outcome != KeepUnsent || !errors.Is(err, want) || refusal == "veto" && !errors.Is(err, cause) || f.adds.Load() != 0 || after != 0 || rechecks != 1 || lastChecks != 0 {
							t.Fatalf("refused at the gate: %v, receipt %+v, sent %d, requests after the re-check %d, re-checks %d, last checks %d", err, p, f.adds.Load(), after, rechecks, lastChecks)
						}
						// Nothing was sent: Keep's allowance is given back.
						if st, err := s.readKeepState(t.Context(), s.active()[0]); err != nil || len(st.Sends)+len(st.Uncached) != 0 {
							t.Errorf("Keep's allowance after a refusal at the gate: %d sends, %d uncached, %v", len(st.Sends), len(st.Uncached), err)
						}
					})
				}
			}
		}
	}
}

// clearWallWindows empties the account's per-minute request windows,
// which run on the wall clock: the test steps a fake clock 16 minutes
// between adds, and the windows would otherwise still hold the last
// milliseconds' sends.
func clearWallWindows(t *testing.T, s *Service) {
	p := s.active()[0].api
	if p == nil {
		return
	}
	p.mu.Lock()
	p.adds, p.other = nil, nil
	p.mu.Unlock()
	if !p.pacesRDAdds() {
		return
	}
	// Only the minute windows; waits, rungs and marks stay for playState.
	if err := p.updateRDAdds(t.Context(), 0, func(_ context.Context, _ *sql.Tx, st *rdAddState) (bool, error) {
		for _, w := range st.windows() {
			*w = nil
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// sharedTables are the debrid tables Play reads. debrid_keep_admission is
// Keep's own and not among them.
var sharedTables = []string{"debrid_answers", "debrid_claims", "debrid_payloads", "debrid_torrents", "debrid_leases", "debrid_cdn_edges", "debrid_rd_add_pacing"}

// keepAllowed is R9's allowlist: the rows a Keep add may change because
// they are shared with Play on purpose. Everything else in sharedTables
// must be identical with Keep running or not.
//   - Rows about a hash only Keep sent (its own answer, claim, payload or
//     torrent record): Play never asked for that hash in the sequence.
//   - Provider answer cache on a hash only Keep sent: cached, pending,
//     cold and reconcile answers are facts about the provider's cache or
//     the account (an add that may have arrived), whoever asked (accepted
//     by main). Refusal answers (blocked, too large) stay compared.
//   - Provider health in the success direction: a provider answering a
//     Keep add resets the failure count (main's ruling); compared in
//     playState, where Play's own count stays 0 in these sequences.
//   - Real-Debrid's minute windows (Admissions lists) and the row's expiry
//     that follows them: Keep's sends count in the provider's per-minute
//     add budget. Waits, rungs and marks are compared.
func keepAllowed(table string, row map[string]string, keeps map[string]bool) (string, bool) {
	hash := row["info_hash"]
	switch table {
	case "debrid_answers":
		if keeps[hash] {
			switch row["verdict"] {
			case string(answerBlockedHash), string(answerBlockedFile), string(answerTooLarge):
				// A refusal answer is never Keep's to write: compared.
			default:
				return "", false
			}
		}
	case "debrid_claims", "debrid_torrents":
		if keeps[hash] || row["lane"] == "keep-add" || row["lane"] == "kept-put-back" {
			return "", false
		}
		// Random ids and the wall-clock evidence date are not state.
		delete(row, "claim_id")
		delete(row, "evidence")
	case "debrid_payloads":
		for h := range keeps {
			if strings.Contains(row["payload"], h) {
				return "", false
			}
		}
	case "debrid_rd_add_pacing":
		var st rdAddState
		if err := json.Unmarshal([]byte(row["state"]), &st); err == nil {
			for _, w := range st.windows() {
				*w = nil
			}
			b, _ := json.Marshal(st)
			row["state"] = string(b)
		}
		delete(row, "expires_at")
	}
	keys := slices.Sorted(maps.Keys(row))
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s ", k, row[k])
	}
	return b.String(), true
}

// sharedRows is every row of sharedTables, less keepAllowed's, in a
// stable order.
func sharedRows(t *testing.T, s *Service, keeps map[string]bool) string {
	db := s.db
	flushClaims(t, s.claims)
	if db == nil {
		return ""
	}
	var out []string
	for _, table := range sharedTables {
		rows, err := db.QueryContext(t.Context(), "SELECT * FROM "+table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			row := map[string]string{}
			for i, c := range cols {
				if b, ok := vals[i].([]byte); ok {
					row[c] = string(b)
				} else {
					row[c] = fmt.Sprint(vals[i])
				}
			}
			if line, ok := keepAllowed(table, row, keeps); ok {
				out = append(out, table+": "+line)
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

func TestKeepAdmissionPrune(t *testing.T) {
	db := store.OpenTest(t)
	f := newLifecycle(t, "torbox", "ready")
	s := f.service(db, nil)
	now := f.clock.now()
	// "edge" expired exactly at the prune cutoff: not before it, so it stays.
	for account, expires := range map[string]time.Time{"old": now.Add(-pruneMargin - time.Minute), "past": now.Add(-pruneMargin - time.Second),
		"edge": now.Add(-pruneMargin), "live": now.Add(time.Hour)} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO debrid_keep_admission(account,state,expires_at) VALUES(?,?,?)`, account, "{}", expires.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := db.QueryContext(t.Context(), `SELECT account FROM debrid_keep_admission ORDER BY account`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		left = append(left, a)
	}
	if !slices.Equal(left, []string{"edge", "live"}) {
		t.Fatalf("rows after prune: %v", left)
	}
}

// Only a Keep add that was sent and succeeded resets Keep's refusal
// ladder. A Keep add served from what the account already holds (an item
// the listing shows, a Premiumize cache hit) proves nothing about adds and
// leaves the ladder as it was. Debridge provisions on every request, so it
// has no held row; Premiumize's only sent add is a queued transfer (no
// success), so it has no sent row. A refusal without a send is still
// recorded (TestKeepMeetsPlaysRemembered).
func TestKeepSuccessResetsOnlyAfterDispatch(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, side := range []string{"memory", "database"} {
			for _, sent := range []bool{false, true} {
				if kind == "debridge" && !sent || kind == "premiumize" && sent {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/sent=%t", kind, side, sent), func(t *testing.T) {
					f := newLifecycle(t, kind, "ready")
					f.listed.Store(!sent)
					f.cached.Store(!sent && kind == "premiumize")
					var db *sql.DB
					if side == "database" {
						db = store.OpenTest(t)
					}
					s := keepAll(f.service(db, nil))
					e := s.active()[0]
					seeded := keepAdmissionState{Rung: 1, Refusals: 2, Last: f.clock.now()}
					if err := s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool { *st = seeded; return true }); err != nil {
						t.Fatal(err)
					}
					if !sent && kind != "premiumize" {
						// The account holds the torrent and this node knows its id.
						e.api.writeAnswer(t.Context(), answerKey{hash: testHash}, learnedAnswer{verdict: answerCached, torrentID: "77"}, f.clock.now())
					}
					// Without a database Keep sends no uncached TorBox add.
					_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: kind != "torbox" || side == "database"}))
					if err != nil || (f.adds.Load() > 0) != sent {
						t.Fatalf("Keep: %v, sent %d (want sent %t)", err, f.adds.Load(), sent)
					}
					st, err := s.readKeepState(t.Context(), e)
					if err != nil {
						t.Fatal(err)
					}
					// A plugin handed the held item's id may add with it: that
					// call counts as a send.
					if reset := st.Rung == 0 && st.Refusals == 0; reset != (sent || kind == "plugin") {
						t.Errorf("ladder after a Keep success (sent %t): rung %d, refusals %d", sent, st.Rung, st.Refusals)
					}
				})
			}
		}
	}
}

// SetKeepAdds takes a plugin provider's own kind ("plugin:<name>") as well
// as "plugin": all plugins are one Keep class, which has no measured
// numbers yet, so either spelling is refused when switching on and
// switches the one class off. The measured kinds switch on and off.
func TestKeepSwitchClasses(t *testing.T) {
	plugin := keepClass("plugin:fixture") // the class a plugin account reads
	measured := map[string]bool{"realdebrid": true, "alldebrid": true, "torbox": true, "offcloud": true}
	for _, kind := range append(slices.Clone(lifecycleKinds), "plugin:x", "plugin:y") {
		t.Run(kind, func(t *testing.T) {
			s := NewService(config.Debrid{}, Options{})
			reads := kind
			if strings.HasPrefix(kind, "plugin") {
				reads = plugin
			}
			if err := s.SetKeepAdds(true, kind); (err == nil) != measured[kind] || s.keepAdds.enabled(reads) != measured[kind] {
				t.Fatalf("%s switched on: %v, class %q on %t (measured %t)", kind, err, reads, s.keepAdds.enabled(reads), measured[kind])
			}
			s.keepAdds.set(true, reads)
			if err := s.SetKeepAdds(false, kind); err != nil || s.keepAdds.enabled(reads) {
				t.Fatalf("%s switched off: %v, class %q still on %t", kind, err, reads, s.keepAdds.enabled(reads))
			}
		})
	}
	s := NewService(config.Debrid{}, Options{})
	s.keepAdds.set(true, plugin)
	if err := s.SetKeepAdds(false, "plugin:y"); err != nil || s.keepAdds.enabled(plugin) {
		t.Errorf("plugins are one class: switched off as another plugin, it is still on (%v)", err)
	}
}

// keepPruneRefreshes are Keep states written onto an account whose row
// had expired: a new wait, a new mark, new allowance use.
func keepPruneRefreshes(now time.Time) map[string]keepAdmissionState {
	return map[string]keepAdmissionState{
		"wait": {Until: now.Add(time.Hour), Refusals: 2, Last: now},
		"mark": {Marks: []keepMark{{Hash: testHash, Until: now.Add(time.Hour), At: now}}},
		// Keep's allowance windows: an add this minute, an uncached add this hour.
		"minute": {Sends: []time.Time{now}},
		"hour":   {Uncached: []time.Time{now}},
	}
}

// Prune deletes a Keep admission row only if it is still expired when the
// delete takes effect. A row the delete's subquery picked as expired, then
// refreshed by a Keep add on another connection (a new wait or mark) while
// the delete waited for its lock, keeps its new state and expiry.
func TestKeepAdmissionPruneRechecksExpiry(t *testing.T) {
	now := time.Now()
	for name, fresh := range keepPruneRefreshes(now) {
		t.Run(name, func(t *testing.T) {
			db := store.OpenTest(t)
			if store.DialectOf(db) != store.Postgres {
				t.Skip("requires concurrent row updates")
			}
			s := NewService(config.Debrid{}, Options{DB: db})
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, `INSERT INTO debrid_keep_admission(account,state,expires_at) VALUES('acct','{}',?)`, now.Add(-pruneMargin-time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(fresh)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// The upsert updateKeepState writes.
			if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_keep_admission(account,state,expires_at) VALUES(?,?,?)
ON CONFLICT(account) DO UPDATE SET state=excluded.state,expires_at=excluded.expires_at`, "acct", string(payload), fresh.expires().Unix()); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := s.Prune(ctx); done <- err }()
			// Commit the refresh only once the delete is blocked on it, so
			// the delete must recheck its predicate on the new row.
			for {
				var blocked bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatal("prune missed the locked row", err)
				default:
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var state string
			var expires int64
			if err := db.QueryRowContext(ctx, `SELECT state, expires_at FROM debrid_keep_admission WHERE account='acct'`).Scan(&state, &expires); err != nil || state != string(payload) || expires != fresh.expires().Unix() {
				t.Fatalf("refreshed Keep state after prune: %q expires %d, %v (want %s expires %d)", state, expires, err, payload, fresh.expires().Unix())
			}
		})
	}
}

// Provider health: only a provider's real success on a Keep add may reset
// the failure count Play's breaker reads. A Keep add that fails (a server
// error, a transport error, a refused key) or is refused never moves it.
// Each row starts at two failures, so a reset shows as well as a count.
func TestKeepAddsAndProviderHealth(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, state := range []string{"broken", "reject", "refuse"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				f := newLifecycle(t, kind, state)
				s := keepAll(f.service(nil, nil))
				e := s.active()[0]
				seedFailures(e, 2)
				add := func(h string) error {
					f.hash.Store(h)
					_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: h, Name: "Film"}, Download: kind != "torbox"}))
					f.clock.add(16 * time.Minute)
					clearWallWindows(t, s)
					return err
				}
				for i := range 4 {
					if err := add(keepHash(i)); err == nil {
						t.Fatal("the provider answered")
					}
				}
				if got := health(e); got != `failures=2 breaker=""` || f.adds.Load() == 0 {
					t.Fatalf("Keep's failed adds moved Play's health: %s (sent %d)", got, f.adds.Load())
				}
				// The success direction is shared.
				f.state.Store("ready")
				if err := add(keepHash(9)); err != nil {
					t.Fatal(err)
				}
				if got := health(e); got != `failures=0 breaker=""` {
					t.Fatalf("a Keep success left Play's health at %s", got)
				}
			})
		}
	}
}
