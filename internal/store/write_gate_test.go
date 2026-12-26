package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestIdleDatabaseRewriteYieldsToForegroundWriter(t *testing.T) {
	g := &writeGate{slot: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	rewrite, interrupt := context.WithCancelCause(ctx)
	defer interrupt(nil)
	release, err := g.pause(ctx, time.Now().Add(time.Minute), func() { interrupt(ErrCompactForeground) })
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	defer release()
	acquired := make(chan error, 1)
	go func() {
		err := g.acquire(ctx)
		if err == nil {
			g.release()
		}
		acquired <- err
	}()
	<-rewrite.Done()
	if cause := context.Cause(rewrite); !errors.Is(cause, ErrCompactForeground) {
		t.Fatalf("rewrite interrupted because %v", cause)
	}
	release()
	if err := <-acquired; err != nil {
		t.Fatalf("foreground writer did not get its turn: %v", err)
	}
}

func TestWritesClassifiesStatements(t *testing.T) {
	for q, want := range map[string]bool{
		"INSERT INTO a VALUES(1)": true, "  update a set b=1": true, "DELETE FROM a": true, "REPLACE INTO a VALUES(1)": true,
		"WITH x AS (SELECT 1) INSERT INTO a SELECT * FROM x": true, "SELECT 1": false, "PRAGMA wal_checkpoint(PASSIVE)": false,
		"WITH x AS (SELECT 1) SELECT * FROM x": false, "CREATE INDEX i ON a(b)": true, "DROP INDEX IF EXISTS i": true, "ALTER TABLE a ADD COLUMN c INT": true,
	} {
		if got := writes(q); got != want {
			t.Errorf("writes(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestWriteGateExtendHeldQueuesWaiterAndHonorsContext(t *testing.T) {
	g := &writeGate{slot: make(chan struct{}, 1)}
	if err := g.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.extendHeld(time.Now().Add(300 * time.Millisecond))

	// A caller with its own short deadline still cancels promptly.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := g.acquire(shortCtx); err == nil {
		t.Fatal("expected context deadline error while gate held")
	}

	// Release clears pausedUntil and wakes queued waiters in order.
	done := make(chan error, 1)
	go func() {
		if err := g.acquire(context.Background()); err != nil {
			done <- err
			return
		}
		g.release()
		done <- nil
	}()
	time.Sleep(20 * time.Millisecond)
	g.release()
	if err := <-done; err != nil {
		t.Fatalf("queued waiter failed: %v", err)
	}
	if !g.pausedUntil.IsZero() {
		t.Fatalf("pausedUntil = %v after release, want zero", g.pausedUntil)
	}
}

// A background writer that arrives while startup maintenance holds the
// gate queues through the hold — across the maintenance work's own
// acquire/release steps — and succeeds once the work finishes, instead
// of failing at the plain gate wait. Its own short context still wins.
func TestWriteGateMaintenanceQueuesBackgroundWriter(t *testing.T) {
	g := &writeGate{slot: make(chan struct{}, 1)}
	g.beginMaintenance(time.Now().Add(time.Minute))

	// Maintenance step 1 takes and releases the gate: the hold must
	// survive that release (release only clears the single-holder pause).
	if err := g.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.release()
	g.mu.Lock()
	refs, until := g.maintRefs, g.maintUntil
	g.mu.Unlock()
	if refs != 1 || until.IsZero() {
		t.Fatalf("after step release: maintRefs=%d maintUntil=%v, want hold intact", refs, until)
	}
	if wait := func() time.Duration { g.mu.Lock(); defer g.mu.Unlock(); return g.queueWaitLocked() }(); wait <= writeGateWait {
		t.Fatalf("queue wait during maintenance = %v, want beyond %v", wait, writeGateWait)
	}

	// Step 2 holds the gate while a background writer arrives.
	if err := g.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := g.acquire(shortCtx); err == nil {
		t.Fatal("expected context deadline error while maintenance held the gate")
	}
	done := make(chan error, 1)
	go func() {
		if err := g.acquire(context.Background()); err != nil {
			done <- err
			return
		}
		g.release()
		done <- nil
	}()
	time.Sleep(20 * time.Millisecond)
	g.release() // step 2 done
	g.endMaintenance()
	if err := <-done; err != nil {
		t.Fatalf("background writer queued through maintenance failed: %v", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.maintRefs != 0 || !g.maintUntil.IsZero() {
		t.Fatalf("after endMaintenance: maintRefs=%d maintUntil=%v, want cleared", g.maintRefs, g.maintUntil)
	}
	if wait := g.queueWaitLocked(); wait != writeGateWait {
		t.Fatalf("queue wait after maintenance = %v, want %v", wait, writeGateWait)
	}
}

func TestBackgroundWriteHonorsContext(t *testing.T) {
	g := &writeGate{slot: make(chan struct{}, 1), bg: make(chan struct{}, 1)}
	if err := g.admitBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.admitBackground(ctx); err == nil {
		t.Fatal("want context error while background slots are taken")
	}
	g.endBackground()
	if err := g.admitBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A writer under WithoutSQLiteWriterWait takes a free gate and never queues for a
// held one: it fails at once with ErrWriteGateBusy, and a queued waiter
// still gets the gate first. Nothing releases the gate while the try runs,
// so a try that queued could only end on the gate's own timeout, with
// another error.
func TestWriteGateWithoutWaitNeverQueues(t *testing.T) {
	g := &writeGate{slot: make(chan struct{}, 1)}
	try := WithoutSQLiteWriterWait(context.Background())
	if err := g.acquire(try); err != nil {
		t.Fatalf("free gate: %v", err)
	}
	if err := g.acquire(try); !errors.Is(err, ErrWriteGateBusy) {
		t.Fatalf("held gate: %v, want ErrWriteGateBusy", err)
	}
	ctx, stats := WithQueryStats(context.Background())
	queued := make(chan error, 1)
	go func() { queued <- g.acquire(ctx) }()
	waitFor(t, "a writer queued at the gate", func() bool { return stats.WaitTimes().WriterGate > 0 })
	g.release()
	if err := <-queued; err != nil {
		t.Fatalf("queued writer: %v", err)
	}
	if err := g.acquire(try); !errors.Is(err, ErrWriteGateBusy) {
		t.Fatalf("after hand-over to the queued writer: %v, want ErrWriteGateBusy", err)
	}
	g.release()
}

// Foreground arrival overtakes a fill that
// queued first. The active writer still owns the gate until it releases.
func TestWriteGateForegroundOvertakesBackground(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	g := &writeGate{slot: make(chan struct{}, 1)}
	if err := g.acquire(WithSQLiteBackgroundWriter(ctx)); err != nil {
		t.Fatal(err)
	}
	held := true
	defer func() {
		if held {
			g.release()
		}
	}()

	acquired := make(chan string, 2)
	write := func(ctx context.Context, name string) {
		if err := g.acquire(ctx); err != nil {
			acquired <- err.Error()
			return
		}
		acquired <- name
		g.release()
	}
	go write(WithSQLiteBackgroundWriter(ctx), "background")
	waitFor(t, "background writer queued", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.background.Len() == 1
	})
	go write(ctx, "foreground")
	waitFor(t, "foreground writer queued", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.foreground.Len() == 1
	})
	select {
	case name := <-acquired:
		t.Fatalf("%q acquired before the active writer released", name)
	default:
	}

	g.release()
	held = false
	for _, want := range []string{"foreground", "background"} {
		select {
		case got := <-acquired:
			if got != want {
				t.Fatalf("acquired %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("%q did not get a turn", want)
		}
	}
}

// A foreground waiter that arrives mid-round cannot extend the round.
func TestWriteGateCapsForegroundRound(t *testing.T) {
	g := &writeGate{slot: make(chan struct{}, 1)}
	g.slot <- struct{}{}
	first := writerWaiter{ready: make(chan struct{}), sequence: 1}
	second := writerWaiter{ready: make(chan struct{}), sequence: 2}
	background := writerWaiter{ready: make(chan struct{})}
	late := writerWaiter{ready: make(chan struct{}), sequence: 3}
	g.foreground.PushBack(first)
	g.foreground.PushBack(second)
	g.background.PushBack(background)
	handoff := func(want writerWaiter) {
		t.Helper()
		g.handoffLocked()
		select {
		case <-want.ready:
		default:
			t.Fatal("expected waiter to receive the writer slot")
		}
	}
	handoff(first)
	g.foreground.PushBack(late)
	handoff(second)
	handoff(background)
	handoff(late)
	g.handoffLocked()
	if len(g.slot) != 0 {
		t.Fatal("writer slot retained after the queues drained")
	}
}
