package usenet

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// TestHedgeHighLatencyConcurrentStreamsDoesNotLowerLimit reproduces WI-5004:
// 12 concurrent playback streams against an 80-connection server at 1.2s
// latency must not let hedges over-dial into 502s and lower the learned
// connection limit below 80.
func TestHedgeHighLatencyConcurrentStreamsDoesNotLowerLimit(t *testing.T) {
	const (
		maxConns   = 80
		numStreams = 12
		waves      = 10
		batchSize  = 6
		latency    = 1200 * time.Millisecond
	)
	s := nntptest.Start(t, nntptest.Options{
		MaxConns: maxConns,
		Latency:  latency,
	})
	payload := randData(5004, 16_384)
	for streamIdx := range numStreams {
		for wave := range waves {
			for seg := range batchSize {
				id := fmt.Sprintf("s%02d-w%02d-p%02d@wi5004", streamIdx, wave, seg)
				addSeg(t, s, id, payload)
			}
		}
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", maxConns)}, Options{
		MinIdle:           -1,
		KeepAlive:         -1,
		BodyPipelineDepth: 1,
		CommandTimeout:    15 * time.Second,
		DialTimeout:       5 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var errCount atomic.Int64
	for streamIdx := range numStreams {
		wg.Add(1)
		go func(streamIdx int) {
			defer wg.Done()
			sctx := core.WithStreamKey(ctx, streamIdx)
			for wave := range waves {
				var waveWG sync.WaitGroup
				for seg := range batchSize {
					waveWG.Add(1)
					go func(seg int) {
						defer waveWG.Done()
						id := fmt.Sprintf("s%02d-w%02d-p%02d@wi5004", streamIdx, wave, seg)
						if _, err := f.Body(sctx, id, nil, core.PriorityLive); err != nil {
							errCount.Add(1)
							t.Errorf("stream %d wave %d seg %d: %v", streamIdx, wave, seg, err)
						}
					}(seg)
				}
				waveWG.Wait()
			}
		}(streamIdx)
	}
	wg.Wait()

	if errCount.Load() > 0 {
		t.Fatalf("%d fetches failed", errCount.Load())
	}
	st := statsFor(f, "primary")
	sst := s.Stats()
	t.Logf("stats: maxConns=%d limitLearned=%v limitRefusals=%d teardownRefusals=%d dials=%d hedges=%d wins=%d losses=%d serverRejected502=%d serverAccepted=%d",
		st.MaxConnections, st.LimitLearned, st.LimitRefusals, st.TeardownRefusals,
		st.Dials, st.Hedges, st.HedgeWins, st.HedgeLosses, sst.Rejected, sst.Accepted)

	if st.LimitLearned || st.MaxConnections != maxConns {
		t.Fatalf("learned limit dropped below configured %d: maxConnections=%d limitLearned=%v limitRefusals=%d",
			maxConns, st.MaxConnections, st.LimitLearned, st.LimitRefusals)
	}
	if st.LimitRefusals != 0 {
		t.Fatalf("unexpected limit refusals = %d, want 0", st.LimitRefusals)
	}
	if st.HedgeLosses > 4 {
		t.Fatalf("excessive losing hedges = %d (hedges=%d wins=%d dials=%d rejected502=%d)",
			st.HedgeLosses, st.Hedges, st.HedgeWins, st.Dials, sst.Rejected)
	}
	if st.Dials > int64(maxConns)+5 {
		t.Fatalf("connection churn: dials = %d, want <= %d", st.Dials, maxConns+5)
	}
}

// TestHedgeDialRefusalDoesNotLowerLearnedLimit verifies that a 502 refusal on
// a speculative hedge dial never lowers the pool's learned connection limit or
// trips the provider circuit breaker.
func TestHedgeDialRefusalDoesNotLowerLearnedLimit(t *testing.T) {
	want := randData(5005, 64_000)
	// Server only allows 1 connection; the stalled primary holds that 1 slot,
	// so the speculative hedge dial is guaranteed to receive 502.
	s := nntptest.Start(t, nntptest.Options{MaxConns: 1})
	addSeg(t, s, "a@x", want)
	var bodies atomic.Int32
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && bodies.Add(1) == 1 {
			return nntptest.Fault{BodyDelay: 250 * time.Millisecond}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		IdleReadTimeout: 10 * time.Second,
		limits:          limitTiming{widen: time.Hour, refusalPause: 10 * time.Millisecond},
	})
	fastHedge(f, 40*time.Millisecond)

	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || len(got) != len(want) {
		t.Fatalf("Body: len=%d err=%v", len(got), err)
	}
	st := statsFor(f, "p")
	if st.Hedges == 0 {
		t.Fatalf("expected at least one hedge attempt to exercise 502 path: %+v", st)
	}
	if s.Stats().Rejected == 0 {
		t.Fatalf("expected server to reject the hedge dial with 502: %+v", s.Stats())
	}
	if st.LimitLearned || st.MaxConnections != 4 || st.LimitRefusals != 0 || st.State != StateOK {
		t.Fatalf("hedge 502 lowered learned limit or tripped breaker: %+v", st)
	}
}

// TestHedgeDoesNotDialPastClosingLimit verifies that hedges do not dial a fresh
// connection when live connections plus sockets still in server teardown grace
// already reach the pool's effective connection limit.
func TestHedgeDoesNotDialPastClosingLimit(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 2})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		limits: limitTiming{teardownGrace: time.Hour},
	})
	p := poolFor(t, f, "p")
	p.mu.Lock()
	p.live = 1
	p.noteCloseLocked(1) // 1 live + 1 closing == 2 effective limit, 0 idle
	p.mu.Unlock()
	if p.reserveHedge(defaultHedgePolicy.minSamples, false) {
		p.mu.Lock()
		p.limit.hedgeReserved--
		p.limit.activeHedges--
		p.mu.Unlock()
		p.sem.Release(core.PriorityLive)
		p.bodyWG.Done()
		t.Fatal("reserveHedge admitted a dial past live + closing >= effective")
	}
}

// TestEstablishedDialsRaisePrematureUnknownCap verifies that if a mid-burst
// unstated refusal sets cap below the number of connections that subsequently
// complete their handshake, the pool keeps the proven capacity instead of
// closing working connections down to the premature cap.
func TestEstablishedDialsRaisePrematureUnknownCap(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{
		limits: limitTiming{widen: time.Hour},
	})
	p := poolFor(t, f, "p")
	// Simulate 2 established connections and 3 handshakes in flight when a 6th
	// dial hits an unstated 502.
	p.mu.Lock()
	p.live = 5
	p.limit.dialing = 3
	p.mu.Unlock()
	if !refuseAt(p, refusal("too many connections"), 2) {
		t.Fatal("refusal not handled")
	}
	if got := statsFor(f, "p").MaxConnections; got != 2 {
		t.Fatalf("initial cap = %d, want 2", got)
	}
	// The 3 in-flight handshakes finish successfully: 5 connections are now
	// established simultaneously on the server.
	p.mu.Lock()
	p.limit.dialing = 1
	p.mu.Unlock()
	p.dialSucceeded(ticketNow(p))
	if got := statsFor(f, "p").MaxConnections; got != 5 {
		t.Fatalf("after 5 established connections, MaxConnections = %d, want 5", got)
	}
}

func TestClosingSocketsStayCountedDuringHeldQuit(t *testing.T) {
	quitEntered := make(chan struct{}, 2)
	releaseQuit := make(chan struct{})
	s := nntptest.Start(t, nntptest.Options{MaxConns: 2})
	release := sync.OnceFunc(func() { close(releaseQuit) })
	t.Cleanup(release)
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "QUIT" {
			select {
			case quitEntered <- struct{}{}:
			default:
			}
			<-releaseQuit
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		MinIdle: -1, KeepAlive: -1,
		limits: limitTiming{teardownGrace: 50 * time.Millisecond},
	})
	if err := f.Warm(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	p := poolFor(t, f, "p")

	// Shrink share to 1 to trigger an async QUIT, then immediately restore
	// share to 2 while the server is still holding QUIT open.
	p.setShare(1)
	select {
	case <-quitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("QUIT was not sent")
	}
	p.setShare(2)

	// While QUIT is still open, the closing socket must remain counted so
	// dialNew waits through the close window instead of over-dialing into a 502.
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer waitCancel()
	if _, err := p.dialNew(waitCtx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dialNew during held QUIT = %v, want context.DeadlineExceeded", err)
	}
	if got := statsFor(f, "p").LimitRefusals; got != 0 {
		t.Fatalf("LimitRefusals during held QUIT = %d, want 0", got)
	}

	// Start a normal caller that waits for QUIT to finish, then release QUIT:
	// it must wake immediately and succeed with zero server rejections.
	dialRes := make(chan error, 1)
	go func() {
		c, err := p.dialNew(context.Background(), 0)
		if err == nil {
			p.discard(c)
		}
		dialRes <- err
	}()
	time.Sleep(15 * time.Millisecond)
	release()
	select {
	case err := <-dialRes:
		if err != nil {
			t.Fatalf("dialNew waiting through QUIT close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dialNew did not wake after QUIT completed")
	}
	if got := statsFor(f, "p").LimitRefusals; got != 0 {
		t.Fatalf("LimitRefusals after teardown = %d, want 0", got)
	}
	if got := s.Stats().Rejected; got != 0 {
		t.Fatalf("server rejected %d dials during teardown, want 0", got)
	}
}

func TestIsTemporaryHedgeCapacityRefusalClassification(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		established int
		want        bool
	}{
		{
			name:        "explicit ErrConnectionLimit without stated cap",
			err:         ErrConnectionLimit,
			established: 4,
			want:        true,
		},
		{
			name:        "unstated 502 too many connections with established pool",
			err:         refusal("too many connections"),
			established: 4,
			want:        true,
		},
		{
			name:        "general 502 service outage keeps normal handling",
			err:         refusal("server undergoing maintenance"),
			established: 4,
			want:        false,
		},
		{
			name:        "400 maintenance reply mentioning connections is an outage",
			err:         &ProtocolError{Cmd: "greeting", Code: 400, Msg: "connections disabled for scheduled maintenance"},
			established: 4,
			want:        false,
		},
		{
			name:        "502 maintenance reply mentioning connections is an outage",
			err:         refusal("connections disabled for scheduled maintenance"),
			established: 4,
			want:        false,
		},
		{
			name:        "cold 502 with zero established sockets is an outage",
			err:         refusal("too many connections"),
			established: 0,
			want:        false,
		},
		{
			name:        "simultaneous IP lock keeps normal handling",
			err:         refusal("already connected from another ip address"),
			established: 4,
			want:        false,
		},
		{
			name:        "stated connection limit keeps normal learning",
			err:         refusal("connection limit (50) reached"),
			established: 4,
			want:        false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTemporaryHedgeCapacityRefusal(tc.err, tc.established); got != tc.want {
				t.Fatalf("isTemporaryHedgeCapacityRefusal(%v, %d) = %v, want %v", tc.err, tc.established, got, tc.want)
			}
		})
	}
}

// With a two-connection cap and one QUIT held open, a live request must reuse
// the other socket as soon as it returns to the idle pool instead of waiting
// for the close to finish.
func TestCheckoutReusesIdleSocketWhileCloseHeld(t *testing.T) {
	quitEntered := make(chan struct{}, 2)
	releaseQuit := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseQuit) })

	s := nntptest.Start(t, nntptest.Options{MaxConns: 2})
	// Registered after Start so it runs first (LIFO) and unblocks any held
	// QUIT before the server waits for its handlers on close.
	t.Cleanup(release)
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "QUIT" {
			select {
			case quitEntered <- struct{}{}:
			default:
			}
			<-releaseQuit
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		MinIdle: -1, KeepAlive: -1,
		limits: limitTiming{teardownGrace: 50 * time.Millisecond},
	})
	if err := f.Warm(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	p := poolFor(t, f, "p")

	// Hold one socket in use, close the other (QUIT held open).
	held, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	p.setShare(1)
	select {
	case <-quitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("QUIT was not sent")
	}
	p.setShare(2)

	// A live request waits behind the pending close; returning the held
	// socket must wake it well before QUIT completes.
	res := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c, err := p.get(ctx, core.PriorityLive)
		if err == nil {
			_, err = c.Date(ctx)
			p.put(c, core.PriorityLive)
		}
		res <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		waiting := p.limit.closeWake != nil
		p.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("checkout did not wait for the held QUIT")
		}
		time.Sleep(time.Millisecond)
	}
	p.put(held, core.PriorityLive)
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("get while QUIT held = %v, want success via idle socket", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("request did not reuse the idle socket while QUIT was held")
	}
	if got := statsFor(f, "p").LimitRefusals; got != 0 {
		t.Fatalf("LimitRefusals = %d, want 0", got)
	}
}

func TestHedgeDialOutageDoesNotLearnConnectionLimit(t *testing.T) {
	for _, tc := range []struct {
		code int
		text string
	}{
		{400, "connections disabled for scheduled maintenance"},
		{502, "connections disabled for scheduled maintenance"},
		{502, "server temporarily offline"},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.code, tc.text), func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{MaxConns: 1, RefuseCode: tc.code, RefuseText: tc.text})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{MinIdle: -1, KeepAlive: -1})
			p := poolFor(t, f, "p")
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			held, err := p.get(ctx, core.PriorityLive)
			if err != nil {
				t.Fatal(err)
			}
			defer p.put(held, core.PriorityLive)
			if !p.reserveHedge(defaultHedgePolicy.minSamples, false) {
				t.Fatal("hedge was not admitted")
			}
			defer p.bodyWG.Done()
			_, _, err = p.hedgeBody(ctx, "unused@x", nil)
			var reply *ProtocolError
			if !errors.As(err, &reply) || reply.Code != tc.code || errors.Is(err, errAtLimit) {
				t.Fatalf("hedge dial = %v, want outage reply %d", err, tc.code)
			}
			if st := statsFor(f, "p"); st.LimitRefusals != 0 || st.LimitLearned || st.MaxConnections != 4 {
				t.Fatalf("outage altered the learned limit: %+v", st)
			}
		})
	}
}
