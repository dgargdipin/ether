package playback

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// savedIndexer serves one title's copies and counts what each request costs.
type savedIndexer struct {
	releases []core.Release
	takes    map[string]time.Duration
	stream   bool // hand over results one by one, then keep searching
	mu       sync.Mutex
	searches int
	fetched  map[string]int
}

func (x *savedIndexer) Name() string { return "saved" }

func (x *savedIndexer) Search(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
	if !core.CachedIndexerSearch(ctx) {
		x.mu.Lock()
		x.searches++
		x.mu.Unlock()
	}
	return slices.Clone(x.releases), nil
}

func (x *savedIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	x.mu.Lock()
	x.fetched[r.ID]++
	x.mu.Unlock()
	select {
	case <-time.After(x.takes[r.ID]):
		return []byte("nzb-" + r.ID), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (x *savedIndexer) counts() (searches int, fetched map[string]int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := map[string]int{}
	for id, n := range x.fetched {
		out[id] = n
	}
	return x.searches, out
}

type streamingSavedIndexer struct{ *savedIndexer }

func (x streamingSavedIndexer) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	out, err := x.Search(ctx, req)
	for _, r := range out {
		arrived([]core.Release{r})
	}
	select {
	case <-time.After(700 * time.Millisecond):
	case <-ctx.Done():
	}
	return out, err
}

// savedPlayback wires playback to the real resolver, as the app does.
func savedPlayback(t *testing.T, x *savedIndexer) (*harness, *resolver.Service) {
	t.Helper()
	var files []*fakeRelease
	for _, r := range x.releases {
		files = append(files, &fakeRelease{ID: r.ID, Name: r.Name + ".mkv", Size: 100_000, Duration: time.Minute, Height: 1080, AudioLanguages: []string{"eng"}})
	}
	h := newHarness(t, files, nil)
	x.fetched = map[string]int{}
	var ix core.Indexer = x
	if x.stream {
		ix = streamingSavedIndexer{x}
	}
	svc := resolver.New(ix, healthyChecker{}, store.OpenTest(t), h.cfg, resolver.Options{})
	t.Cleanup(func() { _ = svc.Close() })
	h.m.deps.Resolver = svc
	h.m.deps.FetchNZB = x.FetchNZB
	return h, svc
}

func savedRelease(id, name string, mb int64) core.Release {
	return core.Release{ID: id, GUID: id, Indexer: "saved", IndexerID: "saved", Name: name, NZBURL: "x", Size: mb << 20, PubDate: time.Now().Add(-24 * time.Hour)}
}

// The file of a saved version dies mid-film in the session that is playing it.
func TestSavedVersionDyingMidFilmSwitchesWithoutASearch(t *testing.T) {
	for _, warm := range []bool{true, false} {
		name := "search known before Play"
		if !warm {
			name = "no search before Play"
		}
		t.Run(name, func(t *testing.T) {
			x := &savedIndexer{releases: []core.Release{
				savedRelease("saved", "The.Signal.1999.1080p.WEB-DL.H.264-AAA", 400),
				savedRelease("backup", "The.Signal.1999.1080p.BluRay.x264-BBB", 700),
			}}
			h, svc := savedPlayback(t, x)
			viewer := &core.User{ID: 2, Username: "viewer", AudioLanguages: []string{"en"}, AllowedLibraries: []core.LibraryID{1, 2}}
			title := h.catalog.titles[movieKey]
			if warm {
				if _, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{Title: title, Client: defaultCaps("warm")}); err != nil {
					t.Fatal(err)
				}
			}
			if err := svc.RecordViewerChoice(t.Context(), viewer.ID, title, "saved", x.releases[0], nil); err != nil {
				t.Fatal(err)
			}
			ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), viewer, movieKey, defaultCaps("tv"), "", false)
			if err != nil || ps.Resolution.Release.ID != "saved" {
				t.Fatalf("play: %+v %v", ps, err)
			}
			if got := len(ps.Resolution.Alternates); warm != (got > 0) {
				t.Fatalf("known search %t, but %d backups", warm, got)
			}
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
			deadline := time.Now().Add(5 * time.Second)
			for searches, _ := x.counts(); searches == 0; searches, _ = x.counts() {
				if time.Now().After(deadline) {
					t.Fatal("no background search after a cold Play")
				}
				time.Sleep(10 * time.Millisecond)
			}
			// Another viewer's request returns once those results are stored.
			if _, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{Title: title, Client: defaultCaps("other")}); err != nil {
				t.Fatal(err)
			}
			before, _ := x.counts()
			h.engine.releases["saved"].setFail(0, 100_000, nil)
			next, err := h.m.Failover(t.Context(), ps.ID, 10*time.Second)
			if err != nil || next.ID != ps.ID || next.Resolution.Release.ID != "backup" {
				t.Fatalf("after the file died: %+v %v, want the same session on backup", next, err)
			}
			if after, _ := x.counts(); after != before {
				t.Fatalf("switching made %d searches", after-before)
			}
		})
	}
}

// A saved series version is slow to open. Playback always carries an audio
// search for a viewer with a language, and results can arrive one by one.
func TestSlowSavedSeriesVersionInRealPlayback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		slow   time.Duration
		stream bool
		want   string
	}{
		{"normal", 100 * time.Millisecond, false, "saved"},
		{"slow", 30 * time.Second, false, "other"},
		{"normal, results streaming", 100 * time.Millisecond, true, "saved"},
		{"slow, results streaming", 30 * time.Second, true, "other"},
	} {
		for _, langs := range [][]string{{"en"}, nil} {
			t.Run(tc.name+"/"+strings.Join(langs, ""), func(t *testing.T) {
				t.Parallel()
				x := &savedIndexer{stream: tc.stream, takes: map[string]time.Duration{"saved": tc.slow}, releases: []core.Release{
					savedRelease("other", "Boundary.Bay.S01E01.1080p.BluRay.x264-AAA", 900),
					savedRelease("saved", "Boundary.Bay.S01E01.720p.WEB-DL.H.264-BBB", 500),
				}}
				h, svc := savedPlayback(t, x)
				viewer := &core.User{ID: 2, Username: "viewer", AudioLanguages: langs, AllowedLibraries: []core.LibraryID{1, 2}}
				h.catalog.titles[epKey].ShowKey = core.ShowKey(1396)
				first := *h.catalog.titles[epKey]
				first.Key, first.Episode, first.Title = core.EpisodeKey(1396, 1, 2), 2, "Second"
				pick := savedRelease("earlier", "Boundary.Bay.S01E02.720p.WEB-DL.H.264-BBB", 500)
				pick.Info = releaseparse.Parse(pick.Name)
				if err := svc.RecordViewerChoice(t.Context(), viewer.ID, &first, pick.ID, pick, nil); err != nil {
					t.Fatal(err)
				}
				ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), viewer, epKey, defaultCaps("tv"), "", false)
				if err != nil || ps.Resolution.Release.ID != tc.want {
					got := "nothing"
					if ps != nil {
						got = ps.Resolution.Release.ID
					}
					t.Fatalf("played %s (%v), want %s", got, err, tc.want)
				}
				_, fetched := x.counts()
				if fetched["other"] > 1 || fetched["saved"] > 1 {
					t.Errorf("fetched %v, want each copy at most once", fetched)
				}
			})
		}
	}
}
