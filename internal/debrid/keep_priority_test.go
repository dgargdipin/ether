package debrid

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

func TestKeepClaimTakeover(t *testing.T) {
	db := sharedDB(t)
	hub := clusterbus.NewHub()
	prov := newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024))
	a := clusterNodeSvc(t, db, hub.Node("a"), prov, time.Now)
	b := clusterNodeSvc(t, db, hub.Node("b"), prov, time.Now)
	keep := keepAdmitted(t.Context())
	play := core.WithExplicitPlay(keep)
	// No polling allowance. A successful takeover must win the first attempt.
	old := claimWait
	claimWait = 0
	defer func() { claimWait = old }()
	_, drop, err := a.claimAdd(keep, a.active()[0], testHash)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	if _, _, err := b.claimAdd(keep, b.active()[0], testHash); !errors.Is(err, errClaimBusy) {
		t.Fatal("Keep stole Keep claim", err)
	}
	_, release, err := b.claimAdd(play, b.active()[0], testHash)
	if err != nil {
		t.Fatal("Play could not take over", err)
	}
	defer release()
	drop()
	if _, _, err := a.claimAdd(play, a.active()[0], testHash); !errors.Is(err, errClaimBusy) {
		t.Fatal("old release cleared Play", err)
	}
	for _, id := range []string{"held", ""} {
		if _, err := db.Exec(`UPDATE debrid_torrents SET torrent_id=?,claimed_by='keep/other',cached=0,checked_at=? WHERE info_hash=?`, id, time.Now().Unix(), testHash); err != nil {
			t.Fatal(err)
		}
		got, _, err := a.claimAdd(play, a.active()[0], testHash)
		if got != id || id == "" && !errors.Is(err, errNotCachedElsewhere) || id != "" && err != nil {
			t.Fatalf("id %q: got %q %v", id, got, err)
		}
	}
}

func TestKeepTorrentFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := NewService(config.Debrid{}, Options{})
		inner := &gatedTorrentInner{entered: make(chan struct{}, 4), release: make(chan struct{})}
		x := NewIndexer(inner, svc)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fetch := func(ctx context.Context) {
			_, _ = x.fetchTorrent(ctx, core.Release{ID: "same", Protocol: core.ProtocolTorrent})
		}
		go fetch(keepAdmitted(ctx))
		synctest.Wait()
		go fetch(core.WithExplicitPlay(ctx))
		synctest.Wait()
		if x.flights.Len() != 2 {
			t.Error("Play joined blocked Keep")
		}
		go fetch(core.WithExplicitPlay(keepAdmitted(ctx)))
		synctest.Wait()
		if x.flights.Len() != 2 {
			t.Error("explicit Play did not share Play flight")
		}
	})
}

func TestKeepHashTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &accountPacer{}
		req := AcquireRequest{InfoHash: testHash}
		gate, playGate := make(chan struct{}), make(chan struct{})
		var leader context.Context
		var late error
		go func() {
			_, late = p.acquireRemembered(keepAdmitted(t.Context()), req, time.Now, func(ctx context.Context, _ AcquireRequest) (*Acquired, error) {
				leader = ctx
				<-gate
				p.writeAnswer(ctx, answerKey{hash: testHash}, learnedAnswer{verdict: answerCold}, time.Now())
				return &Acquired{TorrentID: "old", Added: true}, nil
			})
		}()
		synctest.Wait()
		started := false
		go func() {
			_, err := p.acquireRemembered(core.WithExplicitPlay(keepAdmitted(t.Context())), req, time.Now, func(ctx context.Context, _ AcquireRequest) (*Acquired, error) {
				started = true
				p.writeAnswer(ctx, answerKey{hash: testHash}, learnedAnswer{verdict: answerCached, torrentID: "play"}, time.Now())
				<-playGate
				return &Acquired{TorrentID: "play"}, nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		if !started || leader == nil || leader.Err() == nil {
			t.Error("Play did not cancel and replace Keep")
		}
		close(gate)
		synctest.Wait()
		if !errors.Is(late, core.ErrBudgetExhausted) {
			t.Error("late winner", late)
		}
		if got := p.answer(t.Context(), answerKey{hash: testHash}, time.Now()); got.torrentID != "play" {
			t.Error("stale answer", got)
		}
		_, _ = p.acquireRemembered(keepAdmitted(t.Context()), req, time.Now, func(context.Context, AcquireRequest) (*Acquired, error) { t.Error("stale unlock"); return nil, ErrGone })
		close(playGate)
	})
}

func TestKeepYieldEvents(t *testing.T) {
	bus, rec := events.NewTestBus(t)
	s := &Service{opts: Options{Events: bus}}
	e := &entry{}
	e.cfg.Store(&config.DebridProvider{ID: "p", Kind: "torbox"})
	keep := keepAdmitted(t.Context())
	play := core.WithExplicitPlay(keep)
	for _, err := range []error{core.ErrWaitingForSlot, core.ErrBudgetExhausted, fmt.Errorf("%w: %w", errClaimBusy, core.ErrBudgetExhausted), ErrTransient} {
		s.emitAcquisitionFailures(keep, keepRelease(), testHash, []acquisitionFailure{{e, err}})
	}
	s.emitAcquisitionFailures(play, keepRelease(), testHash, []acquisitionFailure{{e, core.ErrBudgetExhausted}, {e, errKeepUnconfirmed}, {e, ErrTransient}})
	rec.Close()
	got := rec.OfType(events.EventProviderDebridFailed)
	if len(got) != 1 {
		t.Fatalf("expected only the real playback failure, got %d", len(got))
	}
}

func TestKeepLateClaim(t *testing.T) {
	db := sharedDB(t)
	hub := clusterbus.NewHub()
	prov := newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024))
	prov.cached[testHash] = true
	entered, gate := make(chan struct{}), make(chan struct{})
	prov.acqDelay = 1
	prov.sleep = func(time.Duration) { close(entered); <-gate }
	a := clusterNodeSvc(t, db, hub.Node("a"), prov, time.Now)
	b := clusterNodeSvc(t, db, hub.Node("b"), prov, time.Now)
	old := claimWait
	claimWait = 0
	defer func() { claimWait = old }()
	done := make(chan error, 1)
	go func() { _, err := a.Acquire(keepAdmitted(t.Context()), keepRelease()); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal("Keep did not reach acquire", err)
	}
	_, drop, err := b.claimAdd(core.WithExplicitPlay(t.Context()), b.active()[0], testHash)
	if err != nil {
		t.Error(err)
	}
	defer drop()
	_, err = db.Exec(`UPDATE debrid_torrents SET torrent_id='play' WHERE info_hash=?`, testHash)
	close(gate)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, core.ErrBudgetExhausted) {
		t.Error("stale result", err)
	}
	var id string
	if err := db.QueryRow(`SELECT torrent_id FROM debrid_torrents WHERE info_hash=?`, testHash).Scan(&id); err != nil || id != "play" {
		t.Fatal("lost Play result", id, err)
	}
}

func TestKeepSentClaim(t *testing.T) {
	db := sharedDB(t)
	hub := clusterbus.NewHub()
	prov := newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024))
	a := clusterNodeSvc(t, db, hub.Node("a"), prov, time.Now)
	b := clusterNodeSvc(t, db, hub.Node("b"), prov, time.Now)
	old := claimWait
	claimWait = 0
	defer func() { claimWait = old }()
	kg := &keepGuard{db: db, provider: "rd", hash: testHash}
	keep := context.WithValue(keepAdmittedOn(t.Context(), nil, "rd", testHash), keepGuardKey{}, kg)
	_, drop, err := a.claimAdd(keep, a.active()[0], testHash)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	if err := guardDispatch(keep); err != nil {
		t.Fatal(err)
	}
	play := core.WithExplicitPlay(t.Context())
	for range 2 {
		g := &keepGuard{db: db, provider: "rd", hash: testHash}
		work := context.WithValue(play, keepGuardKey{}, g)
		_, release, err := b.claimAdd(work, b.active()[0], testHash)
		if err != nil {
			t.Fatal("sent claim blocked Play", err)
		}
		if err := guardDispatch(work); !errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrPreparing) {
			t.Error("allowed repeat dispatch", err)
		}
		release()
		drop()
		if _, err := b.Prune(play); err != nil {
			t.Fatal(err)
		}
	}
	// A later Keep add (a new admission) on the same claim.
	if err := guardDispatch(context.WithValue(keepAdmittedOn(t.Context(), nil, "rd", testHash), keepGuardKey{}, kg)); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatal("second dispatch", err)
	}
}

func TestKeepProvisionUncached(t *testing.T) {
	f := newLifecycle(t, "premiumize", "ready")
	a, _ := f.nodes(true)
	if _, err := a.db.Exec(`INSERT INTO debrid_torrents (provider_id,info_hash,torrent_id,cached,checked_at) VALUES ('account',?,'',0,?)`, testHash, f.clock.now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.run(keepAdmitted(t.Context()), a); !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("recent negative answer: %v", err)
	}
}

func TestKeepProvisionYields(t *testing.T) {
	f := newLifecycle(t, "debridge", "ready")
	a, b := f.nodes(true)
	_, release, err := a.claimAdd(core.WithExplicitPlay(t.Context()), a.active()[0], testHash)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := f.run(keepAdmitted(t.Context()), b); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("contended Play claim: %v", err)
	}
}

func TestPlayProvisionPolls(t *testing.T) {
	f := newLifecycle(t, "premiumize", "ready")
	a, b := f.nodes(true)
	play := core.WithExplicitPlay(t.Context())
	_, release, err := a.claimAdd(play, a.active()[0], testHash)
	if err != nil {
		t.Fatal(err)
	}
	// Another Play took over between claimReuse seeing Keep and trying
	// the claim. An existing ID alone cannot bypass that owner.
	if _, err := a.db.Exec(`UPDATE debrid_torrents SET torrent_id='item' WHERE info_hash=?`, testHash); err != nil {
		t.Fatal(err)
	}
	e := b.active()[0]
	g := &keepGuard{db: b.db, provider: e.config().ID, hash: testHash, provision: true}
	ctx := context.WithValue(play, keepGuardKey{}, g)
	// Finish the winner when the waiting Play retakes its slot.
	e.sem.resize(2)
	if !e.sem.tryAcquire(0) {
		t.Fatal("could not occupy the first slot")
	}
	if !e.sem.tryAcquire(0) {
		t.Fatal("could not occupy the second slot")
	}
	e.sem.resize(1)
	polled := false
	e.sem.onSaturated = func(_, _, _ int) {
		polled = true
		release()
		e.release()
	}
	drop, err := b.claimReuse(ctx, e, testHash)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	defer e.release()
	_, _, _, id := b.knownForDetail(ctx, g.provider, testHash)
	if !polled || id != "item" {
		t.Fatalf("Play did not reuse the winner: polled=%t id=%q", polled, id)
	}
}

func TestKeepRDMissEvent(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "failure")
	s, _ := f.nodes(false)
	if err := f.run(keepAdmitted(t.Context()), s); err == nil || f.adds.Load() != 1 {
		t.Fatalf("expected an unresolved add, got %v", err)
	}
	f.loseID(s)
	f.clock.add(70 * time.Second)
	f.state.Store("invisible")
	play := core.WithExplicitPlay(t.Context())
	err := f.run(play, s)
	if !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("expected fallback, got %v", err)
	}
	bus, rec := events.NewTestBus(t)
	reporter := &Service{opts: Options{Events: bus}}
	reporter.emitAcquisitionFailures(play, keepRelease(), testHash, []acquisitionFailure{{s.active()[0], err}})
	rec.Close()
	if got := rec.OfType(events.EventProviderDebridFailed); len(got) != 0 {
		t.Fatalf("unconfirmed add emitted %d provider failures", len(got))
	}
}
