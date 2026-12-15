package resolver

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// slowFleetIndexer is a two-source fleet: "fast" answers at once, "slow"
// (an add-on) after slowAfter. Each reports its status as the Manager does.
type slowFleetIndexer struct {
	fakeIndexer
	slowAfter time.Duration

	rowsMu   sync.Mutex
	fastRows []core.Release
	slowRows []core.Release
}

func (f *slowFleetIndexer) setRows(fast, slow []core.Release) {
	f.rowsMu.Lock()
	f.fastRows, f.slowRows = fast, slow
	f.rowsMu.Unlock()
}

func (f *slowFleetIndexer) EnabledIndexers() []core.IndexerSearchStatus {
	return []core.IndexerSearchStatus{
		{IndexerID: "fast", Indexer: "Fast", Kind: "torznab"},
		{IndexerID: "slow", Indexer: "Slow add-on", Kind: "stremio"},
	}
}

func (f *slowFleetIndexer) EnabledIndexerStatuses(string) []core.IndexerSearchStatus { return nil }

func (f *slowFleetIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return f.SearchWith(ctx, req, nil)
}

func (f *slowFleetIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	f.rowsMu.Lock()
	fast, slow := f.fastRows, f.slowRows
	f.rowsMu.Unlock()
	if arrived != nil {
		arrived(fast)
	}
	core.ObserveIndexerStatus(ctx, core.IndexerSearchStatus{IndexerID: "fast", Indexer: "Fast", Status: core.IndexerStatusAnswered, Results: len(fast)})
	select {
	case <-time.After(f.slowAfter):
	case <-ctx.Done():
		core.ObserveIndexerStatus(ctx, core.IndexerSearchStatus{IndexerID: "slow", Indexer: "Slow add-on", Status: core.IndexerStatusError})
		return nil, ctx.Err()
	}
	if arrived != nil && len(slow) > 0 {
		arrived(slow)
	}
	core.ObserveIndexerStatus(ctx, core.IndexerSearchStatus{IndexerID: "slow", Indexer: "Slow add-on", Status: core.IndexerStatusAnswered, Results: len(slow)})
	return append(append([]core.Release(nil), fast...), slow...), nil
}

func fleetRelease(source, id, group string) core.Release {
	r := rel(id, "The.Signal.1999.1080p.BluRay.x264-"+group, 6000)
	r.IndexerID = source
	return r
}

func (s *Service) setSourceWait(id string, st sourceWaitState) {
	s.sourceWaitMu.Lock()
	defer s.sourceWaitMu.Unlock()
	if s.sourceWait == nil {
		s.sourceWait = map[string]sourceWaitState{}
	}
	s.sourceWait[id] = st
}

func (s *Service) clearSearchCache() {
	s.mu.Lock()
	clear(s.searchCache)
	s.mu.Unlock()
}

func TestSourceWaitStreakCountsAndResets(t *testing.T) {
	db := openTestDB(t)
	s := New(nil, nil, db, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	late := []sourceOutcome{{id: "slow", name: "Slow add-on", late: true}, {id: "fast", name: "Fast", useful: true}}
	for i := 1; i < sourceWaitSkipAfter; i++ {
		s.recordSourceOutcomes(ctx, late)
		if st := s.sourceWaitFor("slow"); st.streak != i || st.notWaited {
			t.Fatalf("after %d useless plays: %+v", i, st)
		}
		if s.notWaitedSources()["slow"] {
			t.Fatalf("Play stopped waiting after %d useless plays", i)
		}
	}
	// A useless answer that was not late neither counts nor resets.
	s.recordSourceOutcomes(ctx, []sourceOutcome{{id: "slow"}})
	if st := s.sourceWaitFor("slow"); st.streak != sourceWaitSkipAfter-1 || st.notWaited {
		t.Fatalf("an on-time useless answer changed the streak: %+v", st)
	}
	s.recordSourceOutcomes(ctx, late)
	if st := s.sourceWaitFor("slow"); st.streak != sourceWaitSkipAfter || !st.notWaited || !s.notWaitedSources()["slow"] {
		t.Fatalf("after %d useless plays: %+v", sourceWaitSkipAfter, st)
	}
	if st := s.sourceWaitFor("fast"); st != (sourceWaitState{}) {
		t.Fatalf("a useful source got a streak: %+v", st)
	}

	// The state survives a restart.
	reloaded := New(nil, nil, db, testCfg(), Options{})
	t.Cleanup(func() { _ = reloaded.Close() })
	if st := reloaded.sourceWaitFor("slow"); st.streak != sourceWaitSkipAfter || !st.notWaited {
		t.Fatalf("persisted state: %+v", st)
	}

	// One useful answer resets it immediately, in memory and on disk.
	s.recordSourceOutcomes(ctx, []sourceOutcome{{id: "slow", useful: true}})
	if st := s.sourceWaitFor("slow"); st != (sourceWaitState{}) || s.notWaitedSources()["slow"] {
		t.Fatalf("useful answer did not reset: %+v", st)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_source_wait`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("reset not persisted: rows=%d err=%v", rows, err)
	}
}

func TestSourceAnswersJudgeLatenessAndNewznabHits(t *testing.T) {
	s := New(nil, nil, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := matrixTitle()
	prep := newSearchPreparation(t.Context(), s, core.ResolveRequest{Title: title, Client: webCaps()}, searchRequestFor(title), SelectProfile(testCfg().Quality, webCaps(), nil), "", false)
	t.Cleanup(prep.close)
	start := time.Now()
	round := &sourceRound{svc: s, started: start, notWaited: map[string]bool{}, sources: map[string]roundSource{
		"fast":     {name: "Fast", kind: "stremio", status: core.IndexerStatusAnswered, results: 1, at: start},
		"slow":     {name: "Slow add-on", kind: "stremio", status: core.IndexerStatusAnswered, results: 1, at: start.Add(3 * time.Second)},
		"near":     {name: "Near", kind: "stremio", status: core.IndexerStatusAnswered, at: start.Add(100 * time.Millisecond)},
		"usenet":   {name: "Usenet", kind: "newznab", status: core.IndexerStatusAnswered, results: 4, at: start.Add(4 * time.Second)},
		"skipped":  {name: "Skipped", kind: "stremio", status: core.IndexerStatusSkipped},
		"timedout": {name: "Timed out", kind: "addon", status: core.IndexerStatusTimedOut, at: start.Add(5 * time.Second)},
	}}
	req := searchRequestFor(title)
	rows := s.normalizeSearchResults(req, []core.Release{fleetRelease("fast", "f1", "GROUP")})
	if ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(t.Context()), prep.req, req, prep.profile, rows, nil, "", false); err != nil || len(ranked) == 0 {
		t.Fatalf("fixture row is not a candidate: %d %v", len(ranked), err)
	}
	for i := 1; i < sourceWaitSkipAfter; i++ {
		prep.noteSourceAnswers(t.Context(), round, req, rows, false)
	}
	if st := s.sourceWaitFor("slow"); st.streak != sourceWaitSkipAfter-1 || st.notWaited {
		t.Fatalf("slow useless source: %+v", st)
	}
	if st := s.sourceWaitFor("timedout"); st.streak != sourceWaitSkipAfter-1 {
		t.Fatalf("timed-out source: %+v", st)
	}
	for _, id := range []string{"fast", "near", "usenet", "skipped"} {
		if st := s.sourceWaitFor(id); st != (sourceWaitState{}) {
			t.Fatalf("%s got a streak: %+v", id, st)
		}
	}
	// A search the playback cutoff shortened proves nothing.
	prep.noteSourceAnswers(t.Context(), round, req, rows, true)
	if st := s.sourceWaitFor("slow"); st.streak != sourceWaitSkipAfter-1 {
		t.Fatalf("cut-off search counted: %+v", st)
	}
	prep.noteSourceAnswers(t.Context(), round, req, rows, false)
	if !s.notWaitedSources()["slow"] {
		t.Fatal("slow useless source still waited for")
	}
	// Its playable row resets it, even when it answered last.
	rows = append(rows, s.normalizeSearchResults(req, []core.Release{fleetRelease("slow", "s1", "OTHER")})...)
	prep.noteSourceAnswers(t.Context(), round, req, rows, false)
	if st := s.sourceWaitFor("slow"); st != (sourceWaitState{}) {
		t.Fatalf("playable row did not reset: %+v", st)
	}
}

func TestUnwaitedResultsNeedsSomethingToPlay(t *testing.T) {
	s := New(nil, nil, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := matrixTitle()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	prep := newSearchPreparation(ctx, s, core.ResolveRequest{Title: title, Client: webCaps()}, searchRequestFor(title), SelectProfile(testCfg().Quality, webCaps(), nil), "", false)
	t.Cleanup(prep.close)
	answered := time.Now().Add(-time.Second)
	round := &sourceRound{svc: s, started: answered, lastWaited: answered, notWaited: map[string]bool{"slow": true}, sources: map[string]roundSource{
		"fast": {name: "Fast", status: core.IndexerStatusAnswered, at: answered},
		"slow": {name: "Slow add-on"},
		"mid":  {name: "Mid"},
	}}
	prep.arrived([]core.Release{fleetRelease("fast", "f1", "GROUP")})
	prep.first = time.Now().Add(-time.Second)
	if got := prep.unwaitedResults(ctx, round); len(got) != 0 {
		t.Fatalf("stopped waiting while a waited-for source was pending: %v", got)
	}
	round.observe(core.IndexerSearchStatus{IndexerID: "mid", Status: core.IndexerStatusAnswered})
	if got := prep.unwaitedResults(ctx, round); len(got) != 0 {
		t.Fatalf("stopped waiting before the last answer settled: %v", got)
	}
	round.mu.Lock()
	round.lastWaited = time.Now().Add(-sourceWaitSettle)
	round.mu.Unlock()
	if got := prep.unwaitedResults(core.WithUnattendedSearch(ctx), round); len(got) != 0 {
		t.Fatalf("speculative work stopped waiting: %v", got)
	}
	if got := prep.unwaitedResults(ctx, round); len(got) != 1 || got[0].ID != "f1" {
		t.Fatalf("Play kept waiting on a source that adds nothing: %v", got)
	}

	// Nothing to play from the others: wait, the slow source may have it.
	empty := newSearchPreparation(ctx, s, core.ResolveRequest{Title: title, Client: webCaps()}, searchRequestFor(title), SelectProfile(testCfg().Quality, webCaps(), nil), "", false)
	t.Cleanup(empty.close)
	junk := rel("junk", "Unrelated.Concert.2011.Sample.480p.x264-NONE", 50)
	junk.IndexerID = "fast"
	empty.mu.Lock()
	empty.all, empty.seen["junk"], empty.first = []core.Release{junk}, true, time.Now().Add(-time.Second)
	empty.mu.Unlock()
	if got := empty.unwaitedResults(ctx, round); len(got) != 0 {
		t.Fatalf("stopped waiting with nothing playable: %v", got)
	}
}

func TestSourceRoundIsRaceSafe(t *testing.T) {
	s := New(nil, nil, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := matrixTitle()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	prep := newSearchPreparation(ctx, s, core.ResolveRequest{Title: title, Client: webCaps()}, searchRequestFor(title), SelectProfile(testCfg().Quality, webCaps(), nil), "", false)
	t.Cleanup(prep.close)
	prep.arrived([]core.Release{fleetRelease("fast", "f1", "GROUP")})
	prep.first = time.Now().Add(-time.Second)
	round := &sourceRound{svc: s, started: time.Now(), notWaited: map[string]bool{"slow": true}, sources: map[string]roundSource{}}
	for i := range 16 {
		round.sources[fmt.Sprintf("s%d", i)] = roundSource{name: fmt.Sprintf("Source %d", i)}
	}
	round.sources["slow"] = roundSource{name: "Slow add-on"}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			round.observe(core.IndexerSearchStatus{IndexerID: fmt.Sprintf("s%d", i), Status: core.IndexerStatusAnswered})
		}()
		go func() {
			defer wg.Done()
			_ = prep.unwaitedResults(ctx, round)
		}()
		go func() {
			defer wg.Done()
			s.recordSourceOutcomes(ctx, []sourceOutcome{{id: "slow", late: true}, {id: fmt.Sprintf("s%d", i), useful: i%2 == 0}})
			_ = s.notWaitedSources()
		}()
	}
	wg.Wait()
	round.observe(core.IndexerSearchStatus{IndexerID: "slow", Status: core.IndexerStatusAnswered})
	if st := s.sourceWaitFor("slow"); st.streak != 16 || !st.notWaited {
		t.Fatalf("concurrent streak: %+v", st)
	}
}

// Play waits for a slow add-on until it has added nothing playable to
// sourceWaitSkipAfter Plays in a row; then the next Play starts on the other
// sources' answer while the slow source keeps searching into the cache, and
// its first playable row makes Play wait for it again.
func TestPlayStopsWaitingForSlowUselessSourceAfterStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idx := &slowFleetIndexer{slowAfter: 2 * time.Second}
		s := New(idx, slowHealth{cost: 2500 * time.Millisecond}, nil, testCfg(), Options{})
		t.Cleanup(func() { _ = s.Close() })
		s.setSourceWait("slow", sourceWaitState{streak: sourceWaitSkipAfter - 1})
		play := func(fastID string) Trace {
			t.Helper()
			s.clearSearchCache()
			ctx := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
			got, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
			if err != nil || got.Release.ID != fastID {
				t.Fatalf("play: %+v %v", got.Release.ID, err)
			}
			return s.Traces()[0]
		}

		// Fifth useless Play: still waits for the slow source.
		idx.setRows([]core.Release{fleetRelease("fast", "fast1", "ONE")}, nil)
		tr := play("fast1")
		if len(tr.Discovery) != 1 || tr.Discovery[0].Path != "live-complete" || tr.SearchDuration < 2*time.Second {
			t.Fatalf("Play did not wait before the streak was reached: %+v %s", tr.Discovery, tr.SearchDuration)
		}
		synctest.Wait()
		if st := s.sourceWaitFor("slow"); st.streak != sourceWaitSkipAfter || !st.notWaited {
			t.Fatalf("after %d useless plays: %+v", sourceWaitSkipAfter, st)
		}

		// Next Play starts without it. This time the slow source has a
		// playable release: it still lands in the cache and resets it.
		idx.setRows([]core.Release{fleetRelease("fast", "fast2", "TWO")}, []core.Release{fleetRelease("slow", "slow2", "SLOW")})
		tr = play("fast2")
		if len(tr.Discovery) != 1 || tr.Discovery[0].Path != "live-early" || tr.SearchDuration >= 2*time.Second {
			t.Fatalf("Play still waited for the slow source: %+v %s", tr.Discovery, tr.SearchDuration)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		entry, ok := s.searchEntryFor(searchRequestFor(matrixTitle()))
		if !ok || entry.incomplete || len(entry.results) != 2 {
			t.Fatalf("late rows not cached: hit=%t incomplete=%t results=%d", ok, entry.incomplete, len(entry.results))
		}
		if st := s.sourceWaitFor("slow"); st != (sourceWaitState{}) {
			t.Fatalf("playable late row did not reset the source: %+v", st)
		}

		// Waited for again.
		idx.setRows([]core.Release{fleetRelease("fast", "fast3", "THREE")}, nil)
		tr = play("fast3")
		if tr.Discovery[0].Path != "live-complete" || tr.SearchDuration < 2*time.Second {
			t.Fatalf("Play did not wait for a reset source: %+v %s", tr.Discovery, tr.SearchDuration)
		}
	})
}
