package stream

import (
	"context"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// markFetcher records whether the context of each article read carried the
// startup marker.
type markFetcher struct {
	*fakeFetcher
	mu    sync.Mutex
	marks []bool
}

func (f *markFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	f.mu.Lock()
	f.marks = append(f.marks, core.IsStartupArticle(ctx))
	f.mu.Unlock()
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

func (f *markFetcher) seen() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.marks...)
}

// The marker survives the shared fetch's own context, and an unmarked read
// (read-ahead, mid-play) does not get it.
func TestStartupArticleMarkerReachesSharedFetch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"marked", true}, {"unmarked", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &markFetcher{fakeFetcher: newFakeFetcher()}
			doc := post(t, f.fakeFetcher, 10000, postFile{name: "test.mkv", data: mkvBytes(1, 100000)})
			e := newTestEngine(t, f, nil, Options{})
			rel, err := e.acquire(doc)
			if err != nil {
				t.Fatal(err)
			}
			defer e.release(rel)
			ctx := t.Context()
			if tc.marked {
				ctx = core.WithStartupArticle(ctx)
			}
			if _, err := e.segment(ctx, rel, rel.files[0], 0, core.PriorityLive, fetchOpts{}); err != nil {
				t.Fatal(err)
			}
			got := f.seen()
			if len(got) != 1 || got[0] != tc.marked {
				t.Fatalf("marker seen by the fetcher = %v, want one read with marked=%v", got, tc.marked)
			}
		})
	}
}

// Every read that builds a copy's plan for a play carries the marker: the
// early warm's probe open, the open itself and the pre-play health check.
// A background check and a read of the opened source do not.
func TestStartupArticleMarkerOnOpeningPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *Engine, doc []byte)
		want bool
	}{
		{"open", func(t *testing.T, e *Engine, doc []byte) {
			src, err := e.Open(t.Context(), "r", doc)
			if err != nil {
				t.Fatal(err)
			}
			_ = src.Close()
		}, true},
		{"probe open", func(t *testing.T, e *Engine, doc []byte) {
			src, err := e.OpenForProbe(t.Context(), "r", doc)
			if err != nil {
				t.Fatal(err)
			}
			_ = src.Close()
		}, true},
		{"health check", func(t *testing.T, e *Engine, doc []byte) { _, _ = e.CheckRelease(t.Context(), "r", doc) }, true},
		{"background check", func(t *testing.T, e *Engine, doc []byte) {
			_, _ = e.CheckRelease(core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil }), "r", doc)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &markFetcher{fakeFetcher: newFakeFetcher()}
			doc := post(t, f.fakeFetcher, 10000, postFile{name: "3f9ac0d1e2b74c55a6.bin", data: mkvBytes(1, 100000)})
			e := newTestEngine(t, f, nil, Options{})
			tc.run(t, e, doc)
			got := f.seen()
			if len(got) == 0 {
				t.Fatal("no article was read, the case proves nothing")
			}
			any := false
			for _, m := range got {
				any = any || m
			}
			if any != tc.want {
				t.Fatalf("marks = %v, want marked=%v", got, tc.want)
			}
		})
	}
}

func TestStartupArticleMarkerNotOnLaterReads(t *testing.T) {
	f := &markFetcher{fakeFetcher: newFakeFetcher()}
	doc := post(t, f.fakeFetcher, 10000, postFile{name: "test.mkv", data: mkvBytes(1, 100000)})
	e := newTestEngine(t, f, nil, Options{})
	src, err := e.Open(t.Context(), "r", doc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	opened := len(f.seen())
	if _, err := src.ReadAt(make([]byte, 10), 60000); err != nil {
		t.Fatal(err)
	}
	later := f.seen()[opened:]
	if len(later) == 0 {
		t.Fatal("no article was read after the open")
	}
	for _, m := range later {
		if m {
			t.Fatalf("a read of the opened source carried the marker: %v", later)
		}
	}
}

func TestStartupArticleMarkerSkipsNonPlaybackOpens(t *testing.T) {
	for _, tc := range []struct {
		name        string
		openContext func(context.Context) context.Context
	}{
		{"managed cache", func(ctx context.Context) context.Context {
			// This is the cachefill Open context before it starts reading
			// ranges under WithUsenetCacheFill.
			return core.WithUnattendedSearch(core.WithUnattendedMedia(ctx))
		}},
		{"background check", func(ctx context.Context) context.Context {
			return core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &markFetcher{fakeFetcher: newFakeFetcher()}
			doc := post(t, f.fakeFetcher, 10000, postFile{name: "3f9ac0d1e2b74c55a6.bin", data: mkvBytes(1, 100000)})
			e := newTestEngine(t, f, nil, Options{})
			src, err := e.Open(tc.openContext(t.Context()), "non-playback", doc)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			marks := f.seen()
			if len(marks) == 0 {
				t.Fatal("open did not read any articles")
			}
			for _, marked := range marks {
				if marked {
					t.Fatalf("non-playback open marked its article reads: %v", marks)
				}
			}
		})
	}
}
