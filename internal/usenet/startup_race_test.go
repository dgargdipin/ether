package usenet

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// raceFarm starts n servers, in route order, each answering after latency.
func raceFarm(t *testing.T, n int, latency time.Duration) ([]*nntptest.Server, []config.UsenetProvider) {
	t.Helper()
	var servers []*nntptest.Server
	var providers []config.UsenetProvider
	for i := range n {
		s := nntptest.Start(t, nntptest.Options{Latency: latency})
		p := s.Provider(string(rune('a'+i)), 2)
		p.Priority = i
		servers = append(servers, s)
		providers = append(providers, p)
	}
	return servers, providers
}

func startupCtx(ctx context.Context) context.Context { return core.WithStartupArticle(ctx) }

func onBody(fault nntptest.Fault) nntptest.FaultFunc {
	return func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			return fault
		}
		return nntptest.Fault{}
	}
}

func wantBody(t *testing.T, f *Fetcher, id, want string) time.Duration {
	t.Helper()
	start := time.Now()
	got, err := f.Body(startupCtx(context.Background()), id, nil, core.PriorityLive)
	if err != nil || string(got) != want {
		t.Fatalf("Body = %d bytes, %v", len(got), err)
	}
	return time.Since(start)
}

// Two of the nine are paid accounts, as on a real server. Every provider is
// asked once, nobody gets a STAT and absence is confirmed.
func TestStartupRaceMissingEverywhere(t *testing.T) {
	const id = "gone@x"
	for _, prio := range []core.Priority{core.PriorityLive, core.PriorityPrefetch} {
		servers, providers := raceFarm(t, 9, 200*time.Millisecond)
		providers[7].Backfill, providers[8].Backfill = true, true
		f := newFetcher(t, providers, Options{})
		ctx, ev := core.WithReleaseEvidence(startupCtx(context.Background()))
		start := time.Now()
		_, err := f.Body(ctx, id, nil, prio)
		took := time.Since(start)
		if !errors.Is(err, core.ErrArticleMissing) || !ev.HasConfirmedAbsence(id) {
			t.Fatalf("err = %v, confirmed %v", err, ev.HasConfirmedAbsence(id))
		}
		for i, s := range servers {
			if s.BodyRequests(id) != 1 || s.Stats().Commands["STAT"] != 0 {
				t.Fatalf("provider %d: BODY %d STAT %d, want 1 and 0", i, s.BodyRequests(id), s.Stats().Commands["STAT"])
			}
		}
		t.Logf("prio %v took %v", prio, took)
		if took > 3500*time.Millisecond {
			t.Fatalf("took %v", took)
		}
	}
}

// Without the marker, and for cache fill, the walk stops at the first
// provider that has the article: nobody after it is asked.
func TestStartupRaceNeedsMarker(t *testing.T) {
	const id = "late@x"
	for name, ctx := range map[string]context.Context{
		"unmarked":   context.Background(),
		"cache fill": core.WithUsenetCacheFill(startupCtx(context.Background())),
	} {
		servers, providers := raceFarm(t, 5, 0)
		addSeg(t, servers[1], id, []byte("payload"))
		f := newFetcher(t, providers, Options{})
		if _, err := f.Body(ctx, id, nil, core.PriorityPrefetch); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i, s := range servers[2:] {
			if s.BodyRequests(id) != 0 {
				t.Fatalf("%s: provider %d was asked", name, i+2)
			}
		}
	}
}

func TestStartupRaceUnattendedOpenUsesOrdinaryRouting(t *testing.T) {
	const id = "cache-open@x"
	servers, providers := raceFarm(t, 4, 0)
	addSeg(t, servers[1], id, []byte("payload"))
	servers[1].SetFault(onBody(nntptest.Fault{Delay: 200 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	// An unattended role can also be applied after a shared caller has
	// already marked its context as an opening read.
	ctx := core.WithUnattendedSearch(core.WithUnattendedMedia(startupCtx(t.Context())))
	data, err := f.Body(ctx, id, nil, core.PriorityLive)
	if err != nil || string(data) != "payload" {
		t.Fatalf("Body = %q, %v", data, err)
	}
	for i, server := range servers {
		want := 0
		if i < 2 {
			want = 1
		}
		if got := server.BodyRequests(id); got != want {
			t.Errorf("provider %d received %d BODY requests, want %d", i, got, want)
		}
	}
}

func TestStartupRaceLaterProviderHasIt(t *testing.T) {
	const id = "late@x"
	servers, providers := raceFarm(t, 8, 200*time.Millisecond)
	addSeg(t, servers[5], id, []byte("payload"))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, "payload")
	if servers[5].BodyRequests(id) != 1 {
		t.Fatalf("BODY requests = %d, want 1", servers[5].BodyRequests(id))
	}
}

// A paid account is not asked while an unmetered one can serve the article,
// and is asked when none can.
func TestStartupRacePaidAccountsGoLast(t *testing.T) {
	const id = "both@x"
	servers, providers := raceFarm(t, 5, 0)
	providers[1].Backfill, providers[2].Metered = true, true
	providers[2].Backfill = true // order both accounts in the block tier
	providers[1].Priority, providers[2].Priority = 8, 9
	addSeg(t, servers[1], id, []byte("payload"))
	addSeg(t, servers[4], id, []byte("payload"))
	servers[4].SetFault(onBody(nntptest.Fault{Delay: 300 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, "payload")
	if servers[1].BodyRequests(id) != 0 || servers[2].BodyRequests(id) != 0 {
		t.Fatal("a paid account was asked although an unmetered one had it")
	}

	const only = "only@x"
	addSeg(t, servers[1], only, []byte("paid"))
	addSeg(t, servers[2], only, []byte("metered"))
	servers[1].SetFault(onBody(nntptest.Fault{Delay: 1500 * time.Millisecond}))
	wantBody(t, f, only, "paid")
	if first, second := servers[1].BodyRequests(only), servers[2].BodyRequests(only); first != 1 || second != 0 {
		t.Fatalf("paid BODY counts = %d and %d, want 1 and 0", first, second)
	}
}

// Paid accounts must see every unmetered refusal, then each preceding
// paid refusal, before they can start a BODY.
func TestStartupRacePaidAccountsAreSequential(t *testing.T) {
	const id = "paid@x"
	servers, providers := raceFarm(t, 6, 0)
	providers[3].Metered = true
	providers[3].Priority = -1 // a metered account would normally rank first
	providers[4].Backfill, providers[5].Backfill = true, true
	servers[1].SetFault(onBody(nntptest.Fault{Delay: 1200 * time.Millisecond}))
	addSeg(t, servers[5], id, []byte("paid"))
	f := newFetcher(t, providers, Options{})
	keys := make(map[string]string)
	for _, p := range f.order() {
		keys[p.cfg.ID] = p.key
	}
	for i := 3; i < len(servers); i++ {
		servers[i].SetFault(func(cmd, _ string) nntptest.Fault {
			if cmd == "BODY" {
				known := f.misses.get("<" + id + ">")
				for j := 0; j < i; j++ {
					if !slices.Contains(known, keys[providers[j].ID]) {
						t.Errorf("paid provider %d started before provider %d finished", i, j)
					}
				}
				return nntptest.Fault{Delay: 100 * time.Millisecond}
			}
			return nntptest.Fault{}
		})
	}
	wantBody(t, f, id, "paid")
	for i, s := range servers {
		if n := s.BodyRequests(id); n != 1 {
			t.Fatalf("provider %d received %d BODY commands, want 1", i, n)
		}
	}
}

func TestStartupStallHedgeFinishesBeforePaidFallback(t *testing.T) {
	const id = "slow-head@x"
	servers, providers := raceFarm(t, 3, 0)
	providers[2].Backfill = true
	addSeg(t, servers[1], id, []byte("unmetered"))
	addSeg(t, servers[2], id, []byte("paid"))
	hedgeStarted := make(chan struct{})
	ctx, cancel := context.WithTimeout(startupCtx(t.Context()), 3*time.Second)
	defer cancel()
	servers[0].SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			select {
			case <-hedgeStarted:
			case <-ctx.Done():
			}
		}
		return nntptest.Fault{}
	})
	var asked atomic.Int32
	servers[1].SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			if asked.Add(1) == 1 {
				close(hedgeStarted)
				return nntptest.Fault{BodyDelay: 300 * time.Millisecond}
			}
			// The ordinary walk reaching this provider before its hedge
			// finishes must still wait before spending paid traffic.
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, providers, Options{})
	fastHedge(f, 50*time.Millisecond)
	got, err := f.Body(ctx, id, nil, core.PriorityLive)
	if err != nil || string(got) != "unmetered" {
		t.Fatalf("Body = %q, %v", got, err)
	}
	if servers[2].BodyRequests(id) != 0 {
		t.Fatal("paid fallback started while the unmetered hedge was active")
	}
	if st := statsFor(f, providers[1].ID); st.Hedges != 1 || st.HedgeWins != 1 {
		t.Fatalf("unmetered hedges = %d, wins = %d", st.Hedges, st.HedgeWins)
	}
}

func TestStartupPaidStallStaysSequential(t *testing.T) {
	const id = "paid-only@x"
	servers, providers := raceFarm(t, 2, 0)
	providers[0].Metered, providers[1].Backfill = true, true
	addSeg(t, servers[1], id, []byte("block fallback"))
	servers[0].SetFault(onBody(nntptest.Fault{Delay: 200 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	fastHedge(f, 50*time.Millisecond)
	first := f.order()[0]
	servers[1].SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" && !slices.Contains(f.misses.get("<"+id+">"), first.key) {
			t.Error("block fallback started before the metered provider answered")
		}
		return nntptest.Fault{}
	})
	wantBody(t, f, id, "block fallback")
	for i, server := range servers {
		if n := server.Stats().Commands["BODY"]; n != 1 {
			t.Errorf("provider %d received %d BODY commands, want 1", i, n)
		}
	}
	for _, st := range f.Stats() {
		if st.Hedges != 0 {
			t.Errorf("paid provider %q launched %d hedges", st.ID, st.Hedges)
		}
	}
}

// A saturated provider remains undecided during the race. The normal loop
// can wait for it once the available unmetered providers have refused.
func TestStartupRaceSkipsBusyProviderUntilNormalLoop(t *testing.T) {
	const id = "busy@x"
	servers, providers := raceFarm(t, 4, 0)
	providers[1].Backbone, providers[2].Backbone = "same-backbone", "same-backbone"
	addSeg(t, servers[1], id, []byte("from busy pool"))
	f := newFetcher(t, providers, Options{})
	pools := f.order()
	busy := pools[1]
	for range providers[1].Connections {
		if !busy.sem.TryAcquire(core.PriorityLive) {
			t.Fatal("could not fill the pool's connection slots")
		}
	}
	release := sync.OnceFunc(func() {
		for range providers[1].Connections {
			busy.sem.Release(core.PriorityLive)
		}
	})
	t.Cleanup(release)
	probe, stopProbe := context.WithTimeout(t.Context(), 2*time.Second)
	out := f.startupBodyRace(probe, "race-only@x", nil, core.PriorityLive, pools[1:], nil, nil)
	stopProbe()
	if out.asked != 2 || len(out.missing) != 2 {
		t.Fatalf("race admitted %d providers and received %d refusals, want two of each", out.asked, len(out.missing))
	}
	if servers[1].BodyRequests("race-only@x") != 0 {
		t.Fatal("the saturated provider received a speculative BODY")
	}
	ctx, cancel := context.WithTimeout(startupCtx(t.Context()), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		part, err := f.Body(ctx, id, nil, core.PriorityLive)
		if err == nil && string(part) != "from busy pool" {
			err = errors.New("unexpected article payload")
		}
		done <- err
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		known := f.misses.get("<" + id + ">")
		if slices.Contains(known, pools[2].key) && slices.Contains(known, pools[3].key) {
			if slices.Contains(known, busy.key) || servers[1].BodyRequests(id) != 0 {
				t.Fatal("the race asked or marked the busy provider")
			}
			break
		}
		select {
		case err := <-done:
			t.Fatalf("BODY ended before normal fallback: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("the available providers' refusals did not settle before freeing the busy provider")
		}
	}
	release()
	select {
	case err := <-done:
		if err != nil || servers[1].BodyRequests(id) != 1 {
			t.Fatalf("normal fallback: BODY count %d, error %v", servers[1].BodyRequests(id), err)
		}
	case <-ctx.Done():
		t.Fatal("the normal loop did not finish after freeing a connection")
	}
}

// A provider that hangs does not hold up one that sends.
func TestStartupRaceFirstSenderWins(t *testing.T) {
	const id = "late@x"
	servers, providers := raceFarm(t, 6, 0)
	addSeg(t, servers[3], id, []byte("payload"))
	servers[1].SetFault(onBody(nntptest.Fault{Delay: 2600 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	if took := wantBody(t, f, id, "payload"); took > 1500*time.Millisecond {
		t.Fatalf("took %v", took)
	}
}

func TestStartupRaceRefusalThenStalledBody(t *testing.T) {
	for _, mode := range []string{"ordinary", "opening"} {
		t.Run(mode, func(t *testing.T) {
			const id = "mixed@x"
			payload := bytes.Repeat([]byte("payload"), 16_000)
			servers, providers := raceFarm(t, 4, 0)
			providers[3].Metered = true
			for _, server := range servers[1:] {
				addSeg(t, server, id, payload)
			}
			servers[1].SetFault(onBody(nntptest.Fault{BodyDelay: 4 * time.Second}))
			servers[2].SetFault(onBody(nntptest.Fault{Delay: 120 * time.Millisecond}))
			f := newFetcher(t, providers, Options{})
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			if mode == "opening" {
				ctx = startupCtx(ctx)
			}
			start := time.Now()
			got, err := f.Body(ctx, id, nil, core.PriorityLive)
			elapsed := time.Since(start)
			t.Logf("first complete BODY in %v", elapsed)
			if err != nil || !bytes.Equal(got, payload) || elapsed >= 3*time.Second {
				t.Fatalf("Body = %d bytes, %v after %v", len(got), err, elapsed)
			}
			for i, want := range []int{1, 1, 1, 0} {
				if n := servers[i].Stats().Commands["BODY"]; n != want {
					t.Errorf("provider %d saw %d BODY commands, want %d", i, n, want)
				}
			}
			waitServerActive(t, servers[1], 0)
		})
	}
}

// When the first sender breaks off, the ordinary loop still finds the copy.
func TestStartupRaceWinnerFails(t *testing.T) {
	const id = "cut@x"
	payload := bytes.Repeat([]byte("x"), 200<<10)
	servers, providers := raceFarm(t, 5, 0)
	addSeg(t, servers[2], id, payload)
	addSeg(t, servers[4], id, payload)
	servers[2].SetFault(onBody(nntptest.Fault{Truncate: true}))
	servers[4].SetFault(onBody(nntptest.Fault{Delay: 200 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, string(payload))
}

// Several providers send at once: the caller gets one intact article and no
// provider is blamed for losing.
func TestStartupRaceLosersAreNotFailures(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefgh"), 80<<10)
	servers, providers := raceFarm(t, 6, 0)
	providers[4].Backfill, providers[5].Backfill = true, true
	for _, s := range servers[1:] {
		for _, id := range []string{"a@x", "b@x", "c@x"} {
			addSeg(t, s, id, payload)
		}
	}
	f := newFetcher(t, providers, Options{})
	for _, id := range []string{"a@x", "b@x", "c@x"} {
		wantBody(t, f, id, string(payload))
	}
	time.Sleep(200 * time.Millisecond)
	for _, p := range f.order() {
		if n := p.errs.Load(); n != 0 || p.brk.allow() != nil {
			t.Fatalf("%s: %d errors, breaker %v", p.cfg.Name, n, p.brk.allow())
		}
	}
}

// A provider that gave no answer is never a miss.
func TestStartupRaceUndecidedIsNotMissing(t *testing.T) {
	const id = "hang@x"
	servers, providers := raceFarm(t, 5, 0)
	servers[3].SetFault(onBody(nntptest.Fault{Code: 400, Text: "service unavailable"}))
	f := newFetcher(t, providers, Options{})
	_, err := f.Body(startupCtx(context.Background()), id, nil, core.PriorityLive)
	if err == nil || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v, want a failure that is not ErrArticleMissing", err)
	}
}

func TestStartupRaceOnlyCountsBodyRefusals(t *testing.T) {
	servers, providers := raceFarm(t, 2, 0)
	servers[1].SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "GROUP" {
			return nntptest.Fault{Code: 430, Text: "unexpected group reply"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, providers, Options{UseGroup: true})
	pools := f.order()
	out := f.startupBodyRace(t.Context(), "gone@x", []string{"example.test"}, core.PriorityLive, pools, nil, nil)
	if len(out.missing) != 1 || out.missing[0].p != pools[0] {
		t.Fatalf("race returned %+v, want only the provider that refused BODY", out)
	}
}

func TestStartupRaceCallerCancel(t *testing.T) {
	const id = "gone@x"
	servers, providers := raceFarm(t, 6, 0)
	for _, s := range servers[1:] {
		s.SetFault(onBody(nntptest.Fault{Delay: 2600 * time.Millisecond}))
	}
	f := newFetcher(t, providers, Options{})
	ctx, cancel := context.WithCancel(startupCtx(context.Background()))
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err := f.Body(ctx, id, nil, core.PriorityLive)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("took %v after cancel", took)
	}
}

// Play's early warm and its open read the same article one after the other.
// The second read starts from the refusals the first one left behind.
func TestStartupRaceCountsRememberedRefusals(t *testing.T) {
	const id = "gone@x"
	servers, providers := raceFarm(t, 8, 0)
	f := newFetcher(t, providers, Options{})
	for _, p := range f.order()[:4] {
		f.noteMissing("<"+id+">", p) // the fetcher's normalised form
	}
	_, err := f.Body(startupCtx(context.Background()), id, nil, core.PriorityLive)
	if !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v, want ErrArticleMissing", err)
	}
	for i, s := range servers {
		want := 1
		if i < 4 {
			want = 0
		}
		if s.BodyRequests(id) != want {
			t.Fatalf("provider %d: BODY %d, want %d", i, s.BodyRequests(id), want)
		}
	}
}

// Report incoming bytes as the copy opens without counting the same
// article's bytes twice.
func TestStartupRaceReportsProgress(t *testing.T) {
	const id = "progress@x"
	payload := bytes.Repeat([]byte("x"), 300<<10)
	servers, providers := raceFarm(t, 4, 0)
	addSeg(t, servers[1], id, payload)
	addSeg(t, servers[2], id, payload)
	servers[1].SetFault(onBody(nntptest.Fault{BodyDelay: 400 * time.Millisecond, BodyCut: 32 << 10}))
	servers[2].SetFault(onBody(nntptest.Fault{Delay: 150 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	var received atomic.Int64
	ctx := core.WithSourceProgress(startupCtx(t.Context()), &core.SourceProgress{
		Received: func(n int) { received.Add(int64(n)) },
	})
	got, err := f.Body(ctx, id, nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Body = %d bytes, %v", len(got), err)
	}
	if n := received.Load(); n < int64(len(payload)) || n >= 2*int64(len(payload)) {
		t.Fatalf("reported %d bytes for a %d-byte winner", n, len(payload))
	}
}

// Exercise the unmetered race itself. The contributor's paid fixture uses
// the ordinary sequential route on this stack.
func TestStartupRaceWinnerRetryCounts(t *testing.T) {
	const id = "break@x"
	payload := bytes.Repeat([]byte("x"), 200<<10)
	servers, providers := raceFarm(t, 4, 0)
	addSeg(t, servers[1], id, payload)
	addSeg(t, servers[3], id, []byte("other provider"))
	servers[3].SetFault(onBody(nntptest.Fault{Delay: 300 * time.Millisecond}))
	var asked atomic.Int64
	servers[1].SetFault(func(cmd, _ string) nntptest.Fault {
		return nntptest.Fault{Truncate: cmd == "BODY" && asked.Add(1) == 1}
	})
	f := newFetcher(t, providers, Options{})
	pools := f.order()
	out := f.startupBodyRace(t.Context(), id, nil, core.PriorityLive, pools[1:], nil, nil)
	if out.winner != pools[1] || out.part == nil || !bytes.Equal(out.part.Data, payload) {
		t.Fatalf("race did not deliver the winning provider's retried article")
	}
	if n := asked.Load(); n != 2 {
		t.Fatalf("the winning provider was asked %d times, want 2", n)
	}
}

func TestStartupRaceCancelKeepsRefusals(t *testing.T) {
	const id = "gone@x"
	servers, providers := raceFarm(t, 6, 0)
	servers[5].SetFault(onBody(nntptest.Fault{Delay: 2600 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	pools := f.order()
	deadline, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(startupCtx(deadline))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.Body(ctx, id, nil, core.PriorityLive)
		done <- err
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !slices.Contains(f.misses.get("<"+id+">"), pools[0].key) ||
		slices.ContainsFunc(pools[1:5], func(p *pool) bool { return p.bodyMisses.Load() == 0 }) ||
		servers[5].Stats().Commands["BODY"] == 0 {
		select {
		case <-deadline.Done():
			t.Fatal("providers did not receive and answer their BODY commands")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context canceled", err)
		}
	case <-deadline.Done():
		t.Fatal("cancelled BODY did not return")
	}
	known := f.misses.get("<" + id + ">")
	for i, p := range pools {
		if got, want := slices.Contains(known, p.key), i < 5; got != want {
			t.Errorf("provider %d remembered = %v, want %v", i, got, want)
		}
	}
	servers[5].SetFault(nil)
	if _, err := f.Body(startupCtx(deadline), id, nil, core.PriorityLive); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("second Body: %v, want confirmed absence", err)
	}
	for i, s := range servers[:5] {
		if n := s.BodyRequests(id); n != 1 {
			t.Errorf("provider %d got %d BODY commands, want 1", i, n)
		}
	}
}
