package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepSendExpiry(t *testing.T) {
	clock := newClock()
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			http.Error(w, "unconfirmed", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"success":true,"data":[]}`)
	}))
	defer srv.Close()
	opts := fastOpts(srv.URL)
	opts.Now = clock.now
	p := newTorBox(testKey, opts)
	req := acquireReq(true)
	req.provider = p
	run := func(ctx context.Context) error {
		_, err := p.api.acquireRemembered(ctx, req, clock.now, p.Acquire)
		return err
	}
	if err := run(keepAdmittedOn(t.Context(), p.api, "tb", req.InfoHash)); err == nil || posts.Load() != 1 {
		t.Fatal("expected a failed send", posts.Load(), err)
	}
	play := core.WithExplicitPlay(t.Context())
	clock.add(3*time.Minute - time.Second)
	if err := run(play); !errors.Is(err, core.ErrSourceUnavailable) || posts.Load() != 1 {
		t.Fatal("repeated unconfirmed send", posts.Load(), err)
	}
	clock.add(2 * time.Second)
	err := run(play)
	if posts.Load() != 2 {
		t.Fatal("hash still stranded", posts.Load(), err)
	}
}

func TestKeepDefinitiveAnswer(t *testing.T) {
	for _, code := range []string{"NOT_CACHED", "ACTIVE_LIMIT", "BOZO_TORRENT", "cleanup"} {
		t.Run(code, func(t *testing.T) {
			db := store.OpenTest(t)
			s := clusterNodeSvc(t, db, clusterbus.NewHub().Node("one"), newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024)), time.Now)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/torrents/createtorrent" {
					t.Error("unexpected request", r.URL.Path)
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"success":false,"error":%q}`, code)
			}))
			defer srv.Close()
			p := newTorBox(testKey, fastOpts(srv.URL))
			keep := context.WithValue(keepAdmittedOn(t.Context(), p.api, "rd", testHash), keepGuardKey{}, &keepGuard{db: db, provider: "rd", hash: testHash})
			_, drop, err := s.claimAdd(keep, s.active()[0], testHash)
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.api.acquireUnderHash(keep, acquireReq(true), func(ctx context.Context, r AcquireRequest) (*Acquired, error) {
				if code != "cleanup" {
					return p.Acquire(ctx, r)
				}
				if err := guardDispatch(ctx); err != nil {
					t.Fatal(err)
				}
				// The removal rule keeps an item no claim proves is the add's
				// own, so the send stays held (removed trials end it: see
				// TestKeepDispatchSettlement).
				if r.cleanupAdded(ctx, reasonFailedTrial, true, "id", func(context.Context, string) error { return nil }) {
					t.Fatal("an unproven trial was removed")
				}
				return nil, core.ErrNotCached
			})
			drop()
			if err == nil {
				t.Fatal("missing rejection")
			}
			var token string
			if err := db.QueryRow(`SELECT claimed_by FROM debrid_torrents WHERE info_hash=?`, testHash).Scan(&token); err != nil {
				t.Fatal(err)
			}
			if held := code == "cleanup"; (token != "") != held || (len(p.api.keepSends) != 0) != held {
				t.Fatalf("held %t: %q %v", held, token, p.api.keepSends)
			}
		})
	}
}

func TestKeepClaimExpiry(t *testing.T) {
	db := store.OpenTest(t)
	clock := newClock()
	s := clusterNodeSvc(t, db, clusterbus.NewHub().Node("one"), newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024)), clock.now)
	claim := func(ctx context.Context, hash string) (context.Context, func()) {
		ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{db: db, provider: "rd", hash: hash})
		_, release, err := s.claimAdd(ctx, s.active()[0], hash)
		if err != nil {
			t.Fatal(err)
		}
		return ctx, release
	}
	for _, hash := range []string{testHash, "prune"} {
		keep, drop := claim(keepAdmittedOn(t.Context(), nil, "rd", hash), hash)
		if err := guardDispatch(keep); err != nil {
			t.Fatal(err)
		}
		drop()
	}
	clock.add(170 * time.Second)
	play, release := claim(core.WithExplicitPlay(t.Context()), testHash)
	if !clusterGuard(play).reconciling() {
		t.Fatal("forgot send too early")
	}
	release()
	clock.add(11 * time.Second)
	play, release = claim(core.WithExplicitPlay(t.Context()), testHash)
	defer release()
	if err := guardDispatch(play); err != nil {
		t.Error("retry extended the window", err)
	}
	if _, err := s.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM debrid_torrents WHERE info_hash='prune'`).Scan(&count); err != nil || count != 0 {
		t.Error("expired evidence survived pruning", count, err)
	}
}

func TestKeepEvidenceLimit(t *testing.T) {
	clock := newClock()
	p := &accountPacer{kind: "debridge", now: clock.now}
	send := func(hash string) error {
		ctx, o, err := p.lockHash(keepAdmittedOn(t.Context(), p, "dbg", hash), hash)
		if err != nil {
			t.Fatal(err)
		}
		defer o.release()
		return guardDispatch(ctx)
	}
	for i := range keepSendLimit {
		if err := send(fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := send("full"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatal("live evidence displaced", err)
	}
	if _, ok := p.keepSends["0"]; !ok || len(p.keepSends) != keepSendLimit {
		t.Fatal("lost pending send")
	}
	clock.add(keepSendWindow)
	if err := send("new"); err != nil || len(p.keepSends) != 1 {
		t.Fatal("expired sends still counted", err)
	}
	e := newEntry(config.DebridProvider{Kind: config.DebridDebridge, Enabled: true}, 1)
	e.api = p
	e.p = newFakeProvider("debridge", newMediaServer(t, 1024), movieFiles(1024))
	s := &Service{entries: []*entry{e}}
	clock.add(keepSendWindow)
	if _, err := s.Prune(t.Context()); err != nil || len(p.keepSends) != 0 {
		t.Fatal("idle evidence retained", err)
	}
}

func TestKeepReconciliationAnswerExpires(t *testing.T) {
	clock := newClock()
	p := &accountPacer{kind: "realdebrid", now: clock.now}
	ctx, o, err := p.lockHash(keepAdmittedOn(t.Context(), p, "rd", testHash), testHash)
	if err != nil {
		t.Fatal(err)
	}
	if err := guardDispatch(ctx); err != nil {
		t.Fatal(err)
	}
	key := answerKey{hash: testHash}
	clock.add(time.Minute)
	p.writeAnswer(ctx, key, learnedAnswer{verdict: answerReconcileWait, expires: clock.now().Add(answerHoldTTL)}, clock.now())
	o.release()
	if !p.answer(t.Context(), key, clock.now()).needsReconciliation() {
		t.Fatal("lost recent evidence")
	}
	clock.add(keepSendWindow - time.Minute)
	if p.answer(t.Context(), key, clock.now()).needsReconciliation() {
		t.Fatal("stale answer still prevents retry")
	}
}

func TestKeepUnlistableRetry(t *testing.T) {
	clock := newClock()
	p := &accountPacer{kind: "premiumize", now: clock.now}
	req := AcquireRequest{InfoHash: testHash, provider: &premiumize{}}
	var sends int
	run := func() {
		// Each retry is a Keep add of its own (one add per admission).
		_, _ = p.acquireUnderHash(keepAdmittedOn(t.Context(), p, "pm", testHash), req, func(ctx context.Context, r AcquireRequest) (*Acquired, error) {
			if r.CachedOnly {
				return nil, core.ErrNotCached
			}
			if err := guardDispatch(ctx); err != nil {
				t.Fatal(err)
			}
			sends++
			return nil, ErrTransport
		})
	}
	run()
	run()
	run()
	if sends != 1 {
		t.Fatal("cache miss retired an ambiguous transfer", sends)
	}
	clock.add(keepSendWindow)
	run()
	if sends != 2 {
		t.Fatal("transfer did not expire", sends)
	}
}
