package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// timedIndexer fetches each release after its own delay, or fails then.
type timedIndexer struct {
	*fakeIndexer
	takes  map[string]time.Duration
	broken map[string]bool
	mu     sync.Mutex
	starts map[string][]time.Time
}

func (x *timedIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	x.mu.Lock()
	x.starts[r.ID] = append(x.starts[r.ID], time.Now())
	x.mu.Unlock()
	select {
	case <-time.After(x.takes[r.ID]):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if x.broken[r.ID] {
		return nil, errors.New("connection reset")
	}
	return x.fakeIndexer.FetchNZB(ctx, r)
}

func TestSavedSeriesVersionHeadStart(t *testing.T) {
	first, second := testEpisodeTitle(95396, 1, 1), testEpisodeTitle(95396, 1, 2)
	pool := []core.Release{rel("top", "Severance.S01E02.1080p.BluRay.x264-AAA", 4000), rel("saved", "Severance.S01E02.720p.WEB-DL.x264-BBB", 1000)}
	for _, tc := range []struct {
		name        string
		saved, top  time.Duration
		savedBroken bool
		history     time.Duration // usual start on this server; 0: none known
		want        string
		within      time.Duration
		topStarts   time.Duration // -1: never
	}{
		{name: "a normal start costs nothing extra", saved: time.Second, want: "saved", within: time.Second, topStarts: -1},
		{name: "slow, but ready before the other", saved: 2 * time.Second, top: 3 * time.Second, want: "saved", within: 2 * time.Second, topStarts: 1500 * time.Millisecond},
		{name: "slower than the other", saved: 20 * time.Second, top: time.Second, want: "top", within: 3 * time.Second, topStarts: 1500 * time.Millisecond},
		{name: "fails before the other is ready", saved: 1600 * time.Millisecond, savedBroken: true, top: time.Second, want: "top", within: 3 * time.Second, topStarts: 1500 * time.Millisecond},
		{name: "head start follows this server", saved: 20 * time.Second, top: time.Second, history: 800 * time.Millisecond, want: "top", within: 2500 * time.Millisecond, topStarts: time.Second},
	} {
		for _, prefer := range []string{"", versionSlot{Kind: "auto"}.id()} {
			t.Run(tc.name+"/"+prefer, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ix := &timedIndexer{fakeIndexer: &fakeIndexer{releases: pool}, starts: map[string][]time.Time{},
						takes: map[string]time.Duration{"saved": tc.saved, "top": tc.top}, broken: map[string]bool{"saved": tc.savedBroken}}
					svc := New(ix, fakeHealth{}, nil, testCfg(), Options{})
					defer svc.Close()
					for range 10 {
						if tc.history > 0 {
							svc.noteStartup(pool[0], tc.history)
						}
					}
					pick := svc.normalizeSearchResults(searchRequestFor(first), []core.Release{rel("e1", "Severance.S01E01.720p.WEB-DL.x264-BBB", 1000)})[0]
					if err := svc.RecordViewerChoice(t.Context(), 7, first, pick.ID, pick, nil); err != nil {
						t.Fatal(err)
					}
					// Search first, so only the checks are timed.
					if _, _, err := svc.searchCached(t.Context(), svc.searchRequest(t.Context(), second), true); err != nil {
						t.Fatal(err)
					}
					start := time.Now()
					ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
					res, err := svc.Resolve(ctx, core.ResolveRequest{Title: second, Client: webCaps(), User: &core.User{ID: 7}, Prefer: prefer})
					took := time.Since(start)
					if err != nil || res.Release.ID != tc.want || took > tc.within {
						t.Fatalf("res=%+v err=%v after %v, want %s within %v", res, err, took, tc.want, tc.within)
					}
					ix.mu.Lock()
					defer ix.mu.Unlock()
					top := time.Duration(-1)
					if at := ix.starts["top"]; len(at) > 0 {
						top = slices.MinFunc(at, time.Time.Compare).Sub(start)
						if len(at) > 1 {
							t.Errorf("the other copy was fetched %d times", len(at))
						}
					}
					if top != tc.topStarts {
						t.Errorf("the other copy started after %v, want %v", top, tc.topStarts)
					}
				})
			})
		}
	}
}

// stagingHealth lets Play start and keeps checking until it is cancelled.
type stagingHealth struct {
	mu        sync.Mutex
	started   []string
	cancelled []string
}

func (h *stagingHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	id := string(nzb[len("nzb:"):])
	if staged := core.StagedHealthFrom(ctx); staged != nil {
		h.mu.Lock()
		h.started = append(h.started, id)
		h.mu.Unlock()
		staged.MarkStartedWithCancel(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if !slices.Contains(h.cancelled, id) {
				h.cancelled = append(h.cancelled, id)
			}
		})
	}
	return true, nil
}

// Whatever the head start began and did not play is stopped, a dead heat goes
// to the saved version, and checks a streaming search began are not repeated.
func TestSavedSeriesVersionBesideOthers(t *testing.T) {
	first, second := testEpisodeTitle(95396, 1, 1), testEpisodeTitle(95396, 1, 2)
	pool := []core.Release{
		rel("top", "Severance.S01E02.1080p.WEB-DL.x264-CCC", 3000), // Auto's first choice
		rel("next", "Severance.S01E02.1080p.BluRay.x264-AAA", 4000),
		rel("saved", "Severance.S01E02.720p.WEB-DL.x264-BBB", 1000),
	}
	for _, tc := range []struct {
		name     string
		takes    map[string]time.Duration
		stream   bool
		want     string
		earliest time.Duration // Play may not start sooner
	}{
		{"others win", map[string]time.Duration{"saved": time.Minute, "top": time.Second, "next": time.Second}, false, "top", 2500 * time.Millisecond},
		{"dead heat", map[string]time.Duration{"saved": 2500 * time.Millisecond, "top": time.Second, "next": 2 * time.Second}, false, "saved", 2500 * time.Millisecond},
		{"streaming, others win", map[string]time.Duration{"saved": time.Minute, "top": 100 * time.Millisecond, "next": 100 * time.Millisecond}, true, "top", 1500 * time.Millisecond}, // checked while the search ran
		{"streaming, saved wins", map[string]time.Duration{"saved": 1200 * time.Millisecond, "top": 100 * time.Millisecond, "next": 100 * time.Millisecond}, true, "saved", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testCfg()
				cfg.Usenet.StagedHealth = true
				timed := &timedIndexer{fakeIndexer: &fakeIndexer{releases: pool}, starts: map[string][]time.Time{}, takes: tc.takes, broken: map[string]bool{}}
				var ix core.Indexer = timed
				if tc.stream {
					ix = streamedTimedIndexer{timed}
				}
				health := &stagingHealth{}
				svc := New(ix, health, nil, cfg, Options{})
				defer svc.Close()
				pick := svc.normalizeSearchResults(searchRequestFor(first), []core.Release{rel("e1", "Severance.S01E01.720p.WEB-DL.x264-BBB", 1000)})[0]
				if err := svc.RecordViewerChoice(t.Context(), 7, first, pick.ID, pick, nil); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				if tc.stream {
					// No known search: early checks run while results arrive.
				} else if _, _, err := svc.searchCached(t.Context(), svc.searchRequest(t.Context(), second), true); err != nil {
					t.Fatal(err)
				}
				ctx := core.AllowStagedHealth(core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)))
				res, err := svc.Resolve(ctx, core.ResolveRequest{Title: second, Client: webCaps(), User: &core.User{ID: 7}})
				end := time.Now()
				timed.mu.Lock()
				if at := timed.starts["saved"]; len(at) > 0 {
					start = at[0] // when the saved version had its turn
				}
				timed.mu.Unlock()
				took := end.Sub(start)
				if err != nil || res.Release.ID != tc.want || took < tc.earliest {
					got := "nothing"
					if res != nil {
						got = res.Release.ID
					}
					t.Fatalf("played %s (%v) after %v, want %s no sooner than %v; fetches began %v", got, err, took, tc.want, tc.earliest, timed.starts)
				}
				synctest.Wait()
				health.mu.Lock()
				defer health.mu.Unlock()
				for _, id := range health.started {
					if stopped := slices.Contains(health.cancelled, id); stopped == (id == tc.want) {
						t.Errorf("background check of %s stopped=%t; started %v, stopped %v", id, stopped, health.started, health.cancelled)
					}
				}
				timed.mu.Lock()
				defer timed.mu.Unlock()
				for id, at := range timed.starts {
					if len(at) > 1 {
						t.Errorf("%s was fetched %d times", id, len(at))
					}
				}
			})
		})
	}
}

const streamTime = 2 * time.Second

type streamedTimedIndexer struct{ *timedIndexer }

func (s streamedTimedIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	arrived(slices.Clone(s.releases))
	time.Sleep(streamTime)
	return slices.Clone(s.releases), nil
}

// Two copies match the saved series version. The better one stalls while the
// other is ready first and only held back for it: that one plays, not Auto's.
// No background check of a copy that did not play may keep running.
func TestReadySavedSeriesVersionBeatsOthers(t *testing.T) {
	first, second := testEpisodeTitle(95396, 1, 1), testEpisodeTitle(95396, 1, 2)
	pool := []core.Release{
		rel("top", "Severance.S01E02.1080p.WEB-DL.x264-CCC", 3000),
		rel("saved1", "Severance.S01E02.720p.WEB-DL.x264-BBB", 1400),
		rel("saved2", "Severance.S01E02.720p.WEB-DL.x264-DDD", 1000),
	}
	for _, tc := range []struct {
		name   string
		saved2 time.Duration // from its own start, 1.5 s after saved1
		staged bool
		stream bool // all were checked while results arrived
		want   string
	}{
		{"ready before the others", 50 * time.Millisecond, true, false, "saved2"},
		{"ready before the others, full checks", 50 * time.Millisecond, false, false, "saved2"},
		{"not ready", 5 * time.Second, true, false, "top"},
		{"both ready early", 0, true, true, "saved1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testCfg()
				cfg.Usenet.StagedHealth = tc.staged
				ix := &timedIndexer{fakeIndexer: &fakeIndexer{releases: pool}, starts: map[string][]time.Time{}, broken: map[string]bool{},
					takes: map[string]time.Duration{"saved1": time.Minute, "saved2": tc.saved2, "top": 150 * time.Millisecond}}
				var source core.Indexer = ix
				if tc.stream {
					ix.takes = map[string]time.Duration{}
					source = streamedTimedIndexer{ix}
				}
				health := &stagingHealth{}
				svc := New(source, health, nil, cfg, Options{})
				defer svc.Close()
				pick := svc.normalizeSearchResults(searchRequestFor(first), []core.Release{rel("e1", "Severance.S01E01.720p.WEB-DL.x264-BBB", 1000)})[0]
				if err := svc.RecordViewerChoice(t.Context(), 7, first, pick.ID, pick, nil); err != nil {
					t.Fatal(err)
				}
				if tc.stream {
					// No known search.
				} else if _, _, err := svc.searchCached(t.Context(), svc.searchRequest(t.Context(), second), true); err != nil {
					t.Fatal(err)
				}
				ctx := core.AllowStagedHealth(core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)))
				res, err := svc.Resolve(ctx, core.ResolveRequest{Title: second, Client: webCaps(), User: &core.User{ID: 7}})
				if err != nil || res.Release.ID != tc.want || string(res.NZB) != "nzb:"+tc.want || tc.staged != (res.StagedHealth != nil) {
					t.Fatalf("res=%+v err=%v, want %s with its own payload and check", res, err, tc.want)
				}
				synctest.Wait()
				health.mu.Lock()
				defer health.mu.Unlock()
				for _, id := range health.started {
					if stopped := slices.Contains(health.cancelled, id); stopped == (id == tc.want) {
						t.Errorf("background check of %s stopped=%t; started %v, stopped %v", id, stopped, health.started, health.cancelled)
					}
				}
			})
		})
	}
}

// However Play starts, it fetches a copy at most once. That holds with and
// without optimistic start, which fetches the leader itself.
func TestPlayGrabsEachCopyOnce(t *testing.T) {
	first, second := testEpisodeTitle(95396, 1, 1), testEpisodeTitle(95396, 1, 2)
	pool := []core.Release{
		rel("top", "Severance.S01E02.1080p.WEB-DL.x264-CCC", 3000),
		rel("next", "Severance.S01E02.1080p.BluRay.x264-AAA", 4000),
		rel("saved", "Severance.S01E02.720p.WEB-DL.x264-BBB", 1000),
	}
	const none, title, series = 0, 1, 2 // what the viewer saved
	for _, tc := range []struct {
		name        string
		choice      int
		saved       time.Duration
		savedBroken bool
		want        string
	}{
		{"nothing saved", none, 0, false, "top"},
		{"saved version", title, 0, false, "saved"},
		{"slow saved version", title, 5 * time.Second, false, "saved"},
		{"next episode", series, 0, false, "saved"},
		{"next episode, slow", series, time.Minute, false, "top"},
		{"next episode, saved fails late", series, 1600 * time.Millisecond, true, "top"},
	} {
		for _, menu := range []bool{false, true} {
			for _, optimistic := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/menu=%t/optimistic=%t/stream=%t", tc.name, menu, optimistic, stream), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							cfg := testCfg()
							cfg.Resolver.OptimisticStart = optimistic
							cfg.Usenet.StagedHealth = false
							ix := &timedIndexer{fakeIndexer: &fakeIndexer{releases: pool}, starts: map[string][]time.Time{}, broken: map[string]bool{"saved": tc.savedBroken},
								takes: map[string]time.Duration{"saved": tc.saved, "top": 500 * time.Millisecond, "next": 500 * time.Millisecond}}
							var source core.Indexer = ix
							if stream {
								source = streamedTimedIndexer{ix}
							}
							svc := New(source, fakeHealth{}, nil, cfg, Options{})
							defer svc.Close()
							picked, release := second, pool[2]
							if tc.choice == series {
								picked, release = first, rel("e1", "Severance.S01E01.720p.WEB-DL.x264-BBB", 1000)
							}
							if tc.choice != none {
								pick := svc.normalizeSearchResults(searchRequestFor(picked), []core.Release{release})[0]
								if err := svc.RecordViewerChoice(t.Context(), 7, picked, pick.ID, pick, nil); err != nil {
									t.Fatal(err)
								}
							}
							if !stream {
								if _, _, err := svc.searchCached(t.Context(), svc.searchRequest(t.Context(), second), true); err != nil {
									t.Fatal(err)
								}
							}
							req := core.ResolveRequest{Title: second, Client: webCaps(), User: &core.User{ID: 7}}
							if menu {
								req.Prefer = versionSlot{Kind: "auto"}.id()
							}
							ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
							res, err := svc.Resolve(ctx, req)
							got := ""
							if res != nil {
								got = res.Release.ID
							}
							time.Sleep(time.Minute)
							ix.mu.Lock()
							defer ix.mu.Unlock()
							if got != tc.want {
								t.Errorf("played %q (%v), want %q", got, err, tc.want)
							}
							for id, at := range ix.starts {
								if len(at) > 1 {
									t.Errorf("%s was grabbed %d times", id, len(at))
								}
							}
						})
					})
				}
			}
		}
	}
}
