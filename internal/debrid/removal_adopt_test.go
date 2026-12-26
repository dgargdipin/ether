package debrid

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// adoptEnv is one account (the lifecycle fixture) on one database: node a
// made an uncached trial add whose delete waits, held at its own record,
// and node b (a itself on one node) may take the item up meanwhile.
type adoptEnv struct {
	t     *testing.T
	f     *lifecycleAccount
	db    *sql.DB
	a, b  *Service
	mu    sync.Mutex
	kinds map[string]bool // statement kinds a's writer was asked to run
}

func (e *adoptEnv) saw(kinds ...string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range kinds {
		if e.kinds[k] {
			return true
		}
	}
	return false
}

// newAdoptEnv starts the account's services. nodes 0 is a standalone
// server, 1 one cluster node, 2 two cluster nodes.
func newAdoptEnv(t *testing.T, kind string, nodes int) *adoptEnv {
	t.Helper()
	e := &adoptEnv{t: t, f: newLifecycle(t, kind, "cleanup"), db: store.OpenTest(t), kinds: map[string]bool{}}
	var na, nb clusterbus.Node
	if nodes > 0 {
		hub := clusterbus.NewHub()
		na, nb = hub.Node("a"), hub.Node("b")
	}
	e.a = e.f.service(e.db, na)
	e.b = e.a
	if nodes == 2 {
		e.b = e.f.service(e.db, nb)
	}
	return e
}

// trial runs a Play's uncached trial add on a with the claim's writes held,
// so its delete is decided after them, and holds that delete at its own
// record. take runs there; then the delete is let go and the test waits
// for its decision.
func (e *adoptEnv) trial(take func(*adoptEnv)) {
	t := e.t
	t.Helper()
	hold, entered, recording, record := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseClaim := sync.OnceFunc(func() { close(hold) })
	releaseRemoval := sync.OnceFunc(func() { close(record) })
	defer releaseClaim()
	defer releaseRemoval()
	var o1, o2 sync.Once
	setBeforeWrite(e.a.claims, func(ctx context.Context) bool {
		kind, _ := ctx.Value(claimOpKindKey{}).(string)
		e.mu.Lock()
		e.kinds[kind] = true
		e.mu.Unlock()
		switch kind {
		case "hold":
			o1.Do(func() { close(entered); <-hold })
		case "removing":
			o2.Do(func() { close(recording); <-record })
		}
		return true
	})
	// Each node read the account's list (empty) a little under a list
	// lifetime before the trial, so the trial's own lookup is served from
	// that read and a lookup a few seconds after the trial reads it again.
	for _, s := range []*Service{e.a, e.b} {
		_, _ = s.active()[0].p.Find(t.Context(), testHash)
	}
	e.f.clock.add(listTTL - 5*time.Second)
	e.a.claims.write("hold", `SELECT 1`)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("claim writer did not reach the hold")
	}
	if err := e.f.run(core.WithExplicitPlay(t.Context()), e.a); !errors.Is(err, core.ErrNotCached) || e.f.adds.Load() != 1 {
		t.Fatalf("trial: %v, adds %d", err, e.f.adds.Load())
	}
	releaseClaim()
	select {
	case <-recording: // the delete's own record is being written
	case <-time.After(5 * time.Second):
		t.Fatal("the eligible trial did not record a removal intent")
	}
	if e.f.removes.Load() != 0 {
		t.Fatal("deleted before its record")
	}
	// From here the account lists the item under the hash; the list read
	// before the trial is now stale, and so is the trial's uncached answer
	// (the fixture's UncachedTTL is a second). The window is 30 seconds.
	e.f.listed.Store(true)
	e.f.clock.add(6 * time.Second)
	if take != nil {
		take(e)
	}
	releaseRemoval()
	waitFor(t, "the delete's decision", func() bool { return e.saw("removed", "kept") })
	flushClaims(t, e.a.claims)
}

var adoptRelease = core.Release{ID: "fixture", Name: "Fixture.2020.1080p", InfoHash: testHash, Protocol: core.ProtocolTorrent}

// queueDownload is a user's queued download of the trial's release on b:
// it finds the item on the account and follows it.
func queueDownload(e *adoptEnv) {
	t := e.t
	if _, err := e.b.QueueDownload(core.WithExplicitPlay(t.Context()), adoptRelease); !errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("queued download: %v", err)
	}
	if _, q, ok := e.b.queuedFor(adoptRelease); !ok || q.torrent != "77" {
		t.Fatalf("queued download %+v (%v), want it to follow item 77", q, ok)
	}
}

// playAdopts is another Play of the release on b that already holds the
// item's id (an account hint or a stored payload): the item is still
// downloading, so the Play keeps it as pending.
func playAdopts(e *adoptEnv) {
	t := e.t
	_, err := e.b.acquireOn(core.WithExplicitPlay(t.Context()), e.b.active()[0], Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), TorrentID: "77"}, acquireReq(false).Choose, false, false)
	if pendingTorrent(err) != "77" {
		t.Fatalf("Play: %v, want the pending item 77", err)
	}
}

// An automatic removal never deletes an item that a queued download or
// another acquisition adopted since the removal was decided, on this node
// or another: the queued download (QueueDownload finding the item and
// following it) records no add claim and no lease, and its acquisition
// ends before the delete leaves. Every class the rule deletes on, on a
// standalone server, one cluster node and two.
func TestRemovalAdoptedItemIsKept(t *testing.T) {
	topologies := []struct {
		name  string
		nodes int
	}{{"standalone", 0}, {"one cluster node", 1}, {"two cluster nodes", 2}}
	for _, kind := range deletingKindsWithAllDebrid {
		for _, topo := range topologies {
			for _, row := range []struct {
				name    string
				take    func(*adoptEnv)
				removes int32
			}{
				{"nothing adopts it", nil, 1},
				{"a queued download adopts it", queueDownload, 0},
				{"another Play adopts it as pending", playAdopts, 0},
			} {
				t.Run(kind+"/"+topo.name+"/"+row.name, func(t *testing.T) {
					e := newAdoptEnv(t, kind, topo.nodes)
					e.trial(row.take)
					if got := e.f.removes.Load(); got != row.removes {
						t.Fatalf("deletes %d, want %d (adds %d)", got, row.removes, e.f.adds.Load())
					}
					if row.take == nil {
						return
					}
					var state string
					if err := e.db.QueryRow(`SELECT remove_state FROM debrid_claims ORDER BY sent_at LIMIT 1`).Scan(&state); err != nil || state != removeKept {
						t.Fatalf("trial's row %q (%v), want %q", state, err, removeKept)
					}
					// A restart of the trial's node never reverses it.
					var node clusterbus.Node
					if topo.nodes > 0 {
						node = clusterbus.NewHub().Node("a")
					}
					s := e.f.service(e.db, node)
					s.cleanups.Wait()
					if got := e.f.removes.Load(); got != 0 {
						t.Fatalf("deletes %d after a restart", got)
					}
				})
			}
		}
	}
}

// crashed runs the trial on a with the delete's own record lost: the
// process stops with the row armed for the next start ("due").
func (e *adoptEnv) crashed() {
	t := e.t
	t.Helper()
	hold, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var stopped bool
	setBeforeWrite(e.a.claims, func(ctx context.Context) bool {
		kind, _ := ctx.Value(claimOpKindKey{}).(string)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.kinds[kind] = true
		switch {
		case kind == "hold":
			once.Do(func() { close(entered); e.mu.Unlock(); <-hold; e.mu.Lock() })
		case stopped || kind == "lost":
			return false
		case kind == "removing":
			stopped = true // the process stops here
			return false
		}
		return true
	})
	e.a.claims.write("hold", `SELECT 1`)
	<-entered
	if err := e.f.run(core.WithExplicitPlay(t.Context()), e.a); !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("trial: %v", err)
	}
	close(hold)
	waitFor(t, "the deferred decision", func() bool { return e.saw("kept") })
	e.a.SetCluster(nil)
	e.a.Close()
	var state string
	if err := e.db.QueryRow(`SELECT remove_state FROM debrid_claims`).Scan(&state); err != nil || state != removeDue {
		t.Fatalf("after the crash %q (%v), want %q", state, err, removeDue)
	}
	e.f.listed.Store(true)
	e.f.clock.add(2 * time.Second)
}

// A start finishing an armed removal keeps an item another node adopted
// since the trial (its record of the item, read after the start's own
// record).
func TestRemovalAdoptedItemIsKeptAtStart(t *testing.T) {
	for _, kind := range deletingKindsWithAllDebrid {
		for _, row := range []struct {
			name    string
			nodes   int
			before  func(e *adoptEnv) // on b, before the start
			removes int32
		}{
			{"nothing adopts it", 0, nil, 1},
			{"nothing adopts it, cluster", 2, nil, 1},
			{"another node's queued download adopted it", 2, queueDownload, 0},
			{"another node's Play adopted it", 2, playAdopts, 0},
		} {
			t.Run(kind+"/"+row.name, func(t *testing.T) {
				e := newAdoptEnv(t, kind, row.nodes)
				e.crashed()
				if row.before != nil {
					row.before(e)
				}
				var node clusterbus.Node
				if row.nodes > 0 {
					node = clusterbus.NewHub().Node("a")
				}
				s := e.f.service(e.db, node)
				s.cleanups.Wait()
				flushClaims(t, s.claims)
				if got := e.f.removes.Load(); got != row.removes {
					t.Fatalf("deletes %d, want %d", got, row.removes)
				}
				// The trial's row is the oldest: a queued download that
				// re-sends the add writes its own claim.
				want := removeKept
				if row.removes > 0 {
					want = "removed"
				}
				var state string
				if err := e.db.QueryRow(`SELECT remove_state FROM debrid_claims ORDER BY sent_at, claim_id LIMIT 1`).Scan(&state); err != nil || state != want {
					t.Fatalf("row %q (%v), want %q", state, err, want)
				}
				// A second start finds nothing left to decide.
				s.Close()
				if row.nodes > 0 {
					node = clusterbus.NewHub().Node("a")
				}
				s2 := e.f.service(e.db, node)
				s2.cleanups.Wait()
				flushClaims(t, s2.claims)
				if got := e.f.removes.Load(); got != row.removes {
					t.Fatalf("after a second start deletes %d, want %d", got, row.removes)
				}
				if err := e.db.QueryRow(`SELECT remove_state FROM debrid_claims ORDER BY sent_at, claim_id LIMIT 1`).Scan(&state); err != nil || state != want {
					t.Fatalf("after a second start row %q (%v), want %q", state, err, want)
				}
			})
		}
	}
}

// Each of the three adoption checks on its own, so none hides behind the
// others: an acquisition on this node that adopts the item marks its
// pending delete taken; a queued download on this node that follows the
// item stops the delete where it leaves; another node's record of the
// item keeps it when the delete's checks read what is committed.
func TestRemovalAdoptionChecks(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, row := range []struct {
			name string
			take func(*adoptEnv)
		}{{"a queued download", queueDownload}, {"a Play", playAdopts}} {
			t.Run(kind+"/"+row.name+" adopting the item marks its pending delete", func(t *testing.T) {
				e := newAdoptEnv(t, kind, 0)
				scope := claimTestScope(e.db, kind, true)
				scope.svc, scope.providerID, scope.accountFP = e.a, e.a.active()[0].config().ID, e.a.active()[0].accountFP()
				a := takeupAttempt(t, scope, "77")
				defer a.pend("77")()
				e.f.listed.Store(true)
				row.take(e)
				if !a.isTaken() {
					t.Fatal("the pending delete was not marked taken")
				}
			})
		}
		t.Run(kind+"/a queued download on this node follows the item", func(t *testing.T) {
			scope := claimTestScope(store.OpenTest(t), kind, true)
			svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			scope.svc = svc
			a := takeupAttempt(t, scope, "T1")
			if !sendsAt(a, "T1") {
				t.Fatal("control: the delete would not leave")
			}
			svc.queuedMu.Lock()
			svc.setQueuedLocked("title|1", queuedDownload{hash: testHash, provider: scope.providerID, torrent: "T2", at: claimTestNow})
			svc.queuedMu.Unlock()
			if !sendsAt(a, "T1") {
				t.Fatal("a queued download of another item kept it")
			}
			svc.queuedMu.Lock()
			svc.setQueuedLocked("title|1", queuedDownload{hash: testHash, provider: scope.providerID, torrent: "T1", at: claimTestNow})
			svc.queuedMu.Unlock()
			if sendsAt(a, "T1") {
				t.Fatal("deleted the item a queued download follows")
			}
		})
		for _, row := range []struct {
			name           string
			provider, hash string
			item           string
			kept           bool
		}{
			{"names the item", "", testHash, "T1", true},
			{"names the item, the trial's hash in capitals", "", testHash, "T1", true},
			{"names another item", "", testHash, "T2", false},
			{"names the item for another hash", "", strings.Repeat("cd", 20), "T1", false},
			{"names the item on another provider", "other", testHash, "T1", false},
		} {
			t.Run(kind+"/another node's record "+row.name, func(t *testing.T) {
				db := store.OpenTest(t)
				scope := claimTestScope(db, kind, true)
				if strings.Contains(row.name, "capitals") {
					scope.hash = strings.ToUpper(testHash)
				}
				a := takeupAttempt(t, scope, "T1")
				provider := scope.providerID
				if row.provider != "" {
					provider = row.provider
				}
				if _, err := db.Exec(`INSERT INTO debrid_torrents (provider_id, info_hash, torrent_id, cached, checked_at) VALUES (?, ?, ?, 0, 1)`, provider, row.hash, row.item); err != nil {
					t.Fatal(err)
				}
				if got := a.adoptionRecorded(t.Context(), "T1"); got != row.kept {
					t.Fatalf("recorded %v, want %v", got, row.kept)
				}
			})
		}
		t.Run(kind+"/another node's record unreadable", func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, kind, true)
			a := takeupAttempt(t, scope, "T1")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if !a.adoptionRecorded(ctx, "T1") {
				t.Fatal("an unreadable record let the delete leave")
			}
		})
	}
}

// A start deletes an armed item only when the provider's read of that id
// names the trial's hash: a missing hash on either side is never a match,
// and a hash that differs only in case is the same. Every veto settles the
// row kept.
func TestRemovalStartIdentity(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, row := range []struct {
			name     string
			recorded string // the row's hash ("-" for none)
			reported string // the provider's ("-" for none)
			state    string // the fixture's state at the start
			removes  int32
		}{
			{"same item", "", "", "", 1},
			{"same item, hash recorded in capitals", strings.ToUpper(testHash), "", "", 1},
			{"no hash on either side", "-", "-", "", 0},
			{"no hash recorded", "-", "", "", 0},
			{"no hash reported", "", "-", "", 0},
			{"another hash reported", "", strings.Repeat("cd", 20), "", 0},
			{"unreadable", "", "", "failure", 0},
		} {
			t.Run(kind+"/"+row.name, func(t *testing.T) {
				e := newAdoptEnv(t, kind, 0)
				e.crashed()
				if row.recorded != "" {
					if _, err := e.db.Exec(`UPDATE debrid_claims SET info_hash=?`, strings.TrimPrefix(row.recorded, "-")); err != nil {
						t.Fatal(err)
					}
				}
				if row.reported != "" {
					e.f.itemHash.Store(row.reported)
				}
				if row.state != "" {
					e.f.state.Store(row.state)
				}
				var reads atomic.Int32
				e.f.onItem.Store(func(context.Context) { reads.Add(1) })
				s := e.f.service(e.db, nil)
				s.cleanups.Wait()
				flushClaims(t, s.claims)
				if got := e.f.removes.Load(); got != row.removes {
					t.Fatalf("deletes %d, want %d", got, row.removes)
				}
				if row.recorded == "-" && reads.Load() != 0 {
					t.Fatalf("read the item %d times with no hash recorded to compare", reads.Load())
				}
				var state string
				if err := e.db.QueryRow(`SELECT remove_state FROM debrid_claims`).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if want := map[int32]string{0: removeKept, 1: "removed"}[row.removes]; state != want {
					t.Fatalf("row %q, want %q", state, want)
				}
			})
		}
	}
}

// Evidence of adoption is keyed by the account, not the provider id: one
// account's credentials configured under two provider ids share it. An
// acquisition through the other id takes the pending delete up, a queued
// download through it stops the delete, and its committed record keeps
// the item at the delete's re-check, as does a committed pending answer
// for the account (a private Play keeps no torrent record).
func TestRemovalAdoptionSameAccountTwoIDs(t *testing.T) {
	for _, kind := range deletingKinds {
		setup := func(t *testing.T) (*lifecycleAccount, *sql.DB, *Service, *claimAttempt) {
			f := newLifecycle(t, kind, "cleanup")
			db := store.OpenTest(t)
			svc := f.serviceAs(db, nil, "account", "account2", "elsewhere")
			e := svc.entryByID("account")
			scope := claimTestScope(db, kind, true)
			scope.svc, scope.providerID, scope.accountFP, scope.now = svc, "account", e.accountFP(), f.clock.now
			a := takeupAttempt(t, scope, "77")
			t.Cleanup(a.pend("77"))
			return f, db, svc, a
		}
		t.Run(kind+"/a Play through the other id takes it up", func(t *testing.T) {
			f, _, svc, a := setup(t)
			f.listed.Store(true)
			_, err := svc.acquireOn(core.WithExplicitPlay(t.Context()), svc.entryByID("account2"), Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), TorrentID: "77"}, acquireReq(false).Choose, false, false)
			if pendingTorrent(err) != "77" {
				t.Fatalf("Play: %v", err)
			}
			if !a.isTaken() {
				t.Fatal("the pending delete was not marked taken")
			}
		})
		t.Run(kind+"/a queued download through the other id", func(t *testing.T) {
			_, _, svc, a := setup(t)
			for _, row := range []struct {
				provider, item string
				leaves         bool
			}{{"account2", "78", true}, {"account2", "77", false}, {"elsewhere", "77", true}} {
				svc.queuedMu.Lock()
				svc.setQueuedLocked("title|1", queuedDownload{hash: testHash, provider: row.provider, torrent: row.item, at: claimTestNow})
				svc.queuedMu.Unlock()
				if got := sendsAt(a, "77"); got != row.leaves {
					t.Fatalf("queued on %s naming %s: delete leaves %v, want %v", row.provider, row.item, got, row.leaves)
				}
			}
		})
		t.Run(kind+"/a record through the other id", func(t *testing.T) {
			for _, row := range []struct {
				provider string
				kept     bool
			}{{"account2", true}, {"elsewhere", false}} {
				_, db, _, a := setup(t)
				if _, err := db.Exec(`INSERT INTO debrid_torrents (provider_id, info_hash, torrent_id, cached, checked_at) VALUES (?, ?, '77', 0, 1)`, row.provider, testHash); err != nil {
					t.Fatal(err)
				}
				if got := a.adoptionRecorded(t.Context(), "77"); got != row.kept {
					t.Fatalf("record on %s: kept %v, want %v", row.provider, got, row.kept)
				}
			}
		})
		t.Run(kind+"/a pending answer for the account", func(t *testing.T) {
			for _, row := range []struct {
				name    string
				account string // a provider id; "" for the trial's
				verdict string
				item    string
				expires time.Duration
				kept    bool
			}{
				{"names the item", "", answerPending, "77", time.Hour, true},
				{"expired", "", answerPending, "77", -time.Hour, false},
				{"another item", "", answerPending, "78", time.Hour, false},
				{"not pending", "", answerCold, "77", time.Hour, false},
				{"another account", "elsewhere", answerPending, "77", time.Hour, false},
			} {
				f, db, svc, a := setup(t)
				account := a.scope.accountFP
				if row.account != "" {
					account = svc.entryByID(row.account).accountFP()
				}
				if _, err := db.Exec(`INSERT INTO debrid_answers (account, info_hash, file_key, verdict, torrent_id, files, expires_at) VALUES (?, ?, '', ?, ?, 'null', ?)`,
					account, testHash, row.verdict, row.item, f.clock.now().Add(row.expires).Unix()); err != nil {
					t.Fatal(err)
				}
				if got := a.adoptionRecorded(t.Context(), "77"); got != row.kept {
					t.Fatalf("%s: kept %v, want %v", row.name, got, row.kept)
				}
			}
		})
	}
}

// A trackerless private Play's answer hides the provider's pending id (a
// private miss), yet the Play adopted the item: it is taken up on its node
// before the id is hidden, and another node's delete sees its pending
// answer for the account. Rows are the cases where the Play reaches the
// item: without a held id only Torrin's lookup finds it (the others check
// the cache first and stop). Another node holding the id on Real-Debrid or
// Torrin is a stated limit: neither leaves a record of it. Torrin's second
// submit on another node protects the item once its claim has committed,
// and the claim is written asynchronously, so that row waits for it before
// the first node decides; on one node the take-up is in memory at once.
func TestRemovalPrivatePlayAdopts(t *testing.T) {
	type row struct {
		kind  string
		nodes int
		held  bool
	}
	var rows []row
	for _, kind := range deletingKinds {
		rows = append(rows, row{kind, 0, true})
	}
	rows = append(rows, row{"torrin", 0, false}, row{"torrin", 1, false}, row{"torrin", 2, false}, row{"alldebrid", 2, true}, row{"torbox", 2, true})
	for _, r := range rows {
		name := r.kind + "/on this node"
		if r.nodes == 1 {
			name = r.kind + "/on one cluster node"
		} else if r.nodes == 2 {
			name = r.kind + "/on another node"
		}
		if r.held {
			name += ", holding the id"
		} else if r.nodes == 2 {
			name += ", second submit committed"
		} else {
			name += ", second submit answered"
		}
		t.Run(name, func(t *testing.T) {
			e := newAdoptEnv(t, r.kind, r.nodes)
			var took, claimErr error
			var committed bool
			play := func(e *adoptEnv) {
				p := Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), Private: true}
				if r.held {
					p.TorrentID = "77"
				}
				_, took = e.b.acquireOn(core.WithExplicitPlay(t.Context()), e.b.active()[0], p, acquireReq(false).Choose, false, false)
				if r.kind == "torrin" && r.nodes == 2 {
					flushClaims(t, e.b.claims)
					claimErr = e.db.QueryRowContext(t.Context(), `SELECT EXISTS(
						SELECT 1 FROM debrid_claims
						WHERE node_id = 'b' AND account_fp = ? AND info_hash = ?
						AND item_id = '77' AND state = 'acked'
					)`, e.b.active()[0].accountFP(), testHash).Scan(&committed)
				}
			}
			wantProof, wantState := proofStrong, removeKept
			var attemptedRemoval atomic.Bool
			switch r.kind {
			case "torbox":
				// The one-second timestamp proof cannot start a removal.
				// Exercise the same cross-node private Play on the retained ID.
				wantProof, wantState = proofPartial, ""
				setBeforeWrite(e.a.claims, func(ctx context.Context) bool {
					if ctx.Value(claimOpKindKey{}) == "removing" {
						attemptedRemoval.Store(true)
					}
					return true
				})
				if err := e.f.run(core.WithExplicitPlay(t.Context()), e.a); !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "77" || e.f.adds.Load() != 1 {
					t.Fatalf("TorBox trial: %v, adds %d", err, e.f.adds.Load())
				}
				e.f.listed.Store(true)
				e.f.clock.add(6 * time.Second)
				play(e)
			case "alldebrid":
				wantProof = proofADFresh
				e.trial(play)
			default:
				e.trial(play)
			}
			if !errors.Is(took, core.ErrPrivateUncached) {
				t.Fatalf("the private Play answered %v", took)
			}
			if r.kind == "torrin" && !r.held {
				if got := e.f.adds.Load(); got != 2 {
					t.Fatalf("submitted %d adds, want two", got)
				}
				if r.nodes == 2 && (claimErr != nil || !committed) {
					t.Fatalf("the second node's matching claim did not commit before the first removal decision: %v", claimErr)
				}
			}
			// An ack may start removal work after the acquire call returns.
			// Flush its callback before waiting for the work and its writes.
			for _, svc := range []*Service{e.a, e.b} {
				flushClaims(t, svc.claims)
				svc.cleanups.Wait()
				flushClaims(t, svc.claims)
				if e.a == e.b {
					break
				}
			}
			if got := e.f.removes.Load(); got != 0 {
				t.Fatalf("deleted the item a private Play adopted (%d)", got)
			}
			if r.kind == "torbox" && (attemptedRemoval.Load() || e.f.adds.Load() != 1) {
				t.Fatalf("retained TorBox item: removal intent attempted=%t, adds=%d", attemptedRemoval.Load(), e.f.adds.Load())
			}
			var proof, removeState string
			var started int64
			err := e.db.QueryRowContext(t.Context(), `SELECT proof, remove_state, remove_started_at FROM debrid_claims ORDER BY sent_at, claim_id LIMIT 1`).Scan(&proof, &removeState, &started)
			if err != nil || proof != wantProof || removeState != wantState || (started != 0) != (wantState == removeKept) {
				t.Fatalf("trial's proof=%q removal=%q started=%d (%v), want proof=%q removal=%q", proof, removeState, started, err, wantProof, wantState)
			}
		})
	}
}

// A take-up whose provider is no longer configured names no account: it
// marks the item's pending deletes on every account, keeping too much
// rather than too little, and no other item.
func TestRemovalTakeUpUnknownAccount(t *testing.T) {
	svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
	pending := map[string]*claimAttempt{}
	for _, r := range []struct{ name, account, item string }{{"x/77", "fp-x", "77"}, {"y/77", "fp-y", "77"}, {"x/78", "fp-x", "78"}} {
		scope := claimTestScope(store.OpenTest(t), "realdebrid", true)
		scope.svc, scope.accountFP = svc, r.account
		a := takeupAttempt(t, scope, r.item)
		t.Cleanup(a.pend(r.item))
		pending[r.name] = a
	}
	svc.takeUp("", "77")
	for name, want := range map[string]bool{"x/77": true, "y/77": true, "x/78": false} {
		if got := pending[name].isTaken(); got != want {
			t.Fatalf("%s taken %v, want %v", name, got, want)
		}
	}
	svc.takeUp("fp-x", "78")
	if !pending["x/78"].isTaken() {
		t.Fatal("a take-up on the account missed its item")
	}
}

// Evidence keyed by a provider id that is not configured (its alias
// disabled or removed from the configuration) cannot be mapped to an
// account: a recorded torrent or a queued download counts for every
// account. A pending answer is keyed by the account fingerprint itself,
// which a disabled or removed alias of the same account shares: it counts
// for that account only, and one of a different account, configured or
// not, does not. Evidence under a configured provider on another account
// does not count.
func TestRemovalAdoptionUnmappedCountsEverywhere(t *testing.T) {
	type check struct {
		name    string
		put     func(t *testing.T, db *sql.DB, svc *Service, provider, account string)
		kept    func(a *claimAttempt) bool
		answers bool // keyed by the account fingerprint
	}
	checks := []check{
		{"a recorded torrent", func(t *testing.T, db *sql.DB, _ *Service, provider, _ string) {
			if _, err := db.Exec(`INSERT INTO debrid_torrents (provider_id, info_hash, torrent_id, cached, checked_at) VALUES (?, ?, '77', 0, 1)`, provider, testHash); err != nil {
				t.Fatal(err)
			}
		}, func(a *claimAttempt) bool { return a.adoptionRecorded(context.Background(), "77") }, false},
		{"a pending answer", func(t *testing.T, db *sql.DB, _ *Service, _, account string) {
			if _, err := db.Exec(`INSERT INTO debrid_answers (account, info_hash, file_key, verdict, torrent_id, files, expires_at) VALUES (?, ?, '', ?, '77', 'null', ?)`,
				account, testHash, answerPending, claimTestNow.Add(time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
		}, func(a *claimAttempt) bool { return a.adoptionRecorded(context.Background(), "77") }, true},
		{"a queued download", func(_ *testing.T, _ *sql.DB, svc *Service, provider, _ string) {
			svc.queuedMu.Lock()
			svc.setQueuedLocked("title|1", queuedDownload{hash: testHash, provider: provider, torrent: "77", at: claimTestNow})
			svc.queuedMu.Unlock()
		}, func(a *claimAttempt) bool { return !sendsAt(a, "77") }, false},
	}
	for _, kind := range deletingKinds {
		for _, c := range checks {
			for _, row := range []struct {
				name     string
				ids      []string // the configuration
				provider string   // whose evidence it is
				account  string   // the answer's account: "" = the item's own
				kept     bool
				answers  bool // a row for the answers alone
			}{
				{"the alias disabled", []string{"account", "off:account2"}, "account2", "", true, false},
				{"the alias removed from the configuration", []string{"account"}, "account2", "", true, false},
				{"a configured provider on another account", []string{"account", "elsewhere"}, "elsewhere", "elsewhere", false, false},
				{"an account not configured", []string{"account"}, "", "gone", false, true},
			} {
				if row.answers && !c.answers {
					continue
				}
				t.Run(kind+"/"+c.name+", "+row.name, func(t *testing.T) {
					f := newLifecycle(t, kind, "cleanup")
					db := store.OpenTest(t)
					svc := f.serviceAs(db, nil, row.ids...)
					e := svc.entryByID("account")
					scope := claimTestScope(db, kind, true)
					scope.svc, scope.providerID, scope.accountFP, scope.now = svc, "account", e.accountFP(), func() time.Time { return claimTestNow }
					a := takeupAttempt(t, scope, "77")
					t.Cleanup(a.pend("77"))
					// A pending answer is keyed by the account fingerprint:
					// a disabled or removed alias of the account writes the
					// account's own.
					account := e.accountFP()
					switch row.account {
					case "elsewhere":
						account = svc.entryByID("elsewhere").accountFP()
					case "gone":
						account = accountFingerprint(kind, testKey+"-gone")
					}
					c.put(t, db, svc, row.provider, account)
					if got := c.kept(a); got != row.kept {
						t.Fatalf("kept %v, want %v", got, row.kept)
					}
				})
			}
		}
	}
}

// Another add whose answer names the item (a provider that returns the
// item it already holds for the hash) adopts it: a pending delete of it is
// taken up at the answer, before any claim of the add has committed.
func TestRemovalAddAnswerTakesUp(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, row := range []struct {
			name, account, item string
			taken               bool
		}{
			{"names the item", "", "77", true},
			{"names another item", "", "78", false},
			{"names the item on another account", "fp-elsewhere", "77", false},
		} {
			t.Run(kind+"/"+row.name, func(t *testing.T) {
				db := store.OpenTest(t)
				svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
				scope := claimTestScope(db, kind, true)
				scope.svc = svc
				a := takeupAttempt(t, scope, "77")
				t.Cleanup(a.pend("77"))
				other := claimTestScope(db, kind, true)
				other.svc = svc
				if row.account != "" {
					other.accountFP = row.account
				}
				b := other.begin()
				b.send(context.Background())
				ans, _ := ruleAnswer(kind)
				ans.itemID = row.item
				b.ack(ans)
				if got := a.isTaken(); got != row.taken {
					t.Fatalf("taken %v, want %v", got, row.taken)
				}
			})
		}
	}
}
