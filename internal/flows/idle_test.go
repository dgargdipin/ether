package flows

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

// idleEngine runs an Engine over a fresh database inside a synctest bubble,
// so time.Sleep advances the fake clock the engine and its timers use.
type idleEngine struct {
	eng   *Engine
	st    *SQLStore
	qs    *store.QueryStats
	calls chan string

	mu    sync.Mutex
	armed time.Time // the deadline the leader last slept on (zero: none)
	naps  int       // how many times the leader went to sleep
}

func startIdleEngine(t *testing.T, flows ...Flow) *idleEngine {
	t.Helper()
	db := store.OpenTest(t)
	h := &idleEngine{st: NewSQLStore(db), calls: make(chan string, 16)}
	actions := NewActionRegistry()
	if err := actions.Register(newFakeAction("act.idle", false, func(_ context.Context, actx ActionContext, _ map[string]any) (ActionResult, error) {
		h.calls <- actx.RunID
		return ActionResult{}, nil
	})); err != nil {
		t.Fatal(err)
	}
	for _, f := range flows {
		if _, err := h.st.SaveFlow(context.Background(), f); err != nil {
			t.Fatalf("SaveFlow: %v", err)
		}
	}
	ctx, qs := store.WithQueryStats(context.Background())
	h.qs = qs
	ctx, cancel := context.WithCancel(ctx)
	// Retention is scheduled by the server's maintenance, as in the app.
	h.eng = NewEngine(EngineOptions{Store: h.st, Bus: events.NewBus(events.BusOptions{}), Actions: actions, NodeID: "idle-node", ScheduleRetentionExternally: true})
	h.eng.idleHook = func(at time.Time) {
		h.mu.Lock()
		h.armed, h.naps = at, h.naps+1
		h.mu.Unlock()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.eng.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	synctest.Wait()
	return h
}

func (h *idleEngine) sleeping() (time.Time, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.armed, h.naps
}

// An idle server (no flows, no runs) must not take the SQLite writer: beta 8's
// one-second ClaimDueRuns transaction was a foreground writer that an online
// index build kept yielding to. It must not even read while idle.
func TestIdleEngineOpensNoWriteTransactions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := startIdleEngine(t)
		if n := h.qs.WriteTransactions(); n != 0 {
			t.Fatalf("the startup sweep of an empty runtime opened %d write transactions", n)
		}
		queries := h.qs.Queries()
		armed, naps := h.sleeping()
		if !armed.IsZero() || naps != 1 {
			t.Fatalf("the idle leader armed %v after %d sleeps, want no timer", armed, naps)
		}

		time.Sleep(time.Hour)
		synctest.Wait()

		if n := h.qs.WriteTransactions(); n != 0 {
			t.Errorf("an hour idle opened %d write transactions, want 0", n)
		}
		if n := h.qs.Writes(); n != 0 {
			t.Errorf("an hour idle wrote %d times, want 0", n)
		}
		if n := h.qs.Queries() - queries; n != 0 {
			t.Errorf("an hour idle ran %d queries, want 0", n)
		}
		if _, after := h.sleeping(); after != naps {
			t.Errorf("the idle leader woke %d times in an hour, want 0", after-naps)
		}
	})
}

// A manual run wakes the leader at once, a delay is resumed exactly at its
// stored wake time, and once the run is done the leader is idle again.
func TestEngineWakesOnEnqueueAndHonoursDueTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delay = 10 * time.Minute
		h := startIdleEngine(t, Flow{
			Name:    "Delayed",
			Enabled: true,
			Graph: Graph{
				SchemaVersion: SchemaVersion,
				Nodes: []Node{
					{ID: "t", Kind: NodeTriggerManual, Config: mustRawJSON(t, ManualTriggerConfig{})},
					{ID: "d", Kind: NodeLogicDelay, Config: mustRawJSON(t, DelayNodeConfig{Duration: delay.String()})},
					{ID: "a", Kind: NodeAction, Config: mustRawJSON(t, ActionNodeConfig{ActionType: "act.idle"})},
				},
				Edges: []Edge{
					{ID: "e1", Source: "t", SourceHandle: HandleNext, Target: "d"},
					{ID: "e2", Source: "d", SourceHandle: HandleNext, Target: "a"},
				},
			},
		})
		ctx := context.Background()
		flowsList, err := h.st.ListFlows(ctx)
		if err != nil || len(flowsList) != 1 {
			t.Fatalf("ListFlows = %d, %v", len(flowsList), err)
		}
		if armed, _ := h.sleeping(); !armed.IsZero() {
			t.Fatalf("a manual flow with no runs armed %v, want no timer", armed)
		}

		start := time.Now()
		run, err := h.eng.TriggerManual(ctx, flowsList[0].ID, nil)
		if err != nil {
			t.Fatalf("TriggerManual: %v", err)
		}
		synctest.Wait()
		if !time.Now().Equal(start) {
			t.Fatalf("the run was picked up after %v, want at once", time.Since(start))
		}
		got, err := h.st.GetRun(ctx, run.ID)
		if err != nil || got.Status != RunWaiting {
			t.Fatalf("after the wake the run is %+v, %v; want waiting on its delay", got, err)
		}
		armed, _ := h.sleeping()
		if want := got.WakeAt; !armed.Equal(want) || armed.Sub(start) > delay || armed.Sub(start) < delay-time.Millisecond {
			t.Fatalf("the leader armed %v, want the run's stored wake %v (%v from now)", armed, want, delay)
		}

		time.Sleep(delay - time.Second)
		synctest.Wait()
		select {
		case id := <-h.calls:
			t.Fatalf("run %s resumed before its delay", id)
		default:
		}

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case id := <-h.calls:
			if id != run.ID {
				t.Fatalf("resumed run %s, want %s", id, run.ID)
			}
		default:
			t.Fatal("the run did not resume at its stored wake time")
		}
		if got, err := h.st.GetRun(ctx, run.ID); err != nil || got.Status != RunCompleted {
			t.Fatalf("after the delay the run is %+v, %v; want completed", got, err)
		}

		// Done: no deadline is left, and nothing is written while idle.
		if armed, _ := h.sleeping(); !armed.IsZero() {
			t.Fatalf("after the run the leader armed %v, want no timer", armed)
		}
		txs, queries := h.qs.WriteTransactions(), h.qs.Queries()
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := h.qs.WriteTransactions() - txs; n != 0 {
			t.Errorf("an hour idle after the run opened %d write transactions", n)
		}
		if n := h.qs.Queries() - queries; n != 0 {
			t.Errorf("an hour idle after the run ran %d queries", n)
		}
	})
}

// A schedule fires at its stored next run and not before; between runs the
// leader sleeps on that time and opens no write transaction.
func TestEngineSleepsUntilScheduleIsDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const every = time.Hour
		h := startIdleEngine(t, Flow{
			Name:    "Hourly",
			Enabled: true,
			Graph: Graph{
				SchemaVersion: SchemaVersion,
				Nodes: []Node{
					{ID: "t", Kind: NodeTriggerSchedule, Config: mustRawJSON(t, ScheduleTriggerConfig{Every: every.String()})},
					{ID: "a", Kind: NodeAction, Config: mustRawJSON(t, ActionNodeConfig{ActionType: "act.idle"})},
				},
				Edges: []Edge{{ID: "e1", Source: "t", SourceHandle: HandleNext, Target: "a"}},
			},
		})
		armed, _ := h.sleeping()
		if armed.IsZero() {
			t.Fatal("an hourly schedule armed no timer")
		}
		wait := time.Until(armed)
		if wait <= 0 || wait > every {
			t.Fatalf("the schedule is due in %v, want within %v", wait, every)
		}
		txs := h.qs.WriteTransactions()

		time.Sleep(wait - time.Second)
		synctest.Wait()
		select {
		case <-h.calls:
			t.Fatal("the schedule fired early")
		default:
		}
		if n := h.qs.WriteTransactions() - txs; n != 0 {
			t.Errorf("waiting for the schedule opened %d write transactions", n)
		}

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-h.calls:
		default:
			t.Fatal("the schedule did not fire at its stored time")
		}
		next, _ := h.sleeping()
		if !next.Equal(armed.Add(every)) {
			t.Errorf("after firing the leader armed %v, want the next run %v", next, armed.Add(every))
		}
	})
}
