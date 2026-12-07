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

func TestRDHoldRegressionSuccessfulAddResetsDeclines(t *testing.T) {
	_, rd := newRefusingRD(t, hashN(1), hashN(3))
	acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
	acquireHoldRelease(t, t.Context(), rd, 2, nil)
	acquireHoldRelease(t, t.Context(), rd, 3, ErrBlockedHash)
	acquireHoldRelease(t, t.Context(), rd, 4, nil)
}

func TestRDHoldRegressionFirstVerdictExpiresWithHold(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "database"}[durable], func(t *testing.T) {
			_, rd := newRefusingRD(t, hashN(1), hashN(2))
			if durable {
				rd = holdTestProvider(rd, store.OpenTest(t))
			}
			rd.pace.configureRDAdds(0, []time.Duration{time.Minute})
			acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
			key := answerKey{hash: hashN(1)}
			if got := rd.pace.answer(t.Context(), key, time.Now()); got.expires.Before(time.Now().Add(6 * 24 * time.Hour)) {
				t.Fatalf("isolated block expiry = %v, want seven days", got.expires)
			}
			acquireHoldRelease(t, t.Context(), rd, 2, errRDAddPaused)
			if got := rd.pace.answer(t.Context(), key, time.Now()); got.verdict != answerBlockedHash {
				t.Fatalf("during hold: verdict = %q", got.verdict)
			}
			if got := rd.pace.answer(t.Context(), key, time.Now().Add(time.Minute+time.Second)); got.verdict != "" {
				t.Fatalf("after hold: verdict = %q", got.verdict)
			}
		})
	}
}

func TestRDHoldRegressionBackgroundDeclines(t *testing.T) {
	t.Run("starts streak", func(t *testing.T) {
		_, rd := newRefusingRD(t, hashN(1), hashN(2))
		bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
		acquireHoldRelease(t, bg, rd, 1, ErrBlockedHash)
		acquireHoldRelease(t, t.Context(), rd, 2, ErrBlockedHash)
	})
	t.Run("triggers hold", func(t *testing.T) {
		_, rd := newRefusingRD(t, hashN(1), hashN(2))
		bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
		acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
		acquireHoldRelease(t, bg, rd, 2, ErrBlockedHash)
		acquireHoldRelease(t, t.Context(), rd, 3, nil)
	})
	t.Run("steps up expired hold", func(t *testing.T) {
		_, rd := newRefusingRD(t, hashN(1), hashN(2), hashN(3))
		rd.pace.configureRDAdds(0, []time.Duration{time.Millisecond, time.Hour})
		bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
		acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
		acquireHoldRelease(t, t.Context(), rd, 2, errRDAddPaused)
		time.Sleep(time.Millisecond)
		acquireHoldRelease(t, bg, rd, 3, ErrBlockedHash)
		acquireHoldRelease(t, t.Context(), rd, 4, nil)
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
	acquireHoldRelease(t, t.Context(), before, 1, ErrBlockedHash)
	acquireHoldRelease(t, t.Context(), before, 2, errRDAddPaused)
	after := holdTestProvider(rd, db)
	acquireHoldRelease(t, t.Context(), after, 3, errRDAddPaused)
}

func TestRDHoldRegressionSharedAcrossNodes(t *testing.T) {
	t.Run("declines and hold", func(t *testing.T) {
		_, rd := newRefusingRD(t, hashN(1), hashN(2))
		db := sharedDB(t)
		a, b := holdTestProvider(rd, db), holdTestProvider(rd, db)
		acquireHoldRelease(t, t.Context(), a, 1, ErrBlockedHash)
		acquireHoldRelease(t, t.Context(), b, 2, errRDAddPaused)
		acquireHoldRelease(t, t.Context(), a, 3, errRDAddPaused)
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
