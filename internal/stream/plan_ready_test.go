package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// gatedStatFetcher holds every STAT until gate closes: the article sample
// is still running while the plan is ready.
type gatedStatFetcher struct {
	*fakeFetcher
	gate chan struct{}
}

func (g *gatedStatFetcher) Stat(ctx context.Context, id string) (bool, error) {
	select {
	case <-g.gate:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return g.fakeFetcher.Stat(ctx, id)
}

func (f *fakeFetcher) laneCalls(id string, prio core.Priority) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodyPrioCalls[bodyCallKey{id, prio}]
}

type planEvents struct {
	mu  sync.Mutex
	all []string
}

func (e *planEvents) add(s string) {
	e.mu.Lock()
	e.all = append(e.all, s)
	e.mu.Unlock()
}

func (e *planEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.all)
}

type prefetchReader interface {
	ReadAtPrefetchContext(context.Context, []byte, int64) (int, error)
}

func TestPlanReadyWarmsOpenBeforeVerdictAndOpenReusesIt(t *testing.T) {
	const part = 16 << 10
	f := newFakeFetcher()
	data := mkvBytes(21, 40*part)
	doc := post(t, f, part, postFile{name: "movie.mkv", data: data})
	gate := make(chan struct{})
	e := newTestEngine(t, &gatedStatFetcher{fakeFetcher: f, gate: gate}, nil, Options{})
	tail := int64(len(data) - 2*part)
	events := &planEvents{}
	warmDone := make(chan struct{})
	var warmErr error
	verdicts := 0
	hook := func(id string, nzb []byte, _ time.Duration) func(bool, time.Duration) {
		events.add("plan:" + id)
		go func() {
			defer close(warmDone)
			// The sample ends only once the warm-up read the tail.
			defer close(gate)
			src, err := e.OpenForProbe(context.Background(), id, nzb)
			if err != nil {
				warmErr = err
				return
			}
			defer src.Close()
			buf := make([]byte, 2*part)
			if _, err := src.(prefetchReader).ReadAtPrefetchContext(context.Background(), buf, tail); err != nil && !errors.Is(err, io.EOF) {
				warmErr = err
				return
			}
			events.add("warm")
		}()
		return func(healthy bool, elapsed time.Duration) {
			verdicts++
			events.add(fmt.Sprintf("verdict:%v", healthy))
		}
	}
	ctx, cancel := context.WithTimeout(core.WithPlanReady(t.Context(), hook), 20*time.Second)
	defer cancel()
	ok, err := e.CheckRelease(ctx, "rel", doc)
	if !ok || err != nil {
		t.Fatalf("CheckRelease = %v, %v", ok, err)
	}
	<-warmDone
	if warmErr != nil {
		t.Fatalf("warm-up: %v", warmErr)
	}
	if got, want := events.list(), []string{"plan:rel", "warm", "verdict:true"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if verdicts != 1 {
		t.Fatalf("verdict reported %d times", verdicts)
	}
	tailIDs := []string{postID("movie.mkv", 39), postID("movie.mkv", 40)}
	for _, id := range tailIDs {
		if f.laneCalls(id, core.PriorityPrefetch) != 1 || f.laneCalls(id, core.PriorityLive) != 0 {
			t.Fatalf("warm-up read %s off the prefetch lane (prefetch %d, live %d)", id, f.laneCalls(id, core.PriorityPrefetch), f.laneCalls(id, core.PriorityLive))
		}
	}

	// Play's own open after the verdict finds the plan and the tail warm.
	f.resetCounts()
	src := openSource(t, e, "rel", doc)
	buf := make([]byte, 2*part)
	n, err := src.ReadAt(buf, tail)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt: %v", err)
	}
	if !bytes.Equal(buf[:n], data[tail:]) {
		t.Fatal("warmed tail read returned wrong bytes")
	}
	if got := f.totalCalls(); got != 0 {
		t.Fatalf("open and tail read after the warm-up fetched %d articles", got)
	}
}

func TestPlanReadyVerdictReportsFailedCheck(t *testing.T) {
	const part = 16 << 10
	f := newFakeFetcher()
	data := mkvBytes(22, 40*part)
	doc := post(t, f, part, postFile{name: "movie.mkv", data: data})
	f.setMissing(postID("movie.mkv", 10))
	gate := make(chan struct{})
	e := newTestEngine(t, &gatedStatFetcher{fakeFetcher: f, gate: gate}, nil, Options{})
	events := &planEvents{}
	hook := func(id string, nzb []byte, planAfter time.Duration) func(bool, time.Duration) {
		events.add("plan:" + id)
		close(gate)
		return func(healthy bool, elapsed time.Duration) {
			events.add(fmt.Sprintf("verdict:%v", healthy))
		}
	}
	ctx, cancel := context.WithTimeout(core.WithPlanReady(t.Context(), hook), 20*time.Second)
	defer cancel()
	ok, err := e.CheckRelease(ctx, "gone", doc)
	if ok || !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("CheckRelease = %v, %v; want missing", ok, err)
	}
	if got, want := events.list(), []string{"plan:gone", "verdict:false"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestPlanReadySkipsBackgroundChecks(t *testing.T) {
	f := newFakeFetcher()
	doc := post(t, f, 16<<10, postFile{name: "movie.mkv", data: mkvBytes(23, 20*(16<<10))})
	e := newTestEngine(t, f, nil, Options{})
	called := false
	ctx := core.WithPlanReady(t.Context(), func(string, []byte, time.Duration) func(bool, time.Duration) {
		called = true
		return nil
	})
	ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	if ok, err := e.CheckRelease(ctx, "bg", doc); !ok || err != nil {
		t.Fatalf("CheckRelease = %v, %v", ok, err)
	}
	if called {
		t.Fatal("a background check warmed a Play open")
	}
}

func TestPlanReadyConcurrentChecks(t *testing.T) {
	const part = 16 << 10
	f := newFakeFetcher()
	e := newTestEngine(t, f, nil, Options{})
	docs := map[string][]byte{}
	for i := range 4 {
		name := fmt.Sprintf("movie%d.mkv", i)
		docs[name] = post(t, f, part, postFile{name: name, data: mkvBytes(uint64(30+i), 24*part)})
	}
	var mu sync.Mutex
	plans, passed := 0, 0
	var warms sync.WaitGroup
	hook := func(id string, nzb []byte, _ time.Duration) func(bool, time.Duration) {
		mu.Lock()
		plans++
		mu.Unlock()
		warms.Add(1)
		go func() {
			defer warms.Done()
			src, err := e.OpenForProbe(context.Background(), id, nzb)
			if err != nil {
				return
			}
			defer src.Close()
			_, _ = src.(prefetchReader).ReadAtPrefetchContext(context.Background(), make([]byte, part), src.Size()-part)
		}()
		return func(healthy bool, _ time.Duration) {
			if healthy {
				mu.Lock()
				passed++
				mu.Unlock()
			}
		}
	}
	ctx := core.WithPlanReady(t.Context(), hook)
	var wg sync.WaitGroup
	for name, doc := range docs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := e.CheckRelease(ctx, name, doc); !ok || err != nil {
				t.Errorf("CheckRelease(%s) = %v, %v", name, ok, err)
			}
		}()
	}
	wg.Wait()
	warms.Wait()
	if plans != len(docs) || passed != len(docs) {
		t.Fatalf("plans %d, passed %d, want %d", plans, passed, len(docs))
	}
}
