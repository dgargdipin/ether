package debrid

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// gatherInner streams its answer in batches and returns final, as an
// indexer fleet that de-duplicates after streaming does; it can report a
// missing indexer, share another search's complete indexer request
// (follower, marked as the indexer flight marks it: only its gather), take
// slow, answer controlled searches and rescue.
type gatherInner struct {
	fakeInner
	batches    [][]core.Release
	final      []core.Release
	incomplete bool
	follower   bool
	slow       time.Duration
	pending    bool
}

func (g *gatherInner) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	for _, b := range g.batches {
		if arrived != nil {
			arrived(slices.Clone(b))
		}
	}
	time.Sleep(g.slow)
	if g.incomplete {
		core.NoteSearchIncomplete(ctx)
	}
	if g.follower {
		core.SearchGatherFrom(ctx).MarkIncomplete()
	}
	return slices.Clone(g.final), nil
}

func (g *gatherInner) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return g.SearchWith(ctx, req, nil)
}

func (g *gatherInner) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return g.SearchWith(ctx, req, nil)
}

func (g *gatherInner) SearchWithOptions(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	rels, _ := g.SearchWith(ctx, req, nil)
	res := core.IndexerSearchResult{Releases: rels}
	if g.pending {
		res.Pending = []core.IndexerRef{{IndexerID: "slow"}}
	}
	if opts.ContinueSearch != nil {
		opts.ContinueSearch(func(context.Context) core.IndexerSearchResult {
			return core.IndexerSearchResult{Releases: slices.Clone(g.final)}
		})
	}
	return res, nil
}

func newFinishHarness(t *testing.T) (*harness, *fakeSearchHinter) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	t.Cleanup(core.ForgetPrivateHashes)
	hinter := searchOnlyHinter()
	h.svc.SetCacheHinter(hinter)
	return h, hinter
}

var finishReq = core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2001, IDs: core.IDs{TMDB: 7}}

// A standalone search asks once, when it completes, about its final
// answer: its streaming arrivals never ask.
func TestSearchFinishAsksOnceAtCompletion(t *testing.T) {
	h, hinter := newFinishHarness(t)
	inner := &gatherInner{
		batches: [][]core.Release{{hintRelease("r1", 1)}, {hintRelease("r2", 2)}},
		final:   []core.Release{hintRelease("r1", 1), hintRelease("r2", 2), hintRelease("r3", 3)},
	}
	var arrivals int
	if _, err := NewIndexer(inner, h.svc).SearchWith(purposeCtx(t), finishReq, func([]core.Release) { arrivals++ }); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if arrivals != 2 || len(calls) != 1 {
		t.Fatalf("%d arrivals, %d asks; want 2 arrivals and one ask", arrivals, len(calls))
	}
	if got := askedHashes(calls[0]); !slices.Equal(got, []string{hintHash(1), hintHash(2), hintHash(3)}) {
		t.Fatalf("asked %v", got)
	}
	if hinter.keys[0] == "" || !strings.Contains(hinter.keys[0], "movie") {
		t.Fatalf("title key %q", hinter.keys[0])
	}
}

// A query inside an enclosing search's gather only adds to it. A search
// that ran to its end asks about what it received even when an indexer did
// not answer; one that took another search's shared answer asks nothing.
func TestSearchFinishOwnerAndCompleteness(t *testing.T) {
	h, hinter := newFinishHarness(t)
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1)}}
	idx := NewIndexer(inner, h.svc)
	ctx, _, _ := core.WithSearchGather(purposeCtx(t))
	if _, err := idx.Search(ctx, finishReq); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 0 {
		t.Fatalf("an inner query asked %d times", n)
	}
	inner.incomplete = true
	ctx, coverage := core.WithSearchCoverage(purposeCtx(t))
	if _, err := idx.Search(ctx, finishReq); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 1 || !coverage.Incomplete() {
		t.Fatalf("a search missing an indexer asked %d times (coverage incomplete %v), want once", n, coverage.Incomplete())
	}
	inner.incomplete, inner.follower = false, true
	if _, err := idx.Search(purposeCtx(t), finishReq); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 1 {
		t.Fatalf("a search on a shared indexer answer asked (%d asks in all)", n)
	}
}

// A search slower than the early cache-check window leaves its coverage
// incomplete, so it is not cached as the fleet's answer, but it ran to its
// end and asks once about what it received.
func TestSearchFinishAsksAfterCacheCheckWindow(t *testing.T) {
	h, hinter := newFinishHarness(t)
	h.svc.db = nil
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1)}, slow: 9 * time.Second}
	idx := NewIndexer(inner, h.svc)
	synctest.Test(t, func(t *testing.T) {
		ctx, coverage := core.WithSearchCoverage(purposeCtx(t))
		if _, err := idx.SearchWith(ctx, finishReq, func([]core.Release) {}); err != nil {
			t.Fatal(err)
		}
		if !coverage.Incomplete() {
			t.Fatal("the expired cache-check window left the search complete")
		}
		h.svc.WaitSearchCacheHints()
		if n := len(hinter.searchCalls()); n != 1 {
			t.Fatalf("asked %d times after the window expired, want once", n)
		}
		h.svc.Close() // its workers started in the bubble
	})
}

// A completed controlled search asks once; a bounded one (early return or
// pending indexers) and its continuation polls never ask. Rescue asks as
// it completes.
func TestSearchFinishControlledAndRescue(t *testing.T) {
	h, hinter := newFinishHarness(t)
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1)}}
	idx := NewIndexer(inner, h.svc)
	var polls int
	opts := core.IndexerSearchOptions{FirstResults: true, ContinueSearch: func(snapshot func(context.Context) core.IndexerSearchResult) {
		snapshot(purposeCtx(t))
		polls++
	}}
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, opts); err != nil {
		t.Fatal(err)
	}
	inner.pending = true
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, core.IndexerSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 0 || polls != 1 {
		t.Fatalf("bounded searches and polls asked %d times (%d polls)", n, polls)
	}
	inner.pending = false
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, core.IndexerSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 1 {
		t.Fatalf("a completed controlled search asked %d times, want 1", n)
	}
	if _, err := idx.SearchRescue(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeRescue), finishReq); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 2 {
		t.Fatalf("rescue asked %d times in all, want 2", n)
	}
}

// An indexer without controlled fan-out answers SearchWithOptions with a
// plain search: a bounded request still asks nothing, an unbounded one asks
// once.
func TestSearchFinishPlainFallbackKeepsBounds(t *testing.T) {
	h, hinter := newFinishHarness(t)
	idx := NewIndexer(&fakeInner{results: []core.Release{hintRelease("r1", 1)}}, h.svc)
	for _, opts := range []core.IndexerSearchOptions{{FirstResults: true}, {MinResults: 1}, {WaitTimeout: time.Second}} {
		if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, opts); err != nil {
			t.Fatal(err)
		}
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 0 {
		t.Fatalf("bounded plain searches asked %d times", n)
	}
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, core.IndexerSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != 1 {
		t.Fatalf("an unbounded plain search asked %d times, want once", n)
	}
}

// Playback, detail, console and rescue searches ask; warm-up and
// availability searches only with a quota-bearing background budget, not
// with none, a nil one or a hook that approves everything; feed polls,
// caps, tests and untagged searches never do.
func TestSearchFinishPurposes(t *testing.T) {
	approve := func(context.Context, string, string, int64) error { return nil }
	budgets := map[string]func(context.Context) context.Context{
		"none":    func(ctx context.Context) context.Context { return ctx },
		"quota":   func(ctx context.Context) context.Context { return core.WithQuotaBudget(ctx, approve) },
		"approve": func(ctx context.Context) context.Context { return core.WithBackgroundBudget(ctx, approve) },
		"nil":     func(ctx context.Context) context.Context { return core.WithQuotaBudget(ctx, nil) },
	}
	for _, tc := range []struct {
		purpose string
		budget  string
		ask     bool
	}{
		{core.IndexerPurposePlayback, "none", true},
		{core.IndexerPurposeDetail, "none", true},
		{core.IndexerPurposeConsole, "none", true},
		{core.IndexerPurposeRescue, "none", true},
		{core.IndexerPurposeWarmup, "none", false},
		{core.IndexerPurposeWarmup, "approve", false},
		{core.IndexerPurposeWarmup, "nil", false},
		{core.IndexerPurposeWarmup, "quota", true},
		{core.IndexerPurposeAvailability, "none", false},
		{core.IndexerPurposeAvailability, "approve", false},
		{core.IndexerPurposeAvailability, "quota", true},
		{core.IndexerPurposeFeed, "quota", false},
		{core.IndexerPurposeCaps, "none", false},
		{core.IndexerPurposeTest, "none", false},
		{core.IndexerPurposeOther, "none", false},
	} {
		h, hinter := newFinishHarness(t)
		ctx := core.WithIndexerPurpose(t.Context(), tc.purpose)
		if tc.purpose == core.IndexerPurposeOther {
			ctx = t.Context()
		}
		ctx = budgets[tc.budget](ctx)
		if _, err := NewIndexer(&gatherInner{final: []core.Release{hintRelease("r1", 1)}}, h.svc).Search(ctx, finishReq); err != nil {
			t.Fatal(err)
		}
		h.svc.WaitSearchCacheHints()
		if asked := len(hinter.searchCalls()) > 0; asked != tc.ask {
			t.Errorf("%s (budget %s): asked %v, want %v", tc.purpose, tc.budget, asked, tc.ask)
		}
	}
}

// The search never waits for the ask: it returns while the plugin is still
// blocked, ranked with the hints already known, and a hint that arrives
// later ranks on the next read. Close cancels a running ask and returns
// only once the plugin has exited, and what it says after that is
// discarded.
func TestSearchFinishDoesNotWait(t *testing.T) {
	h, hinter := newFinishHarness(t)
	entered, release, exited := make(chan struct{}, 4), make(chan struct{}), make(chan struct{}, 4)
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, found func(map[string][]string)) {
		defer func() { exited <- struct{}{} }()
		entered <- struct{}{}
		select {
		case <-release:
			found(map[string][]string{hintHash(2): {config.DebridRealDebrid}})
		case <-ctx.Done():
			found(map[string][]string{hintHash(1): {config.DebridRealDebrid}})
		}
	}
	idx := NewIndexer(&gatherInner{final: []core.Release{hintRelease("r1", 1), hintRelease("r2", 2)}}, h.svc)
	ids := func(rels []core.Release) []string {
		var out []string
		for _, r := range rels {
			out = append(out, r.ID)
		}
		return out
	}
	got, err := idx.Search(purposeCtx(t), finishReq)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	select {
	case <-exited:
		t.Fatal("the plugin returned before it was released")
	default:
	}
	if !slices.Equal(ids(got), []string{"r1", "r2"}) {
		t.Fatalf("ranked %v while the ask was running, want the order known before it", ids(got))
	}
	close(release)
	h.svc.WaitSearchCacheHints()
	<-exited
	if got, err = idx.Search(purposeCtx(t), finishReq); err != nil || !slices.Equal(ids(got), []string{"r2", "r1"}) {
		t.Fatalf("next read ranked %v (%v), want the hinted torrent first", ids(got), err)
	}
	h.svc.WaitSearchCacheHints()
	<-entered
	<-exited

	release = make(chan struct{}) // never released
	if _, err := idx.Search(purposeCtx(t), core.SearchRequest{Type: core.TypeMovie, Title: "Other", Year: 2002}); err != nil {
		t.Fatal(err)
	}
	<-entered
	h.svc.Close()
	select {
	case <-exited:
	default:
		t.Fatal("Close returned before the plugin exited")
	}
	if h.svc.KnownCached(hintHash(1)) {
		t.Fatal("an answer after Close was recorded")
	}
	h.svc.Close() // again
}

// At most searchHintWorkers asks run and searchHintQueue wait; one more is
// dropped before the plugin side sees it, so nothing is claimed for its
// title, and a later search asks about it. An ask for a title already
// queued or running is dropped the same way.
func TestSearchFinishQueueFullDropsAsk(t *testing.T) {
	h, hinter := newFinishHarness(t)
	entered, release := make(chan struct{}, searchHintWorkers+searchHintQueue+1), make(chan struct{})
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, _ func(map[string][]string)) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	rels := []core.Release{hintRelease("r1", 1)}
	for i := range searchHintWorkers {
		h.svc.AskSearchCacheHints(purposeCtx(t), rels, fmt.Sprint("running:", i))
	}
	for range searchHintWorkers {
		<-entered
	}
	for i := range searchHintQueue {
		h.svc.AskSearchCacheHints(purposeCtx(t), rels, fmt.Sprint("queued:", i))
	}
	h.svc.AskSearchCacheHints(purposeCtx(t), rels, "queued:0") // already queued
	h.svc.AskSearchCacheHints(purposeCtx(t), rels, "dropped")
	close(release)
	h.svc.WaitSearchCacheHints()
	hinter.searchMu.Lock()
	keys := slices.Clone(hinter.keys)
	hinter.searchMu.Unlock()
	if len(keys) != searchHintWorkers+searchHintQueue || slices.Contains(keys, "dropped") {
		t.Fatalf("asked about %v, want the %d running and queued titles only", keys, searchHintWorkers+searchHintQueue)
	}
	h.svc.AskSearchCacheHints(purposeCtx(t), rels, "dropped")
	h.svc.WaitSearchCacheHints()
	if n := len(hinter.searchCalls()); n != searchHintWorkers+searchHintQueue+1 {
		t.Fatalf("the dropped title was not asked about later (%d asks)", n)
	}
}

// The ask runs on the service's context with the search's purpose and its
// quota budget (a warm-up still pays for each plugin it asks), within the
// ask's 2 s, and the caller's cancellation does not reach it.
func TestSearchFinishJobKeepsPurposeAndBudget(t *testing.T) {
	h, hinter := newFinishHarness(t)
	var spent []string
	budget := func(_ context.Context, resource, source string, n int64) error {
		spent = append(spent, fmt.Sprint(resource, ":", source, ":", n))
		return nil
	}
	var purpose string
	var quota bool
	var left time.Duration
	var cancelled error
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, _ func(map[string][]string)) {
		purpose, quota, cancelled = core.IndexerPurpose(ctx), core.HasQuotaBudget(ctx), ctx.Err()
		if dl, ok := ctx.Deadline(); ok {
			left = time.Until(dl)
		}
		_ = core.SpendBackground(ctx, "debrid", "p", 1)
	}
	ctx, cancel := context.WithCancel(core.WithQuotaBudget(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup), budget))
	if _, err := NewIndexer(&gatherInner{final: []core.Release{hintRelease("r1", 1)}}, h.svc).Search(ctx, finishReq); err != nil {
		t.Fatal(err)
	}
	cancel()
	h.svc.WaitSearchCacheHints()
	if len(hinter.searchCalls()) != 1 || purpose != core.IndexerPurposeWarmup || !quota || cancelled != nil {
		t.Fatalf("asked %d times with purpose %q, quota budget %v, err %v", len(hinter.searchCalls()), purpose, quota, cancelled)
	}
	if left <= 0 || left > searchCacheHintDeadline {
		t.Fatalf("the ask had %v, want at most %v", left, searchCacheHintDeadline)
	}
	if fmt.Sprint(spent) != "[debrid:p:1]" {
		t.Fatalf("spent %v, want one debrid unit from the search's budget", spent)
	}
}

// packInner answers an episode search with episode and a season-pack
// search with packs.
type packInner struct {
	fakeInner
	episode, packs []core.Release
}

func (p *packInner) Search(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
	if req.Episode == 0 {
		return slices.Clone(p.packs), nil
	}
	return slices.Clone(p.episode), nil
}

// A private copy the search drops keeps its hash out of the ask although a
// public copy of it stays in the results: here a cached season pack that
// shares its release id replaces it.
func TestSearchFinishDroppedPrivateCopyNotAsked(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid, config.DebridTorBox)
	hinter := searchOnlyHinter()
	h.svc.SetCacheHinter(hinter)
	tb := h.provs["torbox-1"]
	tb.bulk = true
	tb.cached[hintHash(3)] = true
	private := hintRelease("x", 1)
	private.Private = true
	pack := hintRelease("x", 3)
	pack.Info.FullSeason = true
	inner := &packInner{episode: []core.Release{private, hintRelease("y", 1), hintRelease("z", 2)}, packs: []core.Release{pack}}
	req := core.SearchRequest{Type: core.TypeEpisode, Title: "Show", Season: 1, Episode: 2, IDs: core.IDs{TMDB: 7}}
	got, err := NewIndexer(inner, h.svc).Search(purposeCtx(t), req)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(got, func(r core.Release) bool { return r.Private }) || !slices.ContainsFunc(got, func(r core.Release) bool { return r.ID == "y" }) {
		t.Fatalf("results %v, want the private copy replaced and its public copy kept", got)
	}
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != 1 || slices.Contains(askedHashes(calls[0]), hintHash(1)) || !slices.Contains(askedHashes(calls[0]), hintHash(2)) {
		t.Fatalf("asked %v, want hash 2 and never hash 1", calls)
	}
}

// A private season pack dropped because its release id is already taken
// keeps its hash out of the ask, from an inner indexer that records
// nothing itself.
func TestSearchFinishDroppedPrivatePackNotAsked(t *testing.T) {
	h, hinter := newFinishHarness(t)
	pack := hintRelease("x", 1)
	pack.Private, pack.Info.FullSeason = true, true
	inner := &packInner{episode: []core.Release{hintRelease("x", 3), hintRelease("y", 1)}, packs: []core.Release{pack}}
	req := core.SearchRequest{Type: core.TypeEpisode, Title: "Show", Season: 1, Episode: 2, IDs: core.IDs{TMDB: 7}}
	got, err := NewIndexer(inner, h.svc).Search(purposeCtx(t), req)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(got, func(r core.Release) bool { return r.Private }) {
		t.Fatalf("results %v, want the private pack dropped", got)
	}
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != 1 || !slices.Equal(askedHashes(calls[0]), []string{hintHash(3)}) {
		t.Fatalf("asked %v, want only hash 3", calls)
	}
}

// A private copy learned while an ask waits in the queue keeps its hash
// out when the ask runs.
func TestSearchFinishQueuedAskRechecksPrivate(t *testing.T) {
	h, hinter := newFinishHarness(t)
	entered, release := make(chan struct{}, searchHintWorkers+1), make(chan struct{})
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, _ func(map[string][]string)) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	for i := range searchHintWorkers {
		h.svc.AskSearchCacheHints(purposeCtx(t), []core.Release{hintRelease("r1", 1)}, fmt.Sprint("running:", i))
	}
	for range searchHintWorkers {
		<-entered
	}
	h.svc.AskSearchCacheHints(purposeCtx(t), []core.Release{hintRelease("r5", 5), hintRelease("r6", 6)}, "queued")
	core.NotePrivateHashes(t.Context(), []string{strings.ToUpper(hintHash(5))}) // the search's detached primary learns it
	close(release)
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != searchHintWorkers+1 || !slices.Equal(askedHashes(calls[searchHintWorkers]), []string{hintHash(6)}) {
		t.Fatalf("asked %v, want hash 6 alone from the queued ask", calls)
	}
}

// Concurrent Close calls all return only after the running ask's plugin
// call returned, even one that ignores cancellation; queued asks are
// dropped and released at once.
func TestSearchFinishCloseJoinsEveryCaller(t *testing.T) {
	h, hinter := newFinishHarness(t)
	entered, cancelled, release := make(chan struct{}, searchHintWorkers), make(chan struct{}, searchHintWorkers), make(chan struct{})
	var exited sync.WaitGroup
	exited.Add(searchHintWorkers)
	var done atomic.Int32
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, _ func(map[string][]string)) {
		entered <- struct{}{}
		<-ctx.Done()
		cancelled <- struct{}{}
		<-release // ignores the cancellation until released
		done.Add(1)
		exited.Done()
	}
	for i := range searchHintWorkers {
		h.svc.AskSearchCacheHints(purposeCtx(t), []core.Release{hintRelease("r1", 1)}, fmt.Sprint("running:", i))
	}
	for range searchHintWorkers {
		<-entered
	}
	h.svc.AskSearchCacheHints(purposeCtx(t), []core.Release{hintRelease("r2", 2)}, "queued")
	first, second := make(chan int32, 1), make(chan int32, 1)
	go func() { h.svc.Close(); first <- done.Load() }()
	<-cancelled // the first Close has closed the runner and cancelled the asks
	go func() { h.svc.Close(); second <- done.Load() }()
	r := &h.svc.hintJobs
	r.mu.Lock()
	queued, keys := len(r.jobs), len(r.keys)
	r.mu.Unlock()
	close(release)
	exited.Wait()
	if a, b := <-first, <-second; a != searchHintWorkers || b != searchHintWorkers {
		t.Fatalf("Close returned after %d and %d of %d plugin calls ended", a, b, searchHintWorkers)
	}
	if queued != 0 || keys != searchHintWorkers {
		t.Fatalf("after Close %d asks stayed queued and %d titles held, want 0 queued and only the running ones", queued, keys)
	}
	if n := len(hinter.searchCalls()); n != searchHintWorkers {
		t.Fatalf("%d asks ran, want only the running ones", n)
	}
}

// Play's ask marks private a hash this process saw a private copy of,
// although the shortlist holds only a public copy.
func TestCacheHintsPlayMarksSeenPrivate(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	hinter := &fakeHinter{}
	h.svc.SetCacheHinter(hinter)
	core.NotePrivate(t.Context(), []core.Release{{Protocol: core.ProtocolTorrent, InfoHash: hintHash(2), Private: true}})
	NewIndexer(&fakeInner{}, h.svc).askCacheHints(playCtx(t), []core.Release{hintRelease("r1", 1), hintRelease("r2", 2)})
	calls := hinter.calls()
	if len(calls) != 1 || len(calls[0]) != 2 || calls[0][0].Private || !calls[0][1].Private {
		t.Fatalf("asked %+v, want hash 2 marked private", calls)
	}
}

// A hash learned private while the ask reads the accounts is not sent: the
// last check runs right before the plugins are called.
func TestSearchFinishPrivateLearnedDuringAccountReadNotSent(t *testing.T) {
	h, hinter := newFinishHarness(t)
	h.svc.hintsReadHook = func() {
		core.NotePrivateHashes(context.Background(), []string{hintHash(5)}) // another search learns it meanwhile
	}
	h.svc.AskSearchCacheHints(purposeCtx(t), []core.Release{hintRelease("r5", 5), hintRelease("r6", 6)}, "race")
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != 1 || !slices.Equal(askedHashes(calls[0]), []string{hintHash(6)}) {
		t.Fatalf("asked %v, want hash 6 alone", calls)
	}
}
