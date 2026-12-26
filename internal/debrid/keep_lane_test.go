package debrid

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// countingRD is the Real-Debrid fake with every request and every add
// counted.
func countingRD(t *testing.T) (srv *httptest.Server, requests, adds *atomic.Int64) {
	t.Helper()
	requests, adds = new(atomic.Int64), new(atomic.Int64)
	fake := (&fakeRD{cached: true}).handler(t)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/torrents/addMagnet" {
			adds.Add(1)
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, requests, adds
}

func keepTestService(t *testing.T, url string) *Service {
	t.Helper()
	s := NewService(config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{
		{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true},
	}}, Options{ProviderOptions: fastOpts(url)})
	if len(s.active()) != 1 || s.active()[0].api == nil {
		t.Fatal("the test account has no pacer")
	}
	// No add spacing: a yield here is the Play's presence, never the clock.
	s.active()[0].api.configureRDAdds(0, nil)
	return s
}

func keepRelease() core.Release {
	return core.Release{ID: "kept", Name: "Movie.2024.1080p.WEB-DL", Protocol: core.ProtocolTorrent, InfoHash: testHash}
}

// A keep-marked acquire on an account a Play is using sends nothing and
// answers with a wait the job can resume (ErrBudgetExhausted), not with a
// failure of the release. Once the Play is done the same acquire adds.
func TestKeepAddWaitingBehindPlaySendsNothing(t *testing.T) {
	srv, requests, adds := countingRD(t)
	s := keepTestService(t, srv.URL)
	keep := bindTicket(keepAdmitted(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)), s, testHash)

	_, release, err := s.active()[0].api.reserve(core.WithExplicitPlay(t.Context()), true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire(keep, keepRelease())
	release()
	if !errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("keep add behind a Play: %v, want a wait (budget exhausted) and no verdict on the release", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("keep add behind a Play sent %d requests, want none", n)
	}

	if _, err := s.Acquire(keep, keepRelease()); err != nil {
		t.Fatalf("keep add on an idle account: %v", err)
	}
	if adds.Load() != 1 {
		t.Fatalf("keep add on an idle account made %d adds, want 1", adds.Load())
	}
}

// An explicit Play takes priority over the keep mark. A Keep add that was
// admitted (it holds a ticket) and whose context became an explicit Play
// sends nothing: the ticket stays authoritative.
func TestKeepWithExplicitPlayDoesNotYield(t *testing.T) {
	srv, _, adds := countingRD(t)
	s := keepTestService(t, srv.URL)
	if _, err := s.Acquire(core.WithExplicitPlay(keepAdmitted(t.Context())), keepRelease()); !errors.Is(err, ErrKeepDenied) || adds.Load() != 0 {
		t.Fatalf("an admitted Keep add turned explicit Play: %v, %d adds", err, adds.Load())
	}
	explicit := core.WithExplicitPlay(core.WithKeepAdd(t.Context()))

	_, release, err := s.active()[0].api.reserve(core.WithExplicitPlay(t.Context()), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := s.Acquire(explicit, keepRelease()); err != nil {
		t.Fatalf("an explicit Play with the keep mark: %v", err)
	}
	if adds.Load() != 1 {
		t.Fatalf("an explicit Play with the keep mark made %d adds, want 1", adds.Load())
	}
}

// Kept-background work reads only: on an idle account it still adds nothing.
func TestKeptBackgroundNeverAdds(t *testing.T) {
	srv, _, adds := countingRD(t)
	s := keepTestService(t, srv.URL)
	_, err := s.Acquire(core.WithKeptBackground(t.Context()), keepRelease())
	if err == nil {
		t.Fatal("kept-background work acquired a release")
	}
	if adds.Load() != 0 {
		t.Fatalf("kept-background work made %d adds", adds.Load())
	}
}

func TestYieldsToPlay(t *testing.T) {
	base := context.Background()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"play", core.WithExplicitPlay(base), false},
		{"console", core.WithIndexerPurpose(base, core.IndexerPurposeConsole), false},
		{"keep add", keepAdmitted(base), true},
		{"keep with explicit Play", core.WithExplicitPlay(keepAdmitted(base)), false},
		{"kept background", core.WithKeptBackground(base), true},
		{"background check", core.WithBackgroundBudget(base, nil), true},
	} {
		if got := yieldsToPlay(tc.ctx); got != tc.want {
			t.Errorf("%s: yieldsToPlay %v, want %v", tc.name, got, tc.want)
		}
		if tc.name == "keep add" && lowPriority(tc.ctx) {
			t.Error("a keep add must keep its add permission (not low priority)")
		}
	}
}

func TestKeptBackgroundLiveNext(t *testing.T) {
	srv, _, adds := countingRD(t)
	s := keepTestService(t, srv.URL)
	ctx := core.WithNextEpisodePreparation(core.WithKeptBackground(t.Context()), 1, func() bool { return true })
	if ok, _, asked := trialAdd(ctx); ok || asked {
		t.Error("live exception reached for kept background")
	}
	if _, err := s.Acquire(ctx, keepRelease()); err == nil || adds.Load() != 0 {
		t.Errorf("kept background added: %v", err)
	}
}

func TestKeepListYieldIsPrivate(t *testing.T) {
	for _, kind := range []string{"shared", "rd"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var c listCache
				var rd rdLists
				gate := make(chan struct{})
				playDone := false
				reuseDone := false
				load := func(ctx context.Context) (map[string]string, error) {
					if core.KeepAdd(ctx) {
						<-gate
						// A transport can still finish after cancellation.
						return map[string]string{"hash": "obsolete"}, nil
					}
					return map[string]string{"hash": "item"}, nil
				}
				find := func(ctx context.Context) (string, error) {
					if kind == "shared" {
						return c.find(ctx, time.Now(), "hash", load)
					}
					recent := func(ctx context.Context) (rdList, error) {
						m, err := load(ctx)
						return rdList{byHash: m}, err
					}
					return rd.find(ctx, time.Now, "hash", recent, recent)
				}
				go func() {
					if _, err := find(keepAdmitted(t.Context())); !errors.Is(err, core.ErrBudgetExhausted) {
						t.Errorf("keep: %v", err)
					}
				}()
				synctest.Wait()
				if kind == "shared" {
					go func() {
						if _, err := c.reuse(core.WithExplicitPlay(t.Context()), time.Now(), "hash"); err != nil {
							t.Error(err)
						}
						reuseDone = true
					}()
					synctest.Wait()
					if !reuseDone {
						t.Error("reuse waited for the keep")
					}
				}
				go func() {
					defer func() { playDone = true }()
					if got, err := find(core.WithExplicitPlay(t.Context())); err != nil || got != "item" {
						t.Errorf("Play got %q, %v", got, err)
					}
				}()
				synctest.Wait()
				if !playDone {
					t.Error("Play waited for the keep")
				}
				close(gate)
				synctest.Wait()
				if got, err := find(core.WithExplicitPlay(t.Context())); err != nil || got != "item" {
					t.Errorf("late keep result replaced Play: %q, %v", got, err)
				}
			})
		})
	}
}

func TestKeepSemaphore(t *testing.T) {
	for _, tc := range []struct {
		kind string
		p    Provider
	}{
		{"realdebrid", &realDebrid{}}, {"torbox", &torBox{}}, {"premiumize", &premiumize{}}, {"debridge", &debridge{}}, {"plugin:example", &fakeProvider{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			e := &entry{p: tc.p, sem: newLimiter(2)}
			e.cfg.Store(&config.DebridProvider{Kind: tc.kind})
			play := core.WithExplicitPlay(t.Context())
			if err := e.acquire(play); err != nil {
				t.Fatal(err)
			}
			keep := keepAdmitted(t.Context())
			wait := func() {
				t.Helper()
				if err := e.acquire(keep); !errors.Is(err, core.ErrBudgetExhausted) {
					if err == nil {
						e.release()
					}
					t.Error("last slot was not reserved", err)
				}
			}
			wait()
			e.release()
			if err := e.acquire(keep); err != nil {
				t.Fatal(err)
			}
			e.release()
			e.sem.resize(1)
			wait()
			if err := e.acquire(play); err != nil {
				t.Fatal(err)
			}
			e.release()
		})
	}
}

func TestKeepSingleSlotWait(t *testing.T) {
	srv, requests, _ := countingRD(t)
	s := keepTestService(t, srv.URL)
	s.active()[0].sem.resize(1)
	for _, ctx := range []context.Context{keepAdmitted(t.Context()), core.WithKeptBackground(t.Context())} {
		_, err := s.Acquire(ctx, keepRelease())
		if !errors.Is(err, core.ErrWaitingForSlot) || !errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrNotCached) || requests.Load() != 0 {
			t.Fatal("expected a resumable slot wait before dispatch", err)
		}
	}
}

func TestKeepIsNotPlayTrial(t *testing.T) {
	srv, _, _ := countingRD(t)
	s := keepTestService(t, srv.URL)
	ctx, finish := TrackPlayTrials(bindTicket(keepAdmitted(t.Context()), s, testHash))
	defer finish(nil, nil)
	if _, err := s.Acquire(ctx, keepRelease()); err != nil {
		t.Fatal(err)
	}
	if len(ctx.Value(playTrialsKey{}).(*playTrials).adds) != 0 {
		t.Error("keep add subject to playback cleanup")
	}
	if stats := s.active()[0].api.api; stats.FirstPlays != 0 || stats.FirstPlayCalls != 0 {
		t.Error("keep counted as playback")
	}
}

func TestKeepListBudgetIsUnknown(t *testing.T) {
	p := newRDAccount(t, 0).start()
	_, release, err := p.pace.reserve(core.WithExplicitPlay(t.Context()), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx := keepAdmitted(t.Context())
	_, first := p.Find(ctx, testHash)
	_, second := p.findOther(ctx, testHash, "stale", ErrGone)
	for _, err := range []error{first, second} {
		if !errors.Is(err, core.ErrBudgetExhausted) || !errors.Is(err, errRDListUnknown) {
			t.Errorf("expected resumable unknown: %v", err)
		}
	}
}

func TestKeepRetrySlot(t *testing.T) {
	for _, ctx := range []context.Context{keepAdmitted(t.Context()), core.WithKeptBackground(t.Context())} {
		p := &accountPacer{kind: "realdebrid", addSpacing: time.Hour}
		_, release, err := p.reserve(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		release()
		_, _, err = p.reserve(ctx, true)
		if !errors.Is(err, core.ErrBudgetExhausted) || !core.SourceRetryAt(err).Equal(p.rdAdds.KeepAdmissions[0].Add(p.addSpacing)) {
			t.Fatalf("missing retry slot: %v", err)
		}
	}
}

func TestKeepSpeculativeGate(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, background := range []bool{false, true} {
			ctx, _ := core.WithSpeculative(core.WithKeepAdd(t.Context()))
			if explicit {
				ctx = core.WithExplicitPlay(ctx)
			}
			if background {
				ctx = core.WithKeptBackground(ctx)
			}
			for _, live := range []bool{false, true} {
				work := ctx
				if live {
					work = core.WithNextEpisodePreparation(ctx, 1, func() bool { return true })
				}
				ok, playing, asked := trialAdd(work)
				read := laneOf(work).WithLive(playing, asked)
				for class := lane.AddOnly; class < lane.Indexer; class++ {
					if ok != (explicit || live && !background) || (lane.Decide(read, lane.Add, class) == lane.Yes) != ok {
						t.Errorf("speculative add explicit=%v background=%v live=%v class=%v: %v", explicit, background, live, class, ok)
					}
				}
			}
		}
	}
}

func TestKeepAccountRotation(t *testing.T) {
	cfg := config.DebridProvider{Kind: config.DebridRealDebrid, ID: "rd", APIKey: "first"}
	a := Account{User: "member"}
	first := a.KeepFingerprint(cfg, nil)
	unknown := Account{}.KeepFingerprint(cfg, nil)
	cfg.APIKey = "second"
	if first == "" || first != a.KeepFingerprint(cfg, nil) {
		t.Error("rotation changed account identity")
	}
	if first == (Account{User: "other"}).KeepFingerprint(cfg, nil) {
		t.Error("different account inherited history")
	}
	if a.KeepFingerprint(cfg, ErrAuth) != "" || unknown != "" || (Account{}).KeepFingerprint(cfg, nil) != "" {
		t.Error("missing identity must skip the read")
	}
}

func TestKeepPrefix(t *testing.T) {
	a := newRDAccount(t, 36007)
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	rd, _ := a.startWith(clk, nil)
	hash := rdRowHash(36000)
	// Play caches a bounded prefix and may proceed on a miss.
	if id, err := rd.Find(core.WithExplicitPlay(t.Context()), hash); err != nil || id != "" {
		t.Fatal(id, err)
	}
	ctx := keepAdmitted(t.Context())
	if _, err := rd.loadAll(ctx); !errors.Is(err, errRDListUnknown) {
		t.Error("truncated inventory", err)
	}
	if id, err := rd.Find(ctx, hash); id != "" || !errors.Is(err, errRDListUnknown) {
		t.Error("prefix miss", id, err)
	}
	if id, err := rd.findOther(ctx, hash, "stale", ErrGone); id != "" || !errors.Is(err, errRDListUnknown) {
		t.Error("replacement miss", id, err)
	}
	if id, err := rd.Find(ctx, rdRowHash(5)); id != "R5" || err != nil {
		t.Error("positive evidence", id, err)
	}
}

func TestKeepExplicitTrial(t *testing.T) {
	for _, mark := range []func(context.Context) context.Context{core.WithKeepAdd, core.WithKeptBackground} {
		srv, _, _ := countingRD(t)
		s := keepTestService(t, srv.URL)
		ctx, finish := TrackPlayTrials(core.WithExplicitPlay(mark(t.Context())))
		defer finish(nil, nil)
		if _, err := s.Acquire(ctx, keepRelease()); err != nil {
			t.Error(err)
			continue
		}
		if len(ctx.Value(playTrialsKey{}).(*playTrials).adds) == 0 || s.active()[0].api.api.FirstPlays == 0 {
			t.Error("explicit Play lost accounting or trial tracking")
		}
	}
}

func TestKeepListSkipsClaim(t *testing.T) {
	f := newLifecycle(t, "offcloud", "ready")
	entered := make(chan struct{})
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cloud/history" && reads.Add(1) == 1 {
			close(entered)
			<-r.Context().Done()
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	f.url = srv.URL
	s, _ := f.nodes(true)
	done := make(chan error, 1)
	go func() { done <- f.run(keepAdmitted(t.Context()), s) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal("Keep did not start a list read", err)
	}
	if _, err := s.active()[0].p.Find(core.WithExplicitPlay(t.Context()), testHash); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, core.ErrBudgetExhausted) {
		t.Errorf("superseded Keep: %v", err)
	}
	var claimed bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM debrid_torrents WHERE info_hash=?)`, testHash).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if claimed || f.adds.Load() != 0 {
		t.Fatal("superseded Keep reached the add path")
	}
}
