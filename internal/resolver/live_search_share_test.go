package resolver

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type gatedStreamingPlayIndexer struct {
	fakeIndexer
	started   chan context.Context
	batch1    []core.Release
	batch2    []core.Release
	sendBatch chan struct{}
	release   chan struct{}
	canceled  chan struct{}
	searches  atomic.Int32
}

func (i *gatedStreamingPlayIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return i.SearchWith(ctx, req, nil)
}

func (i *gatedStreamingPlayIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	i.searches.Add(1)
	if i.started != nil {
		i.started <- ctx
	}
	if i.sendBatch != nil {
		select {
		case <-i.sendBatch:
			if arrived != nil && len(i.batch1) > 0 {
				arrived(slices.Clone(i.batch1))
			}
		case <-ctx.Done():
			if i.canceled != nil {
				select {
				case i.canceled <- struct{}{}:
				default:
				}
			}
			return nil, ctx.Err()
		}
	} else if arrived != nil && len(i.batch1) > 0 {
		arrived(slices.Clone(i.batch1))
	}
	if i.release != nil {
		select {
		case <-i.release:
		case <-ctx.Done():
			if i.canceled != nil {
				select {
				case i.canceled <- struct{}{}:
				default:
				}
			}
			return nil, ctx.Err()
		}
	}
	if arrived != nil && len(i.batch2) > 0 {
		arrived(slices.Clone(i.batch2))
	}
	return slices.Concat(i.batch1, i.batch2), nil
}

func TestRefillSearchCacheForgetDoesNotDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idx := &refillIndexer{
			started: make(chan refillSearch, 4),
			release: make(chan struct{}),
			results: variantReleases(),
		}
		svc := New(idx, nil, nil, testCfg(), Options{})
		defer svc.Close()

		title := refillEpisode(5)
		done := svc.RefillSearchCache(title)
		<-idx.started

		// Forget retires the in-flight refill entry from s.refills while the
		// goroutine is still blocked in Search.
		svc.Forget(t.Context(), title)
		close(idx.release)
		<-done

		// Re-acquiring s.bgMu must succeed immediately; before the fix the
		// retired-refill early return leaked s.bgMu and deadlocked here.
		idx.release = nil
		done2 := svc.RefillSearchCache(title)
		if done2 == nil {
			t.Fatal("expected second refill after Forget to be admitted")
		}
		<-idx.started
		<-done2
	})
}

func TestCancelledFirstViewerDoesNotKillJoinedSecondViewer(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			idx := &refillIndexer{
				started:  make(chan refillSearch, 2),
				release:  make(chan struct{}),
				canceled: make(chan struct{}, 2),
				results:  variantReleases(),
			}
			svc := New(idx, nil, nil, testCfg(), Options{})
			defer svc.Close()

			title := refillEpisode(5)
			req := searchRequestFor(title)
			ctx1, cancel1 := context.WithCancel(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
			ctx2 := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

			prep1 := newSearchPreparation(ctx1, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, req, core.QualityProfile{}, "", false)
			prep1.shareSearch = true
			defer prep1.close()
			prep2 := newSearchPreparation(ctx2, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, req, core.QualityProfile{}, "", false)
			prep2.shareSearch = true
			defer prep2.close()

			err1 := make(chan error, 1)
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx1, searchPreparationKey{}, prep1), req, true)
				err1 <- err
			}()
			call := <-idx.started

			type res2 struct {
				n   int
				err error
			}
			out2 := make(chan res2, 1)
			go func() {
				r, _, err := svc.searchCached(context.WithValue(ctx2, searchPreparationKey{}, prep2), req, true)
				out2 <- res2{len(r), err}
			}()
			synctest.Wait()
			if got := idx.searches.Load(); got != 1 {
				t.Fatalf("joined follower started %d searches, want 1", got)
			}

			// Cancel Viewer 1: it must return immediately without cancelling
			// the underlying indexer search shared with Viewer 2.
			cancel1()
			synctest.Wait()
			if err := <-err1; err != context.Canceled {
				t.Fatalf("leader err = %v, want context.Canceled", err)
			}
			if call.ctx.Err() != nil {
				t.Fatalf("cancelling leader aborted joined follower's search: %v", call.ctx.Err())
			}

			close(idx.release)
			got2 := <-out2
			if got2.err != nil || got2.n != len(idx.results) {
				t.Fatalf("follower got %d results, err = %v; want %d, nil", got2.n, got2.err, len(idx.results))
			}
		})
	})

	t.Run("streaming", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r1 := rel("fast", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
			idx := &gatedStreamingPlayIndexer{
				started:   make(chan context.Context, 2),
				sendBatch: make(chan struct{}),
				release:   make(chan struct{}),
				canceled:  make(chan struct{}, 2),
				batch1:    []core.Release{r1},
			}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()

			title := matrixTitle()
			req := searchRequestFor(title)
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			ctx1, cancel1 := context.WithCancel(core.WithPlaybackProbe(ctx))
			ctx2 := core.WithExplicitPlay(ctx)

			prep1 := newSearchPreparation(ctx1, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, req, core.QualityProfile{}, "", false)
			prep1.shareSearch = true
			defer prep1.close()
			prep2 := newSearchPreparation(ctx2, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, req, core.QualityProfile{}, "", false)
			prep2.shareSearch = true
			defer prep2.close()

			err1 := make(chan error, 1)
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx1, searchPreparationKey{}, prep1), req, true)
				err1 <- err
			}()
			searchCtx := <-idx.started
			if core.ExplicitPlay(searchCtx) {
				t.Fatal("metadata search started with explicit Play priority")
			}

			type res2 struct {
				n   int
				err error
			}
			out2 := make(chan res2, 1)
			go func() {
				r, _, err := svc.searchCached(context.WithValue(ctx2, searchPreparationKey{}, prep2), req, true)
				out2 <- res2{len(r), err}
			}()
			synctest.Wait()
			if got := idx.searches.Load(); got != 1 || !core.ExplicitPlay(searchCtx) {
				t.Fatalf("Play searched %d times or did not promote the shared search", got)
			}

			cancel1()
			synctest.Wait()
			if err := <-err1; err != context.Canceled {
				t.Fatalf("leader err = %v, want context.Canceled", err)
			}
			if searchCtx.Err() != nil {
				t.Fatalf("cancelling leader aborted joined streaming search: %v", searchCtx.Err())
			}

			close(idx.sendBatch)
			close(idx.release)
			got2 := <-out2
			if got2.err != nil || got2.n != 1 {
				t.Fatalf("follower got %d results, err = %v; want 1, nil", got2.n, got2.err)
			}
		})
	})

	t.Run("cancelling all callers cancels underlying search", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			idx := &gatedStreamingPlayIndexer{
				started:   make(chan context.Context, 2),
				sendBatch: make(chan struct{}),
				release:   make(chan struct{}),
				canceled:  make(chan struct{}, 2),
			}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()

			title := matrixTitle()
			req := searchRequestFor(title)
			ctx1, cancel1 := context.WithCancel(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
			ctx2, cancel2 := context.WithCancel(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))

			prep1 := newSearchPreparation(ctx1, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, req, core.QualityProfile{}, "", false)
			prep1.shareSearch = true
			defer prep1.close()
			prep2 := newSearchPreparation(ctx2, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, req, core.QualityProfile{}, "", false)
			prep2.shareSearch = true
			defer prep2.close()

			err1 := make(chan error, 1)
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx1, searchPreparationKey{}, prep1), req, true)
				err1 <- err
			}()
			searchCtx := <-idx.started

			err2 := make(chan error, 1)
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx2, searchPreparationKey{}, prep2), req, true)
				err2 <- err
			}()
			synctest.Wait()

			cancel1()
			synctest.Wait()
			if err := <-err1; err != context.Canceled {
				t.Fatalf("leader err = %v, want context.Canceled", err)
			}
			if searchCtx.Err() != nil {
				t.Fatal("search cancelled while follower was still waiting")
			}

			cancel2()
			synctest.Wait()
			if err := <-err2; err != context.Canceled {
				t.Fatalf("follower err = %v, want context.Canceled", err)
			}
			if searchCtx.Err() == nil {
				t.Fatal("underlying search was not cancelled after last caller left")
			}
		})
	})
}

func TestPlaySearchIsolationAcrossProfiles(t *testing.T) {
	t.Run("incompatible profiles do not join each other live", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			idx := &refillIndexer{
				started: make(chan refillSearch, 4),
				release: make(chan struct{}),
				results: variantReleases(),
			}
			svc := New(idx, nil, nil, testCfg(), Options{})
			defer svc.Close()

			title := refillEpisode(5)
			req := searchRequestFor(title)
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

			caps720 := appleTVCaps()
			caps720.MaxHeight = 720
			caps4k := appleTVCaps()
			caps4k.MaxHeight = 2160

			prep720 := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: caps720}, req, core.QualityProfile{MaxHeight: 720}, "", false)
			prep720.shareSearch = true
			defer prep720.close()

			prep4k := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: caps4k}, req, core.QualityProfile{MaxHeight: 2160}, "", false)
			prep4k.shareSearch = true
			defer prep4k.close()

			// A second 720p client with a different ClientID must still share with prep720.
			caps720B := caps720
			caps720B.ClientID = "other-device"
			prep720B := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: caps720B}, req, core.QualityProfile{MaxHeight: 720}, "", false)
			prep720B.shareSearch = true
			defer prep720B.close()
			if prep720.shareKey != prep720B.shareKey {
				t.Fatalf("equivalent viewers produced different shareKeys: %q vs %q", prep720.shareKey, prep720B.shareKey)
			}
			if prep720.shareKey == prep4k.shareKey {
				t.Fatal("different quality ceilings produced identical shareKeys")
			}

			done := make(chan error, 3)
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep720), req, true)
				done <- err
			}()
			<-idx.started
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep720B), req, true)
				done <- err
			}()
			synctest.Wait()
			if got := idx.searches.Load(); got != 1 {
				t.Fatalf("equivalent 720p viewer started %d searches, want 1", got)
			}
			go func() {
				_, _, err := svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep4k), req, true)
				done <- err
			}()
			<-idx.started
			if got := idx.searches.Load(); got != 2 {
				t.Fatalf("incompatible 4K viewer joined 720p search: searches = %d, want 2", got)
			}

			close(idx.release)
			for range 3 {
				if err := <-done; err != nil {
					t.Fatalf("search err = %v", err)
				}
			}
		})
	})

	t.Run("scoped incomplete cache is not reused by different profile", func(t *testing.T) {
		r720 := rel("r720", "The.Signal.1999.720p.BluRay.x264-FAST", 3000)
		r4k := rel("r4k", "The.Signal.1999.2160p.UHD.BluRay.HDR.x265-FALLBACK", 25000)
		idx := &fakeIndexer{releases: []core.Release{r720, r4k}}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		defer svc.Close()

		title := matrixTitle()
		req := searchRequestFor(title)
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

		caps720 := appleTVCaps()
		caps720.MaxHeight = 720
		caps4k := appleTVCaps()
		caps4k.MaxHeight = 2160

		prep720 := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: caps720}, req, core.QualityProfile{MaxHeight: 720}, "", false)
		defer prep720.close()
		prep4k := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: caps4k}, req, core.QualityProfile{MaxHeight: 2160}, "", false)
		defer prep4k.close()

		svc.storeSearchCacheEntry(searchCacheEntry{
			req:             req,
			results:         []core.Release{r720},
			incomplete:      true,
			incompleteScope: prep720.shareKey,
		}, nil)

		// Same profile hits the scoped incomplete cache without hitting the indexer.
		got720, cached720, err := svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep720), req, false)
		if err != nil || !cached720 || len(got720) != 1 || got720[0].ID != r720.ID {
			t.Fatalf("same-profile lookup: cached=%t results=%v err=%v", cached720, got720, err)
		}

		// Different profile bypasses the scoped incomplete cache and queries the indexer.
		got4k, cached4k, err := svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep4k), req, false)
		if err != nil || cached4k || len(got4k) != 2 {
			t.Fatalf("different-profile lookup: cached=%t results=%d err=%v, want live search with 2 releases", cached4k, len(got4k), err)
		}
	})
}

func TestIncompleteCacheBehavior(t *testing.T) {
	t.Run("failover joins active live search over stale incomplete cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast := rel("fast", "The.Signal.1999.1080p.BluRay.x264-FAST", 6000)
			slow := rel("slow", "The.Signal.1999.2160p.UHD.BluRay.x265-SLOW", 20000)
			idx := &gatedStreamingPlayIndexer{
				started: make(chan context.Context, 2),
				release: make(chan struct{}),
				batch1:  []core.Release{fast},
				batch2:  []core.Release{slow},
			}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()

			title := matrixTitle()
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

			// Viewer 1 starts and hands off early on `fast`, writing an
			// incomplete snapshot to searchCache while `liveSearch` is still active.
			res1, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()})
			if err != nil || res1 == nil || res1.Release.ID != fast.ID {
				t.Fatalf("viewer 1 got %+v, %v; want %q", res1, err, fast.ID)
			}
			if entry, ok := svc.searchEntryFor(searchRequestFor(title)); !ok || !entry.incomplete {
				t.Fatalf("expected incomplete cache entry during active live search: ok=%t incomplete=%t", ok, entry.incomplete)
			}

			// Failover excludes `fast` while the live search is still running.
			// It must join the active live search (not stop on the stale
			// incomplete cache) and pick `slow` when the slow indexer answers.
			type out struct {
				res *core.Resolution
				err error
			}
			failover := make(chan out, 1)
			go func() {
				r, e := svc.Resolve(ctx, core.ResolveRequest{
					Title:   title,
					Client:  appleTVCaps(),
					Exclude: []string{fast.ID},
				})
				failover <- out{r, e}
			}()
			synctest.Wait()
			close(idx.release)
			got := <-failover
			if got.err != nil || got.res == nil || got.res.Release.ID != slow.ID {
				t.Fatalf("failover got %+v, %v; want %q from active live search", got.res, got.err, slow.ID)
			}
		})
	})

	t.Run("explicit version pick bypasses incomplete cache", func(t *testing.T) {
		r1080 := rel("hd", "The.Signal.1999.1080p.BluRay.x264-FAST", 6000)
		r4k := rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.x265-SLOW", 20000)
		idx := &fakeIndexer{releases: []core.Release{r1080, r4k}}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		defer svc.Close()

		title := matrixTitle()
		sreq := searchRequestFor(title)
		svc.storeSearchCacheEntry(searchCacheEntry{
			req:        sreq,
			results:    []core.Release{r1080},
			incomplete: true,
		}, nil)

		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		res, err := svc.Resolve(ctx, core.ResolveRequest{
			Title:  title,
			Client: appleTVCaps(),
			Prefer: r4k.ID,
		})
		if err != nil || res == nil || res.Release.ID != r4k.ID {
			t.Fatalf("explicit pick got %+v, %v; want %q via live search", res, err, r4k.ID)
		}
	})

	t.Run("incomplete cache with zero qualifying candidates re-searches fresh", func(t *testing.T) {
		r720 := rel("sd", "The.Signal.1999.720p.BluRay.x264-FAST", 3000)
		r1080 := rel("hd", "The.Signal.1999.1080p.BluRay.x264-SLOW", 8000)
		idx := &fakeIndexer{releases: []core.Release{r720, r1080}}
		cfg := testCfg()
		cfg.Quality.Default = "1080p-min"
		cfg.Quality.Profiles = []core.QualityProfile{{Name: "1080p-min", MinHeight: 1080, MaxHeight: 2160}}
		svc := New(idx, fakeHealth{}, nil, cfg, Options{})
		defer svc.Close()

		title := matrixTitle()
		svc.storeSearchCacheEntry(searchCacheEntry{
			req:        searchRequestFor(title),
			results:    []core.Release{r720},
			incomplete: true,
		}, nil)

		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()})
		if err != nil || res == nil || res.Release.ID != r1080.ID {
			t.Fatalf("Auto play got %+v, %v; want %q after fresh fallback", res, err, r1080.ID)
		}
	})

	t.Run("playback hitting incomplete cache triggers bounded background refill", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast := rel("fast", "The.Signal.1999.1080p.BluRay.x264-FAST", 6000)
			slow := rel("slow", "The.Signal.1999.2160p.UHD.BluRay.x265-SLOW", 20000)
			idx := &gatedStreamingPlayIndexer{
				started: make(chan context.Context, 2),
				release: make(chan struct{}),
				batch1:  []core.Release{fast},
				batch2:  []core.Release{slow},
			}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()

			title := matrixTitle()
			sreq := searchRequestFor(title)
			svc.storeSearchCacheEntry(searchCacheEntry{
				req:        sreq,
				results:    []core.Release{fast},
				incomplete: true,
			}, nil)

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			res, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()})
			if err != nil || res == nil || res.Release.ID != fast.ID {
				t.Fatalf("Auto play got %+v, %v; want immediate %q from incomplete cache", res, err, fast.ID)
			}

			// Background refill must have started to upgrade the incomplete entry.
			<-idx.started
			close(idx.release)
			synctest.Wait()

			entry, ok := svc.searchEntryFor(sreq)
			if !ok || entry.incomplete || len(entry.results) != 2 {
				t.Fatalf("background refill did not upgrade incomplete cache: ok=%t incomplete=%t len=%d", ok, entry.incomplete, len(entry.results))
			}
		})
	})

	t.Run("waitForPlaySearch does not hand off empty on deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r1 := rel("late", "The.Signal.1999.1080p.BluRay.x264-LATE", 6000)
			idx := &gatedStreamingPlayIndexer{
				started:   make(chan context.Context, 2),
				sendBatch: make(chan struct{}),
				release:   make(chan struct{}),
				batch1:    []core.Release{r1},
			}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()

			title := matrixTitle()
			sreq := searchRequestFor(title)
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

			prep1 := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, sreq, core.QualityProfile{}, "", false)
			prep1.shareSearch = true
			defer prep1.close()
			prep2 := newSearchPreparation(ctx, svc, core.ResolveRequest{Title: title, Client: appleTVCaps()}, sreq, core.QualityProfile{}, "", false)
			prep2.shareSearch = true
			defer prep2.close()

			go func() {
				_, _, _ = svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep1), sreq, true)
			}()
			<-idx.started

			type out struct {
				res []core.Release
				err error
			}
			follower := make(chan out, 1)
			go func() {
				r, _, err := svc.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep2), sreq, true)
				follower <- out{r, err}
			}()
			synctest.Wait()

			// Advance past playStartDeadline while 0 batches have arrived.
			time.Sleep(playStartDeadline + time.Second)
			synctest.Wait()
			select {
			case got := <-follower:
				t.Fatalf("follower returned prematurely with 0 results on deadline: %+v", got)
			default:
			}

			// As soon as the first batch arrives, the overdue follower hands off.
			close(idx.sendBatch)
			got := <-follower
			if got.err != nil || len(got.res) != 1 || got.res[0].ID != r1.ID {
				t.Fatalf("follower got %+v, %v; want %q", got.res, got.err, r1.ID)
			}
			close(idx.release)
		})
	})

	t.Run("version slots treat incomplete cache as cold and WatchVersionSlots keeps waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r1080 := withParsed(rel("hd", "The.Signal.1999.1080p.BluRay.x264-FAST", 6000))
			r4k := withParsed(rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.HDR.x265-SLOW", 25000))
			svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()

			title := matrixTitle()
			sreq := searchRequestFor(title)
			svc.storeSearchCacheEntry(searchCacheEntry{
				req:        sreq,
				results:    []core.Release{r1080},
				incomplete: true,
			}, nil)

			caps := appleTVCaps()
			caps.Protocol = "vela"
			req := core.ResolveRequest{Title: title, Client: caps}

			// VersionSlots must NOT mark unfilled higher slots unavailable or
			// cache the partial menu in detailVariants.
			vs, partialLive, err := svc.evalVersionSlots(t.Context(), req, core.MaxVariants, true, true)
			if err != nil {
				t.Fatalf("evalVersionSlots err = %v", err)
			}
			if !partialLive {
				t.Fatal("incomplete search cache was not flagged partialLive")
			}
			for _, v := range vs {
				if v.Availability == core.VersionUnavailable {
					t.Fatalf("incomplete cache marked slot %q unavailable", v.ID)
				}
			}

			// WatchVersionSlots with waitForSearch emits the incomplete snapshot
			// immediately AND continues waiting until the complete cache arrives.
			wait := make(chan struct{})
			var mu sync.Mutex
			var emissions [][]core.ReleaseVariant
			done := make(chan error, 1)
			go func() {
				done <- svc.WatchVersionSlots(t.Context(), req, core.MaxVariants, wait, func(vs []core.ReleaseVariant) {
					mu.Lock()
					emissions = append(emissions, vs)
					mu.Unlock()
				})
			}()
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("WatchVersionSlots exited early on incomplete cache while waitForSearch was open: %v", err)
			default:
			}

			// Publish the complete cache; WatchVersionSlots should emit the
			// complete slots (including 4K) and return cleanly.
			svc.storeSearchCacheEntry(searchCacheEntry{
				req:        sreq,
				results:    []core.Release{r1080, r4k},
				incomplete: false,
			}, nil)
			close(wait)
			if err := <-done; err != nil {
				t.Fatalf("WatchVersionSlots err = %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(emissions) < 2 {
				t.Fatalf("expected initial incomplete emission + final complete emission, got %d", len(emissions))
			}
			last := emissions[len(emissions)-1]
			if !slices.ContainsFunc(last, func(v core.ReleaseVariant) bool { return v.Release.ID == r4k.ID }) {
				t.Fatalf("final emission missing 4K release from complete cache: %+v", last)
			}
		})
	})
}
