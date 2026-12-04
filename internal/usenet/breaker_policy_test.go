package usenet

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestBreakerInitialCooldownIsOneSecond(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := newBreaker(DefaultBackoffMin, DefaultBackoffMax, DefaultFailThreshold, func() time.Time { return now })
	if d := b.connFailure(errors.New("dial")); d != 0 {
		t.Fatalf("first failure opened the breaker for %v", d)
	}
	if d := b.connFailure(errors.New("dial")); d != time.Second {
		t.Fatalf("initial cooldown %v, want 1s", d)
	}
}

func TestSTATDoesNotResetBreaker(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	if err := f.Warm(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	p := f.pools[0]
	p.brk.commandFailure(errors.New("502"))
	p.brk.commandFailure(errors.New("502"))
	if st := statsFor(f, "p"); st.State != StateBackoff || p.brk.cause != tripCommand {
		t.Fatalf("state %q cause %d", st.State, p.brk.cause)
	}
	// The command window is still open: STAT must not run, and must not clear it.
	if _, err := f.Stat(context.Background(), "a@x"); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("STAT during command backoff: %v", err)
	}
	if st := statsFor(f, "p"); st.State != StateBackoff {
		t.Fatalf("STAT cleared command backoff: %+v", st)
	}
	time.Sleep(40 * time.Millisecond)
	ok, err := f.Stat(context.Background(), "a@x")
	if err != nil || !ok {
		t.Fatalf("STAT after the window: ok=%v err=%v", ok, err)
	}
	// One more command failure must reopen immediately. A cleared ladder
	// would still be under the threshold.
	if d := p.brk.commandFailure(errors.New("502")); d == 0 {
		t.Fatal("STAT success cleared the command ladder")
	}
	if st := statsFor(f, "p"); st.State != StateBackoff {
		t.Fatalf("state %q after the ladder stepped", st.State)
	}
}

func TestIdleSocketUsableDuringConnectBackoff(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		BackoffMin: time.Hour, FailThreshold: 2, MinIdle: -1,
	})
	if err := f.Warm(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	p := f.pools[0]
	p.brk.connFailure(errors.New("connect failed"))
	p.brk.connFailure(errors.New("connect failed"))
	before := statsFor(f, "p")
	if before.State != StateBackoff || before.IdleConnections == 0 {
		t.Fatalf("setup %+v", before)
	}
	ok, err := f.Stat(context.Background(), "a@x")
	if err != nil || !ok {
		t.Fatalf("idle STAT: ok=%v err=%v", ok, err)
	}
	after := statsFor(f, "p")
	if after.Dials != before.Dials {
		t.Fatalf("connect backoff dialed: before %+v after %+v", before, after)
	}
	if after.State != StateOK {
		t.Fatalf("successful STAT should clear the connect ladder: %+v", after)
	}
}

func TestCommandBackoffSkipsIdleSockets(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{Code: 502, Text: "unavailable"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		BackoffMin: time.Hour, FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	if err := f.Warm(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err == nil {
		t.Fatal("first 502 succeeded")
	}
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err == nil {
		t.Fatal("second 502 succeeded")
	}
	st := statsFor(f, "p")
	if st.State != StateBackoff || st.IdleConnections == 0 || f.pools[0].brk.cause != tripCommand {
		t.Fatalf("setup %+v cause %d", st, f.pools[0].brk.cause)
	}
	stats := s.Stats().Commands["STAT"]
	if _, err := f.Stat(context.Background(), "a@x"); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("idle socket used during command backoff: %v", err)
	}
	if got := s.Stats().Commands["STAT"]; got != stats || statsFor(f, "p").Dials != st.Dials {
		t.Fatalf("provider contacted during command backoff: STAT %d->%d dials %+v", stats, got, statsFor(f, "p"))
	}
}

func TestProbeSTATReopensConcurrentDials(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	for _, id := range []string{"a@x", "b@x", "c@x", "d@x"} {
		addSeg(t, s, id, []byte(id))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	p.brk.connFailure(errors.New("dial"))
	p.brk.connFailure(errors.New("dial"))
	time.Sleep(40 * time.Millisecond)
	if ok, err := f.Stat(context.Background(), "a@x"); err != nil || !ok {
		t.Fatalf("probe STAT: ok=%v err=%v", ok, err)
	}
	p.discardIdle()
	var wg sync.WaitGroup
	errCh := make(chan error, 3)
	for _, id := range []string{"b@x", "c@x", "d@x"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := f.Stat(context.Background(), id)
			if err != nil || !ok {
				errCh <- errors.New(id)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if st := statsFor(f, "p"); st.State != StateOK {
		t.Fatalf("dials still serialized: %+v", st)
	}
}

func TestStaleReuseDoesNotTripBreaker(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	addSeg(t, s, "b@x", []byte("beta"))
	// Retries -1 is zero extra attempts. The stale socket must still be
	// retried once, and that retry must not be what keeps the breaker closed.
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		FailThreshold: 2, Retries: -1, MinIdle: -1, BackoffMin: time.Hour,
	})
	if err := f.Warm(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	s.DropConnections()
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, id := range []string{"a@x", "b@x"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := f.Body(context.Background(), id, nil, core.PriorityLive)
			if err != nil {
				errCh <- err
				return
			}
			want := "alpha"
			if id == "b@x" {
				want = "beta"
			}
			if string(got) != want {
				errCh <- errors.New(id + " = " + string(got))
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if st := statsFor(f, "p"); st.State != StateOK {
		t.Fatalf("stale reused sockets tripped the breaker: %+v", st)
	}
}

func TestBackgroundStatUsesPrefetch(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	addSeg(t, s, "b@x", []byte("beta"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	p := f.pools[0]
	held, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	bg := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	statDone := make(chan error, 1)
	go func() {
		_, err := p.stat(bg, "a@x")
		statDone <- err
	}()
	waitQueued(t, p.sem, core.PriorityPrefetch, 1)
	if n := p.sem.stats().Waiting[core.PriorityLive]; n != 0 {
		t.Fatalf("background STAT queued on the live lane: %d", n)
	}
	manyDone := make(chan error, 1)
	go func() {
		_, err := p.statMany(bg, []string{"a@x", "b@x"})
		manyDone <- err
	}()
	waitQueued(t, p.sem, core.PriorityPrefetch, 2)
	liveDone := make(chan error, 1)
	go func() {
		_, err := p.stat(context.Background(), "a@x")
		liveDone <- err
	}()
	waitQueued(t, p.sem, core.PriorityLive, 1)
	p.put(held, core.PriorityLive)
	for _, ch := range []chan error{liveDone, statDone, manyDone} {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSingleTransientDialTimeoutDoesNotTripBackoff(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: time.Second, FailThreshold: 2, MinIdle: -1,
	})
	if err := f.Warm(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	p := f.pools[0]
	// A single transient dial timeout while the pool has healthy connections
	// must not flip the provider state to backoff (Needs attention).
	if d := p.brk.connFailure(context.DeadlineExceeded); d != 0 {
		t.Fatalf("single transient timeout opened breaker for %v", d)
	}
	if st := statsFor(f, "p"); st.State != StateOK {
		t.Fatalf("state after single transient timeout = %q, want %q", st.State, StateOK)
	}
	// Consecutive failures reaching FailThreshold do open backoff.
	if d := p.brk.connFailure(context.DeadlineExceeded); d == 0 {
		t.Fatal("second consecutive timeout did not open breaker")
	}
	if st := statsFor(f, "p"); st.State != StateBackoff {
		t.Fatalf("state after consecutive timeouts = %q, want %q", st.State, StateBackoff)
	}
}

func TestRecoveryProbeHeldUntilFirstCommandSucceeds(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	statEntered := make(chan struct{}, 1)
	releaseStat := make(chan struct{})
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" {
			select {
			case statEntered <- struct{}{}:
			default:
			}
			<-releaseStat
			return nntptest.Fault{Code: 502, Text: "unavailable"}
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	p.brk.connFailure(errors.New("dial 1"))
	p.brk.connFailure(errors.New("dial 2"))
	time.Sleep(30 * time.Millisecond)

	// Start the single recovery probe: greeting/login succeeds, then STAT stalls.
	probeDone := make(chan error, 1)
	go func() {
		_, err := f.Stat(context.Background(), "a@x")
		probeDone <- err
	}()

	select {
	case <-statEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe never reached STAT")
	}

	// While the probe's first command is still in flight (after greeting/login),
	// a second caller must NOT be allowed to dial another connection.
	if _, err := f.Stat(context.Background(), "a@x"); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("concurrent caller during recovery probe got %v, want ErrProviderBackoff", err)
	}

	close(releaseStat)
	if err := <-probeDone; err == nil {
		t.Fatal("expected first STAT command to fail with 502")
	}
	if st := statsFor(f, "p"); st.State != StateBackoff {
		t.Fatalf("state after failed probe command = %q, want %q", st.State, StateBackoff)
	}
}

func TestWarmRecoveryProbeHeldUntilFirstCommandSucceeds(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	dateEntered := make(chan struct{}, 1)
	releaseDate := make(chan struct{})
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "DATE" {
			select {
			case dateEntered <- struct{}{}:
			default:
			}
			<-releaseDate
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	p.brk.connFailure(errors.New("dial 1"))
	p.brk.connFailure(errors.New("dial 2"))
	p.minIdle.Store(2) // enabled only now so no startup warm leaves idle sockets
	time.Sleep(30 * time.Millisecond)

	// Trigger background warm recovery; greeting/login succeeds, then DATE stalls.
	p.maintainFloor()
	select {
	case <-dateEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("warm recovery probe never reached DATE")
	}

	// While warmLoop's recovery command is still in flight, a caller must NOT
	// be allowed to dial another connection.
	if _, err := f.Stat(context.Background(), "a@x"); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("concurrent caller during warm recovery probe got %v, want ErrProviderBackoff", err)
	}

	close(releaseDate)
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		active := p.warmActive
		p.mu.Unlock()
		if !active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("warmLoop did not finish after DATE failure")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := statsFor(f, "p"); st.State != StateBackoff {
		t.Fatalf("state after failed warm recovery command = %q, want %q", st.State, StateBackoff)
	}
}

func waitWarmIdle(t *testing.T, p *pool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		active := p.warmActive
		p.mu.Unlock()
		if !active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("warmLoop did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func probeReserved(p *pool) bool {
	p.brk.mu.Lock()
	defer p.brk.mu.Unlock()
	return p.brk.networkProbe != 0
}

func openConnectBackoff(p *pool) {
	p.brk.connFailure(errors.New("dial 1"))
	p.brk.connFailure(errors.New("dial 2"))
}

func TestFailedWarmProbeReleasesReservation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(s *nntptest.Server, p *pool)
	}{
		{"failed first DATE", func(s *nntptest.Server, p *pool) {
			s.SetFault(func(cmd, _ string) nntptest.Fault {
				if cmd == "DATE" {
					return nntptest.Fault{Drop: true}
				}
				return nntptest.Fault{}
			})
		}},
		{"dial failure", func(s *nntptest.Server, p *pool) {
			p.o.DialContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("connection refused")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			addSeg(t, s, "a@x", []byte("alpha"))
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
				BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
				FailThreshold: 2, MinIdle: -1, Retries: -1,
			})
			p := f.pools[0]
			openConnectBackoff(p)
			p.minIdle.Store(2)
			time.Sleep(30 * time.Millisecond)
			tc.setup(s, p)
			p.maintainFloor()
			waitWarmIdle(t, p)
			if probeReserved(p) {
				t.Fatal("failed warm probe left networkProbe reserved")
			}

			// Heal the provider: after the cooldown the next probe must run and succeed.
			p.o.DialContext = nil
			s.SetFault(nil)
			time.Sleep(80 * time.Millisecond)
			if _, err := f.Stat(context.Background(), "a@x"); err != nil {
				t.Fatalf("next probe after failed warm probe: %v", err)
			}
			if st := statsFor(f, "p"); st.State == StateBackoff {
				t.Fatalf("state = %q after successful recovery", st.State)
			}
		})
	}
}

func TestWarmProbeToleratesProviderRejectingDate(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "DATE" {
			return nntptest.Fault{Code: 500, Text: "what?"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	openConnectBackoff(p)
	p.minIdle.Store(2)
	time.Sleep(30 * time.Millisecond)
	p.maintainFloor()
	waitWarmIdle(t, p)
	if probeReserved(p) {
		t.Fatal("probe still reserved")
	}
	if st := statsFor(f, "p"); st.State == StateBackoff {
		t.Fatalf("state = %q; a DATE rejection must not fail recovery", st.State)
	}
	p.mu.Lock()
	live := p.live
	p.mu.Unlock()
	if live < 2 {
		t.Fatalf("live = %d, want warm floor reached", live)
	}
}

func TestExplicitWarmHoldsRecoveryProbeUntilFirstCommand(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	dateEntered := make(chan struct{}, 1)
	releaseDate := make(chan struct{})
	var failDate atomic.Bool
	failDate.Store(true)
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "DATE" && failDate.Load() {
			select {
			case dateEntered <- struct{}{}:
			default:
			}
			<-releaseDate
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	openConnectBackoff(p)
	p.minIdle.Store(2)
	time.Sleep(30 * time.Millisecond)

	warmErr := make(chan error, 1)
	go func() { warmErr <- f.Warm(context.Background(), 2) }()
	select {
	case <-dateEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("explicit warm never reached its first command")
	}
	// The warmed socket is logged in but has run no command: no second probe.
	if _, err := f.Stat(context.Background(), "a@x"); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("concurrent caller during explicit warm probe got %v, want ErrProviderBackoff", err)
	}
	close(releaseDate)
	if err := <-warmErr; err == nil {
		t.Fatal("Warm succeeded although its first command failed")
	}
	if probeReserved(p) {
		t.Fatal("failed explicit warm left the probe reserved")
	}

	// Next probe, after the cooldown, succeeds.
	failDate.Store(false)
	time.Sleep(80 * time.Millisecond)
	if err := f.Warm(context.Background(), 1); err != nil {
		t.Fatalf("Warm after recovery: %v", err)
	}
	if st := statsFor(f, "p"); st.State == StateBackoff {
		t.Fatalf("state = %q after successful warm", st.State)
	}
}

func TestBreakerProbeOwnership(t *testing.T) {
	now := time.Unix(1, 0)
	b := newBreaker(time.Second, time.Minute, 1, func() time.Time { return now })
	b.connFailure(io.EOF)
	now = now.Add(time.Second)
	old, err := b.admit()
	if old == 0 || err != nil {
		t.Fatalf("first probe %v %v", old, err)
	}
	b.connectOK(0) // the first probe proved the path and cleared its reservation
	b.connFailure(io.EOF)
	now = now.Add(time.Minute)
	cur, err := b.admit()
	if cur == 0 || cur == old || err != nil {
		t.Fatalf("second probe %v (first %v) %v", cur, old, err)
	}
	b.releaseProbe(old) // the older socket finishing late must not free the newer probe
	if _, err := b.admit(); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("stale release admitted a second probe: %v", err)
	}
	b.releaseProbe(cur)
	if id, err := b.admit(); id == 0 || err != nil {
		t.Fatalf("owner release did not free the probe: %v %v", id, err)
	}
}

func TestBreakerFailedProbeRecordsCooldownBeforeRelease(t *testing.T) {
	now := time.Unix(1, 0)
	b := newBreaker(time.Second, time.Minute, 1, func() time.Time { return now })
	b.connFailure(io.EOF)
	now = now.Add(time.Second)
	id, err := b.admit()
	if id == 0 || err != nil {
		t.Fatal(id, err)
	}
	b.connFailureProbe(id, errors.New("DATE failed"))
	// Released and cooling down in the same step: the very next admission is
	// refused for the new cooldown rather than granting a second probe.
	b.mu.Lock()
	reserved, until := b.networkProbe, b.connectUntil
	b.mu.Unlock()
	if reserved != 0 {
		t.Fatal("failed probe left its reservation")
	}
	if !until.After(now) {
		t.Fatalf("cooldown not recorded: until=%v now=%v", until, now)
	}
	if id, err := b.admit(); id != 0 || !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("dial admitted right after failed probe: %v %v", id, err)
	}
	now = until
	if id, err := b.admit(); id == 0 || err != nil {
		t.Fatalf("no probe after cooldown: %v %v", id, err)
	}
}

// An older warm socket that finishes after its probe was cleared must not
// release a newer probe's reservation.
func TestOlderSocketPutDoesNotReleaseNewerProbe(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	openConnectBackoff(p)
	time.Sleep(30 * time.Millisecond)
	c1, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	if c1.recoveryProbe == 0 {
		t.Fatal("expected a probe socket")
	}
	p.brk.connectOK(0) // probe 1 succeeded; its socket still carries the token
	openConnectBackoff(p)
	time.Sleep(30 * time.Millisecond)
	id2, err := p.brk.admit()
	if id2 == 0 || err != nil {
		t.Fatalf("second probe %v %v", id2, err)
	}
	p.put(c1, core.PriorityLive)
	if !probeReserved(p) {
		t.Fatal("older socket's put released the newer probe")
	}
}

func TestFailedWarmProbeCooldownRecordedBeforeNextAdmission(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "DATE" {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: time.Hour, BackoffMax: time.Hour,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	})
	p := f.pools[0]
	// Expire the window by hand so the long backoff proves the new cooldown
	// comes from the failed probe itself.
	openConnectBackoff(p)
	p.brk.mu.Lock()
	p.brk.connectUntil = time.Now().Add(-time.Second)
	p.brk.mu.Unlock()
	p.minIdle.Store(2)
	p.maintainFloor()
	waitWarmIdle(t, p)
	if probeReserved(p) {
		t.Fatal("failed probe left its reservation")
	}
	if id, err := p.brk.admit(); id != 0 || !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("a dial was admitted after the failed probe released: %v %v", id, err)
	}
}

func TestProbeDateServiceAndAuthRepliesFailProbe(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"502 service unavailable", 502},
		{"503 service unavailable", 503},
		{"480 auth required", 480},
		{"481 auth failed", 481},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			s.SetFault(func(cmd, _ string) nntptest.Fault {
				if cmd == "DATE" {
					return nntptest.Fault{Code: tc.code, Text: "nope"}
				}
				return nntptest.Fault{}
			})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
				BackoffMin: time.Hour, BackoffMax: time.Hour,
				FailThreshold: 2, MinIdle: -1, Retries: -1,
			})
			p := f.pools[0]
			openConnectBackoff(p)
			p.brk.mu.Lock()
			p.brk.connectUntil = time.Now().Add(-time.Second)
			p.brk.mu.Unlock()
			p.minIdle.Store(2)
			p.maintainFloor()
			waitWarmIdle(t, p)
			if st := statsFor(f, "p"); st.State != StateBackoff {
				t.Fatalf("state = %q, want backoff: DATE %d must fail the probe", st.State, tc.code)
			}
			p.mu.Lock()
			idle := len(p.idle)
			p.mu.Unlock()
			if idle != 0 {
				t.Fatalf("%d idle sockets stocked after a failed probe", idle)
			}
		})
	}
}
