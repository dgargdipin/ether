package playback

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Keep the resolved payload under an existing owner while tracing admission.
// A first-ever NZB open also publishes its payload capabilities, an independent
// transaction which must remain visible in a full request trace.
func holdDecisionPayload(t *testing.T, h *harness) {
	t.Helper()
	p := h.m.resume.payload
	o, err := p.reserve(t.Context(), owner.ID, "plex", "fixture", "other-source", nzbHash([]byte("nzb-A")), "source-open")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.release(context.Background(), o); err != nil {
			t.Error(err)
		}
	})
}

// These fixtures disable automatic Usenet admission before taking the
// snapshot lock. The synchronous viewing-slot transaction does not use it.
func holdDecisionReconciliation(t *testing.T, r *registry) func() {
	t.Helper()
	r.usenetMu.Lock()
	release := sync.OnceFunc(r.usenetMu.Unlock)
	t.Cleanup(release)
	return release
}

func checkDecisionSQL(t *testing.T, trace *store.QueryStats, writes, txns int64) {
	t.Helper()
	if trace.Writes() != writes || trace.WriteTransactions() != txns {
		t.Fatalf("decision SQL = %d writes in %d write transactions, want %d in %d; statements: %+v",
			trace.Writes(), trace.WriteTransactions(), writes, txns, trace.Statements())
	}
}

func decisionStatementCount(trace *store.QueryStats, prefix string) int64 {
	var count int64
	for _, stmt := range trace.Statements() {
		if strings.HasPrefix(strings.TrimSpace(stmt.SQL), prefix) {
			count += stmt.Count
		}
	}
	return count
}

func waitForPreparedDecisionOnPeer(t *testing.T, ctx context.Context, peer *Manager, id string) {
	t.Helper()
	eventually(t, "peer sees the prepared session", func() bool {
		for _, remote := range peer.RemoteSessions(ctx) {
			if remote.ID == id {
				return remote.PreparedOnly
			}
		}
		return false
	})
}

func TestPlexDecisionPreparationWritesOnlyForNewEnforcedAdmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		limit      int
		fastWorker bool
	}{
		{name: "limits disabled"},
		{name: "limits enforced", limit: 1},
		{name: "limits disabled fast worker", fastWorker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := make(chan struct{})
			entered := make(chan struct{}, 1)
			a, b, _ := twoNodes(t, func(h *harness, o *Options) {
				h.cfg.Server.MaxStreams = tc.limit
				h.cfg.Server.DefaultStreamLimit = tc.limit
				h.cfg.Usenet.Providers = nil
				o.SessionHeartbeat = time.Hour
				o.PrepareTimeout = 20 * time.Second
				h.testEngine = &heldDecisionSourceEngine{Engine: h.engine, open: open, entered: entered}
			})
			holdDecisionPayload(t, a)
			var release func()
			if !tc.fastWorker {
				release = holdDecisionReconciliation(t, a.m.reg)
			}
			caps := defaultCaps("plex-tv")
			caps.Protocol = "plex"
			ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 15*time.Second)
			defer cancel()
			waitForSnapshot := func(id, kind string, updated int64) {
				t.Helper()
				eventually(t, "registry publishes "+kind+" "+id, func() bool {
					var found bool
					return a.db.QueryRowContext(ctx, `SELECT EXISTS (
						SELECT 1 FROM playback_live_sessions WHERE id=? AND node_id=? AND kind=? AND updated_at=?
					)`, id, a.m.reg.self, kind, updated).Scan(&found) == nil && found
				})
			}

			request, freshTrace := store.WithQueryStats(ctx)
			type result struct {
				session *core.PlaySession
				err     error
			}
			done := make(chan result, 1)
			go func() {
				// This is the source preparation API called by universal decision GET.
				ps, err := a.m.PrepareWithin(request, 0, owner, movieKey, caps, "", false)
				done <- result{session: ps, err: err}
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("decision did not reach source open:", ctx.Err())
			}
			if tc.fastWorker {
				// Let the worker publish the pending snapshot before the source
				// opens, while this same request is still in flight.
				id := a.m.prepareIdentity(owner.ID, movieKey, caps, "", false, true)
				waitForSnapshot(pendingID(a.m.reg.self, id), unitPending, a.clock.Now().UnixMilli())
				checkDecisionSQL(t, freshTrace, 3, 1)
			} else if tc.limit == 0 {
				// Reserve has queued its wake before Open. Make sure the
				// worker takes it so the later registration queues its own.
				eventually(t, "worker takes the pending wake", func() bool { return len(a.m.reg.kick) == 0 })
			}
			close(open)
			first := <-done
			if first.err != nil {
				t.Fatal(first.err)
			}
			fresh := first.session
			if !tc.fastWorker {
				checkDecisionSQL(t, freshTrace, int64(tc.limit), int64(tc.limit))
				release()
			}
			waitForPreparedDecisionOnPeer(t, ctx, b.m, fresh.ID)
			// Each nonempty reconciliation performs an upsert and two
			// deletes. Disabled admission wakes twice, while enforced
			// admission inserts its pending claim in its own transaction.
			wantRefreshes, wantWrites := int64(2), int64(6)
			if tc.limit > 0 {
				wantRefreshes, wantWrites = 1, 4
			}
			eventually(t, "request trace records each registry sweep", func() bool {
				return decisionStatementCount(freshTrace, "DELETE FROM playback_live_sessions WHERE updated_at<") >= wantRefreshes
			})
			releaseRepeat := holdDecisionReconciliation(t, a.m.reg)
			checkDecisionSQL(t, freshTrace, wantWrites, 2)

			// A distinct timestamp confirms the repeat's own refresh committed
			// after releasing the worker.
			a.clock.Advance(time.Millisecond)
			repeat, repeatTrace := store.WithQueryStats(ctx)
			reused, err := a.m.PrepareWithin(repeat, 0, owner, movieKey, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if reused.ID != fresh.ID || !reused.PreparedOnly {
				t.Fatalf("repeat decision did not reuse the prepared source: first=%s second=%s prepared=%t", fresh.ID, reused.ID, reused.PreparedOnly)
			}
			checkDecisionSQL(t, repeatTrace, 0, 0)
			releaseRepeat()
			waitForSnapshot(reused.ID, unitSession, a.clock.Now().UnixMilli())
			checkDecisionSQL(t, repeatTrace, 3, 1)
		})
	}
}

func TestPlexNegotiationDefersPlaybackRecording(t *testing.T) {
	for _, tc := range []struct {
		name       string
		head       bool
		limit      int
		wantWrites int64
	}{
		{name: "GET unlimited"},
		{name: "GET enforced", limit: 1, wantWrites: 1},
		{name: "HEAD enforced", head: true, limit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, _ := twoNodes(t, func(h *harness, o *Options) {
				h.cfg.Server.MaxStreams = tc.limit
				h.cfg.Server.DefaultStreamLimit = tc.limit
				h.cfg.Usenet.Providers = nil
				o.SessionHeartbeat = time.Hour
			})
			holdDecisionPayload(t, a)
			release := holdDecisionReconciliation(t, a.m.reg)
			var timelineMu sync.Mutex
			var timeline []TimelineEvent
			a.m.deps.Timeline = func(ev TimelineEvent) {
				timelineMu.Lock()
				defer timelineMu.Unlock()
				timeline = append(timeline, ev)
			}
			openingMilestones := func() []TimelineEvent {
				timelineMu.Lock()
				defer timelineMu.Unlock()
				return append([]TimelineEvent(nil), timeline...)
			}
			caps := defaultCaps("plex-tv")
			caps.Protocol = "plex"
			negotiation := core.WithPlexDecision(core.WithExplicitPlay(t.Context()), tc.head)

			request, trace := store.WithQueryStats(negotiation)
			prepared, err := a.m.PrepareWithin(request, 0, owner, movieKey, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			checkDecisionSQL(t, trace, tc.wantWrites, tc.wantWrites)
			repeat, repeatTrace := store.WithQueryStats(negotiation)
			reused, err := a.m.PrepareWithin(repeat, 0, owner, movieKey, caps, "", false)
			if err != nil || reused.ID != prepared.ID {
				t.Fatalf("repeat decision source = %+v, %v", reused, err)
			}
			checkDecisionSQL(t, repeatTrace, 0, 0)
			if events := openingMilestones(); len(events) != 0 {
				t.Fatalf("decision emitted a persisted timeline: %+v", events)
			}
			rows := a.m.reg.desired()
			if tc.head && len(rows) != 0 || !tc.head && (len(rows) != 1 || rows[0].kind != unitSession || rows[0].id != prepared.ID) {
				t.Fatalf("negotiation heartbeat contains %v", rows)
			}

			if tc.head {
				// A subsequent GET must acquire the real slot, independently
				// of the HEAD which only checked availability.
				get, getTrace := store.WithQueryStats(core.WithPlexDecision(core.WithExplicitPlay(t.Context()), false))
				prepared, err = a.m.PrepareWithin(get, 0, owner, movieKey, caps, "", false)
				if err != nil || prepared.ID == reused.ID {
					t.Fatalf("GET after HEAD source = %+v, %v", prepared, err)
				}
				checkDecisionSQL(t, getTrace, 1, 1)
			}
			release()
			waitForPreparedDecisionOnPeer(t, t.Context(), b.m, prepared.ID)
			if tc.limit > 0 {
				// The in-flight claim excluded a racing source. Once prepared,
				// the same client can move to another node without double-counting.
				holdDecisionPayload(t, b)
				get := core.WithPlexDecision(core.WithExplicitPlay(t.Context()), false)
				if _, err := b.m.PrepareWithin(get, 0, owner, movieKey, caps, "", false); err != nil {
					t.Fatalf("peer could not prepare for the same client: %v", err)
				}
			}
			if !a.m.MarkSurfaceOpened(prepared.ID) {
				t.Fatal("open prepared source")
			}
			a.m.SetDecision(prepared.ID, core.Decision{Kind: core.DecisionDirectPlay})
			if events := openingMilestones(); len(events) < 2 || events[0].Kind != "started" || events[len(events)-1].Kind != "decision" {
				t.Fatalf("delivery did not publish opening milestones: %+v", events)
			}
			rows = a.m.reg.desired()
			if len(rows) != 1 || rows[0].id != prepared.ID || rows[0].kind != unitSession {
				t.Fatalf("delivery heartbeat contains %v", rows)
			}
		})
	}
}

func TestPlexDecisionTerminalFailurePublishesTimeline(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		t.Run(method, func(t *testing.T) {
			ctx := core.WithPlexDecision(t.Context(), method == "HEAD")
			var kinds []string
			m := &Manager{now: time.Now, deps: Deps{Timeline: func(ev TimelineEvent) {
				kinds = append(kinds, ev.Kind)
			}}}
			s := newSession("source", identity{decisionHead: method == "HEAD"}, owner,
				defaultCaps("plex-tv"), &core.Title{Key: movieKey, Type: core.TypeMovie}, "", m.now())
			defer s.stopCancel()
			s.timelineEnabled = true
			s.decisionPending.Store(true)
			m.recordTimelineContext(ctx, s, TimelineEvent{Kind: "started", Message: "Playback requested"})
			s.decisionLogs.Add(func(got context.Context, playID string) {
				if got != ctx || playID != s.id {
					t.Errorf("diagnostic used a different context or source %q", playID)
				}
				kinds = append(kinds, "log")
			})
			if len(kinds) != 0 {
				t.Fatalf("decision persisted milestones %v before failure", kinds)
			}
			m.emitEventContext(ctx, "error", s, core.ErrNotAvailable)
			if method == "HEAD" {
				if len(kinds) != 0 {
					t.Fatalf("HEAD persisted diagnostics %v", kinds)
				}
			} else if strings.Join(kinds, ",") != "started,log,error" {
				t.Fatalf("GET failure diagnostics = %v, want opening, log and terminal error", kinds)
			}
		})
	}
}

type heldDecisionSourceEngine struct {
	core.Engine
	open    <-chan struct{}
	entered chan<- struct{}
}

func (e *heldDecisionSourceEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	select {
	case e.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.open:
		return e.Engine.Open(ctx, id, nzb)
	}
}

func TestPlexDecisionPreparationReservesOneClusterSlotAtomically(t *testing.T) {
	open := make(chan struct{})
	a, b, _ := twoNodes(t, func(h *harness, o *Options) {
		h.cfg.Server.MaxStreams = 1
		o.PrepareTimeout = 20 * time.Second
		o.SessionHeartbeat = time.Hour
		h.testEngine = &heldDecisionSourceEngine{Engine: h.engine, open: open}
	})
	holdDecisionPayload(t, a)
	holdDecisionPayload(t, b)
	releaseA := holdDecisionReconciliation(t, a.m.reg)
	releaseB := holdDecisionReconciliation(t, b.m.reg)
	type result struct {
		manager *Manager
		session *core.PlaySession
		err     error
		trace   *store.QueryStats
	}
	begin := make(chan struct{})
	results := make(chan result, 2)
	ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 15*time.Second)
	defer cancel()
	for i, m := range []*Manager{a.m, b.m} {
		caps := defaultCaps([]string{"plex-tv", "plex-phone"}[i])
		caps.Protocol = "plex"
		go func() {
			req, trace := store.WithQueryStats(ctx)
			<-begin
			ps, err := m.PrepareWithin(req, 0, owner, movieKey, caps, "", false)
			results <- result{m, ps, err, trace}
		}()
	}
	close(begin)

	denied := <-results
	if !errors.Is(denied.err, core.ErrStreamLimit) || denied.session != nil {
		t.Fatalf("competing decision = %v, %v, want stream-limit denial", denied.session, denied.err)
	}
	// The denial rolls back its admission transaction without a mutation.
	checkDecisionSQL(t, denied.trace, 0, 1)
	var pending int
	if err := a.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM playback_live_sessions WHERE kind=?", unitPending).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending stream claims = %d, %v, want 1", pending, err)
	}

	close(open)
	winner := <-results
	if winner.err != nil || winner.session == nil {
		t.Fatalf("winning decision = %v, %v, want a prepared session", winner.session, winner.err)
	}
	checkDecisionSQL(t, winner.trace, 1, 1)
	if decisionStatementCount(winner.trace, "INSERT INTO playback_live_sessions(") != 1 {
		t.Fatalf("request did not make exactly one stream claim: %+v", winner.trace.Statements())
	}
	releaseA()
	releaseB()
	eventually(t, "pending claim becomes the prepared session", func() bool {
		var count int
		var kind string
		return a.db.QueryRowContext(t.Context(), "SELECT COUNT(*), COALESCE(MIN(kind), '') FROM playback_live_sessions").
			Scan(&count, &kind) == nil && count == 1 && kind == unitSession
	})
	waitForPreparedDecisionOnPeer(t, ctx, denied.manager, winner.session.ID)
	checkDecisionSQL(t, winner.trace, 4, 2)
	eventually(t, "denied request records its empty registry check", func() bool {
		return decisionStatementCount(denied.trace, "SELECT EXISTS(SELECT 1 FROM playback_live_sessions WHERE node_id=?)") == 1
	})
	checkDecisionSQL(t, denied.trace, 0, 1)
	winner.manager.Stop(winner.session.ID)
	eventually(t, "prepared session releases its cluster claim", func() bool {
		var remaining int
		return a.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM playback_live_sessions").Scan(&remaining) == nil && remaining == 0
	})
	caps := defaultCaps("plex-retry")
	caps.Protocol = "plex"
	if _, err := denied.manager.PrepareWithin(ctx, 0, owner, movieKey, caps, "", false); err != nil {
		t.Fatalf("previously denied node could not play after cleanup: %v", err)
	}
}
