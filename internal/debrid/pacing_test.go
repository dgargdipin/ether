package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestRealDebridBrowsingLeavesTrialAddBudgetForPlay(t *testing.T) {
	fake := (&fakeRD{cached: true}).handler(t)
	var mu sync.Mutex
	var lastAdd time.Time
	var limited atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/torrents/addMagnet" {
			mu.Lock()
			now := time.Now()
			reject := now.Sub(lastAdd) < time.Minute
			if !reject {
				lastAdd = now
			}
			mu.Unlock()
			if reject {
				limited.Store(true)
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"too_many_requests","error_code":34}`)
				return
			}
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()

	s := NewService(config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{
		{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true},
	}}, Options{ProviderOptions: fastOpts(srv.URL)})

	// Show reveal inspects season packs under the unattended-search context.
	ctx := t.Context()
	show := core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
	for i := range 30 {
		rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", i+1)}
		if match, definitive := s.CachedPackMatcher(show, rel); match != nil || definitive {
			t.Fatalf("cold pack %d must remain unknown", i)
		}
	}

	// Detail and next-episode warming validate candidates before opening media.
	warm, _ := core.WithSpeculative(ctx)
	for ep := range 20 {
		rel := core.Release{ID: fmt.Sprint(ep), Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", ep+1)}
		if _, err := s.Acquire(warm, rel); !errors.Is(err, core.ErrForegroundOnly) {
			t.Fatalf("cold episode %d must wait for Play, got %v", ep, err)
		}
	}
	rel := core.Release{ID: "play", Protocol: core.ProtocolTorrent, InfoHash: testHash}
	if _, err := s.Acquire(ctx, rel); err != nil {
		t.Fatalf("play after browsing: %v", err)
	}
	if limited.Load() {
		t.Fatal("the provider throttled Ether")
	}
}

// A next-episode probe may try an add while the preceding episode plays,
// but loses admission immediately to a foreground request on the account.
func TestNextEpisodeTrialAddYieldsToForeground(t *testing.T) {
	var pacer accountPacer
	playing := true
	ctx := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool {
		return playing
	})
	add := func() error {
		_, err := pacedCall(ctx, &pacer, apiRequest{}, true, func(context.Context, apiRequest) (struct{}, error) {
			return struct{}{}, nil
		})
		return err
	}
	_, release, err := pacer.reserve(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	err = add()
	release()
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("next episode should yield to a foreground add, got %v", err)
	}
	if err := add(); err != nil {
		t.Fatalf("next episode should be admitted with spare budget, got %v", err)
	}
	playing = false
	if err := add(); !errors.Is(err, core.ErrForegroundOnly) {
		t.Fatalf("an inactive preceding episode should prevent an add, got %v", err)
	}
}

func TestRealDebridAddSpacingDoesNotDelayReads(t *testing.T) {
	var pacer accountPacer
	pacer.configureRDAdds(defaultRDAddSpacing, nil)
	now := time.Now()
	if next := pacer.rdAdds.reserve(now, pacer.addSpacing, false); !next.IsZero() {
		t.Fatalf("first add deferred until %v", next)
	}

	ctx := core.WithDebridPlaybackDeadline(t.Context(), now)
	if _, _, err := pacer.reserve(ctx, true); !errors.Is(err, core.ErrDebridAddPaced) || errors.Is(err, core.ErrDebridThrottled) {
		t.Fatalf("local spacing returned %v", err)
	}
	if _, release, err := pacer.reserve(ctx, false); err != nil {
		t.Fatalf("read rejected during add spacing: %v", err)
	} else {
		release()
	}

	pacer.applyPause(now.Add(time.Hour))
	if _, _, err := pacer.reserve(ctx, true); !errors.Is(err, core.ErrDebridThrottled) || errors.Is(err, core.ErrDebridAddPaced) {
		t.Fatalf("provider cooldown returned %v", err)
	}

	gapEnds := now.Add(defaultRDAddSpacing)
	if next := pacer.rdAdds.reserve(gapEnds.Add(-time.Nanosecond), pacer.addSpacing, false); !next.Equal(gapEnds) {
		t.Fatalf("spacing ends at %v, want %v", next, gapEnds)
	}
	if next := pacer.rdAdds.reserve(gapEnds, pacer.addSpacing, false); !next.IsZero() {
		t.Fatalf("add deferred past the spacing interval until %v", next)
	}
}

func TestRealDebridAddHoldEscalatesAndDecays(t *testing.T) {
	var pacer accountPacer
	at := time.Unix(1_800_000_000, 0)
	if held, _ := noteTestRDAddDecline(t, &pacer, at, hashN(1)); held {
		t.Fatal("isolated decline started a hold")
	}
	for i, want := range defaultRDAddHoldSteps {
		at = at.Add(time.Second)
		held, until := noteTestRDAddDecline(t, &pacer, at, hashN(2+i))
		if !held || until.Sub(at) != want {
			t.Fatalf("hold = %v until %s, want %s", held, until.Sub(at), want)
		}
		at = until
	}
	if held, _ := noteTestRDAddDecline(t, &pacer, at.Add(rdAddDeclineRecentWindow+time.Second), hashN(5)); held {
		t.Fatal("decline history did not decay")
	}
}

// Two releases that are both blocked, asked in turn after each pause, do not
// keep the window open: neither repeat renews it or steps the pause up, and
// each becomes a release verdict once declined again after its own window.
func TestRealDebridAddDeclinesFinaliseRepeatedReleases(t *testing.T) {
	var pacer accountPacer
	t0 := time.Unix(1_800_000_000, 0)
	a, b, c := hashN(61), hashN(62), hashN(63)
	if held, _ := noteTestRDAddDecline(t, &pacer, t0, a); held {
		t.Fatal("isolated decline started a hold")
	}
	if held, _ := noteTestRDAddDecline(t, &pacer, t0.Add(time.Second), b); !held {
		t.Fatal("second release did not start a hold")
	}
	for at := t0.Add(10 * time.Minute); at.Before(t0.Add(rdAddDeclineRecentWindow)); at = at.Add(20 * time.Minute) {
		for _, h := range []string{a, b} {
			if held, until := noteTestRDAddDecline(t, &pacer, at, h); !held || !until.IsZero() {
				t.Fatalf("repeat at %s: held=%v until %s", at.Sub(t0), held, until)
			}
		}
	}
	end := t0.Add(rdAddDeclineRecentWindow + 2*time.Second)
	for _, h := range []string{a, b} {
		if held, _ := noteTestRDAddDecline(t, &pacer, end, h); held {
			t.Fatalf("%s not finalised after its own window", h[:4])
		}
	}
	if held, _ := noteTestRDAddDecline(t, &pacer, end, c); held {
		t.Fatal("repeats renewed the decline window")
	}
}

// More declined releases than the record's usual size, all asked again
// within their own window, are still recognised as repeats.
func TestRealDebridAddDeclineRecordKeepsOpenEntries(t *testing.T) {
	var pacer accountPacer
	t0 := time.Unix(1_800_000_000, 0)
	hashes := make([]string, rdAddDeclineRecords+1)
	for i := range hashes {
		hashes[i] = hashN(100 + i)
		noteTestRDAddDecline(t, &pacer, t0.Add(time.Duration(i)*time.Second), hashes[i])
	}
	at := t0.Add(time.Hour)
	for _, h := range hashes {
		if held, until := noteTestRDAddDecline(t, &pacer, at, h); !held || !until.IsZero() {
			t.Fatalf("repeat of %s: held=%v until %s", h[:4], held, until)
		}
	}
}

// Pruning old declines frees space without evicting a hash still in its window.
func TestRealDebridAddDeclineRecordPrunesExpiredEntries(t *testing.T) {
	var pacer accountPacer
	t0 := time.Unix(1_800_000_000, 0)
	for i := range rdAddDeclineRecords {
		noteTestRDAddDecline(t, &pacer, t0, hashN(200+i))
	}
	late := hashN(200 + rdAddDeclineRecords)
	at := t0.Add(rdAddDeclineRecentWindow + time.Hour)
	noteTestRDAddDecline(t, &pacer, at, late)
	if len(pacer.rdAdds.Declines) != 1 || pacer.rdAdds.Declines[0].Hash != late {
		t.Fatalf("retained %d records, want only the new decline", len(pacer.rdAdds.Declines))
	}
}

func TestRealDebridAddDeclineSaturationDoesNotExtendHold(t *testing.T) {
	var pacer accountPacer
	t0 := time.Unix(1_800_000_000, 0)
	for i := range rdAddDeclineRecordsMax {
		noteTestRDAddDecline(t, &pacer, t0, fmt.Sprintf("%040x", i+1))
	}
	until := pacer.rdAdds.Until
	for _, hash := range []string{"", fmt.Sprintf("%040x", rdAddDeclineRecordsMax+1), fmt.Sprintf("%040x", 1)} {
		held, next := noteTestRDAddDecline(t, &pacer, t0.Add(time.Hour), hash)
		if !held || !next.IsZero() || !pacer.rdAdds.Until.Equal(until) || len(pacer.rdAdds.Declines) != rdAddDeclineRecordsMax {
			t.Fatalf("decline at capacity changed the account hold or its records")
		}
	}
}

func noteTestRDAddDecline(t *testing.T, p *accountPacer, at time.Time, hash string) (bool, time.Time) {
	t.Helper()
	held, until, err := p.noteRDAddDecline(t.Context(), at, hash)
	if err != nil {
		t.Fatal(err)
	}
	return held, until
}

func TestFailoverSkipsAccountAfterProviderThrottle(t *testing.T) {
	pacer := &accountPacer{kind: config.DebridRealDebrid}
	ctx := core.WithDebridFailover(t.Context())
	calls := 0
	request := func(context.Context, apiRequest) (struct{}, error) {
		calls++
		return struct{}{}, ErrRateLimited
	}
	for range 2 {
		if _, err := pacedCall(ctx, pacer, apiRequest{}, false, request); !errors.Is(err, core.ErrDebridThrottled) {
			t.Fatalf("failover request = %v; want throttled", err)
		}
	}
	if calls != 1 {
		t.Fatalf("provider calls = %d; want only the original request", calls)
	}
}
