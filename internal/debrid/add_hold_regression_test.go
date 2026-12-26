package debrid

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func acquireHoldRelease(t *testing.T, ctx context.Context, rd *realDebrid, n int, want error) {
	t.Helper()
	req := acquireReq(true)
	req.InfoHash = hashN(n)
	req.Magnet = "magnet:?xt=urn:btih:" + req.InfoHash
	if _, err := rd.Acquire(ctx, req); !errors.Is(err, want) {
		t.Fatalf("release %d: got %v, want %v", n, err, want)
	}
}

// The try after a wait is accepted: the ladder resets, so the next refusal
// marks its release again and starts the first, short wait.
func TestRDHoldRegressionSuccessfulAddResetsDeclines(t *testing.T) {
	_, rd := newRefusingRD(t, hashN(1), hashN(3))
	clock := newRDTestClock(rd.pace)
	start := clock.now()
	acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
	clock.set(start.Add(2 * time.Minute))
	acquireHoldRelease(t, t.Context(), rd, 2, nil)
	acquireHoldRelease(t, t.Context(), rd, 3, ErrBlockedHash)
	clock.set(start.Add(4 * time.Minute))
	acquireHoldRelease(t, t.Context(), rd, 4, nil)
}

// The release whose refusal started the wait is marked for a few hours,
// and a refusal during the wait no longer shortens that mark.
func TestRDHoldRegressionFirstVerdictIsShort(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "database"}[durable], func(t *testing.T) {
			f, rd := newRefusingRD(t, hashN(1), hashN(2))
			if durable {
				rd = holdTestProvider(rd, store.OpenTest(t))
			}
			rd.pace.configureRDAdds(0, []time.Duration{time.Minute})
			clock := newRDTestClock(rd.pace)
			start := clock.now()
			acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
			key := answerKey{hash: hashN(1)}
			if got := rd.pace.answer(t.Context(), key, start); got.verdict != answerBlockedHash || !got.expires.Equal(start.Add(6*time.Hour)) {
				t.Fatalf("first mark = %q until +%v, want %v", got.verdict, got.expires.Sub(start), 6*time.Hour)
			}
			acquireHoldRelease(t, core.WithExplicitPlay(t.Context()), rd, 2, errRDAddPaused)
			if f.addCount(hashN(2)) != 1 {
				t.Fatal("second refusal never sent")
			}
			if got := rd.pace.answer(t.Context(), key, start.Add(time.Minute+time.Second)); got.verdict != answerBlockedHash {
				t.Fatalf("after the wait: verdict = %q", got.verdict)
			}
			if got := rd.pace.answer(t.Context(), answerKey{hash: hashN(2)}, start); got.verdict != "" {
				t.Fatalf("release asked during the wait: verdict = %q", got.verdict)
			}
		})
	}
}

// A background refusal can start a short wait but cannot escalate it.
func TestRDHoldRegressionBackgroundDeclines(t *testing.T) {
	bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
	t.Run("starts a wait", func(t *testing.T) {
		f, rd := newRefusingRD(t, hashN(1), hashN(2))
		clock := newRDTestClock(rd.pace)
		acquireHoldRelease(t, bg, rd, 1, ErrBlockedHash)
		acquireHoldRelease(t, core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), rd, 2, errRDAddPaused)
		if f.addCount(hashN(2)) != 0 {
			t.Fatal("an add was sent during the wait")
		}
		clock.set(clock.now().Add(2 * time.Minute))
		acquireHoldRelease(t, t.Context(), rd, 3, nil)
	})
	t.Run("waits like the rest", func(t *testing.T) {
		f, rd := newRefusingRD(t, hashN(1), hashN(2))
		clock := newRDTestClock(rd.pace)
		acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
		acquireHoldRelease(t, bg, rd, 2, errRDAddPaused)
		if f.addCount(hashN(2)) != 0 {
			t.Fatal("a background add was sent during the wait")
		}
		clock.set(clock.now().Add(2 * time.Minute))
		acquireHoldRelease(t, t.Context(), rd, 3, nil)
	})
	t.Run("background after a foreground refusal", func(t *testing.T) {
		_, rd := newRefusingRD(t, hashN(1), hashN(3))
		clock := newRDTestClock(rd.pace)
		start := clock.now()
		acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
		clock.set(start.Add(2 * time.Minute))
		acquireHoldRelease(t, bg, rd, 3, errRDAddPaused)
		if got := rd.pace.answer(t.Context(), answerKey{hash: hashN(3)}, clock.now()); got.verdict != "" {
			t.Fatalf("background refusal on active ladder marked release: %q", got.verdict)
		}
		clock.set(start.Add(3 * time.Minute))
		acquireHoldRelease(t, core.WithExplicitPlay(t.Context()), rd, 4, nil)
	})
}

func TestRDHoldRegressionBackgroundReadDuringAddWait(t *testing.T) {
	var p accountPacer
	p.configureRDAdds(time.Minute, nil)
	_, release, err := p.reserve(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	release()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, release, err := p.reserve(ctx, true)
		if release != nil {
			release()
		}
		done <- err
	}()
	defer func() { cancel(); <-done }()
	waitFor(t, "foreground spacing wait", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.waiting > 0
	})
	_, release, err = p.reserve(core.WithBackgroundAnalysis(t.Context()), false)
	if err != nil {
		t.Fatalf("background read held behind spacing: %v", err)
	}
	release()
}

func holdTestProvider(rd *realDebrid, db *sql.DB) *realDebrid {
	opts := rd.opts
	opts.paces = &accountPaces{answers: &answerStore{db: db}, share: func(n int) int { return n / 2 }}
	return newRealDebrid(rd.key, opts)
}

func TestRDHoldRegressionPersistsAcrossRestart(t *testing.T) {
	_, rd := newRefusingRD(t, hashN(1), hashN(2))
	db := store.OpenTest(t)
	before := holdTestProvider(rd, db)
	clock := newRDTestClock(before.pace)
	acquireHoldRelease(t, t.Context(), before, 1, ErrBlockedHash)
	acquireHoldRelease(t, core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), before, 2, errRDAddPaused)
	after := holdTestProvider(rd, db)
	after.pace.rdNow = clock.now
	acquireHoldRelease(t, core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), after, 3, errRDAddPaused)
	play := core.WithExplicitPlay(t.Context())
	clock.set(clock.now().Add(2 * time.Minute))
	acquireHoldRelease(t, play, after, 2, errRDAddPaused)
	restarted := holdTestProvider(rd, db)
	restarted.pace.rdNow = clock.now
	acquireHoldRelease(t, play, restarted, 3, errRDAddPaused)
	clock.set(clock.now().Add(5 * time.Minute))
	acquireHoldRelease(t, play, restarted, 3, nil)
}

func TestRDHoldRegressionSharedAcrossNodes(t *testing.T) {
	t.Run("declines and hold", func(t *testing.T) {
		_, rd := newRefusingRD(t, hashN(1), hashN(2), hashN(3))
		db := sharedDB(t)
		a, b := holdTestProvider(rd, db), holdTestProvider(rd, db)
		clock := newRDTestClock(a.pace)
		b.pace.rdNow = clock.now
		acquireHoldRelease(t, t.Context(), a, 1, ErrBlockedHash)
		acquireHoldRelease(t, core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), b, 2, errRDAddPaused)
		acquireHoldRelease(t, core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), a, 3, errRDAddPaused)
		play := core.WithExplicitPlay(t.Context())
		clock.set(clock.now().Add(2 * time.Minute))
		acquireHoldRelease(t, play, a, 2, errRDAddPaused)
		acquireHoldRelease(t, play, b, 4, errRDAddPaused)
		clock.set(clock.now().Add(5 * time.Minute))
		acquireHoldRelease(t, play, b, 3, errRDAddPaused)
		acquireHoldRelease(t, play, a, 4, errRDAddPaused)
		clock.set(clock.now().Add(15 * time.Minute))
		acquireHoldRelease(t, play, a, 4, nil)
	})
	t.Run("spacing", func(t *testing.T) {
		_, rd := newRefusingRD(t)
		db := sharedDB(t)
		a, b := holdTestProvider(rd, db), holdTestProvider(rd, db)
		// Spacing long enough that no runner can outlive it, so the second
		// node is always inside the first node's spacing window.
		for _, p := range []*realDebrid{a, b} {
			p.pace.configureRDAdds(time.Hour, nil)
		}
		acquireHoldRelease(t, t.Context(), a, 1, nil)
		ctx := core.WithDebridPlaybackDeadline(t.Context(), time.Now())
		acquireHoldRelease(t, ctx, b, 2, core.ErrDebridAddPaced)
		// A spacing that fits inside the playback deadline is waited out.
		for _, p := range []*realDebrid{a, b} {
			p.pace.configureRDAdds(time.Millisecond, nil)
		}
		ctx = core.WithDebridPlaybackDeadline(t.Context(), time.Now().Add(time.Minute))
		acquireHoldRelease(t, ctx, a, 3, nil)
	})
	t.Run("simultaneous admissions", func(t *testing.T) {
		_, rd := newRefusingRD(t)
		db := sharedDB(t)
		results := make(chan error, 2)
		start := make(chan struct{})
		for range 2 {
			p := holdTestProvider(rd, db).pace
			p.configureRDAdds(time.Minute, nil)
			go func() {
				<-start
				ctx := core.WithDebridPlaybackDeadline(t.Context(), time.Now().Add(time.Second))
				_, release, err := p.reserve(ctx, true)
				if release != nil {
					release()
				}
				results <- err
			}()
		}
		close(start)
		var admitted, paced int
		for range 2 {
			switch err := <-results; {
			case err == nil:
				admitted++
			case errors.Is(err, core.ErrDebridAddPaced):
				paced++
			default:
				t.Fatal(err)
			}
		}
		if admitted != 1 || paced != 1 {
			t.Fatalf("concurrent adds admitted = %d, paced = %d", admitted, paced)
		}
	})
}
