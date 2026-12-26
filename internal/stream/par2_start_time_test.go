package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/par2/par2test"
)

// gatedPar2Fetcher holds PAR2 index article fetches behind gate while letting
// video articles and STAT probes proceed normally. It also records the
// core.StreamKey carried by gated PAR2 fetches.
type gatedPar2Fetcher struct {
	*fakeFetcher
	prefix   string
	gate     chan struct{}
	once     sync.Once
	started  chan struct{}
	mu       sync.Mutex
	par2Keys []any
}

func newGatedPar2Fetcher(f *fakeFetcher, prefix string) *gatedPar2Fetcher {
	return &gatedPar2Fetcher{
		fakeFetcher: f,
		prefix:      prefix,
		gate:        make(chan struct{}),
		started:     make(chan struct{}),
	}
}

func (g *gatedPar2Fetcher) Body(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, error) {
	b, _, err := g.BodyPart(ctx, id, groups, prio)
	return b, err
}

func (g *gatedPar2Fetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if strings.HasPrefix(id, g.prefix) {
		g.mu.Lock()
		g.par2Keys = append(g.par2Keys, core.StreamKey(ctx))
		g.mu.Unlock()
		g.once.Do(func() { close(g.started) })
		select {
		case <-g.gate:
		case <-ctx.Done():
			return nil, core.ArticlePart{}, ctx.Err()
		}
	}
	return g.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

func (g *gatedPar2Fetcher) keys() []any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.par2Keys)
}

// PlanReady must fire as soon as ensurePlanWithCandidate returns, without
// blocking on a slow multi-article PAR2 index fetch in verifyPar2.
func TestPlanReadyFiresBeforeSlowPar2Finishes(t *testing.T) {
	video := mkvBytes(61, 400_000)
	f := newFakeFetcher()
	doc := post(t, f, 100_000,
		postFile{name: "Movie.2024.mkv", data: video},
		postFile{name: "Movie.2024.par2", data: par2Index(16_384, par2test.File{Name: "Movie.2024.mkv", Data: video})},
	)
	gf := newGatedPar2Fetcher(f, "Movie.2024.par2.")
	var closeGate sync.Once
	t.Cleanup(func() { closeGate.Do(func() { close(gf.gate) }) })

	e := newTestEngine(t, gf, nil, Options{HealthSamples: 4})
	events := &planEvents{}
	var verdictCalls atomic.Int32
	hook := func(id string, _ []byte, _ time.Duration) func(bool, time.Duration) {
		events.add("plan:" + id)
		// Only release the gated PAR2 fetch from inside PlanReady: if
		// CheckRelease waited for verifyPar2 first, this would deadlock.
		closeGate.Do(func() { close(gf.gate) })
		return func(healthy bool, _ time.Duration) {
			verdictCalls.Add(1)
			events.add(fmt.Sprintf("verdict:%v", healthy))
		}
	}

	ctx, cancel := context.WithTimeout(core.WithPlanReady(t.Context(), hook), 5*time.Second)
	defer cancel()
	ok, err := e.CheckRelease(ctx, "rel-par2-early", doc)
	if !ok || err != nil {
		t.Fatalf("CheckRelease = (%v, %v), want (true, nil)", ok, err)
	}
	if got, want := events.list(), []string{"plan:rel-par2-early", "verdict:true"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if verdictCalls.Load() != 1 {
		t.Fatalf("verdict called %d times, want 1", verdictCalls.Load())
	}
	if st := e.Stats(); st.Par2Loaded != 1 || st.Par2Verified != 1 || st.Par2Mismatches != 0 {
		t.Fatalf("stats = %+v", st)
	}
	keys := gf.keys()
	if len(keys) == 0 || keys[0] == nil {
		t.Fatalf("PAR2 fetch carried stream keys %v, want non-nil release key", keys)
	}
}

// When PlanReady fires before verifyPar2 and verifyPar2 later discovers
// ErrPar2Mismatch, CheckRelease still rejects with ErrPar2Mismatch and reports
// healthy=false to planVerdict so early_warm is cancelled immediately.
func TestPlanReadyVerdictFalseOnSlowPar2Mismatch(t *testing.T) {
	video := mkvBytes(62, 400_000)
	wrong := bytes.Clone(video)
	wrong[1024] ^= 0x55
	f := newFakeFetcher()
	doc := post(t, f, 100_000,
		postFile{name: "Movie.2024.mkv", data: video},
		postFile{name: "Movie.2024.par2", data: par2Index(16_384, par2test.File{Name: "Movie.2024.mkv", Data: wrong})},
	)
	gf := newGatedPar2Fetcher(f, "Movie.2024.par2.")
	var closeGate sync.Once
	t.Cleanup(func() { closeGate.Do(func() { close(gf.gate) }) })

	e := newTestEngine(t, gf, nil, Options{HealthSamples: 4})
	events := &planEvents{}
	var verdictCalls atomic.Int32
	hook := func(id string, _ []byte, _ time.Duration) func(bool, time.Duration) {
		events.add("plan:" + id)
		closeGate.Do(func() { close(gf.gate) })
		return func(healthy bool, _ time.Duration) {
			verdictCalls.Add(1)
			events.add(fmt.Sprintf("verdict:%v", healthy))
		}
	}

	ctx, cancel := context.WithTimeout(core.WithPlanReady(t.Context(), hook), 5*time.Second)
	defer cancel()
	ok, err := e.CheckRelease(ctx, "rel-par2-mismatch", doc)
	if ok || !errors.Is(err, ErrPar2Mismatch) || !errors.Is(err, core.ErrReleaseRejected) || !IsRejection(err) {
		t.Fatalf("CheckRelease = (%v, %v), want ErrPar2Mismatch rejection", ok, err)
	}
	if got, want := events.list(), []string{"plan:rel-par2-mismatch", "verdict:false"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if verdictCalls.Load() != 1 {
		t.Fatalf("verdict called %d times, want 1", verdictCalls.Load())
	}
	if tr := e.HealthTimings(); !strings.Contains(tr.FailReason, "first 16 KiB MD5") {
		t.Fatalf("fail reason = %q, want first 16 KiB MD5", tr.FailReason)
	}
	if st := e.Stats(); st.Par2Mismatches != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

// Slow/timed-out health checks report both plan_ms and par2_ms in the
// 'release health slow' INFO log and record HealthTrace.Par2.
func TestReleaseHealthSlowLogsPlanAndPar2Ms(t *testing.T) {
	video := mkvBytes(63, 400_000)
	f := newFakeFetcher()
	doc := post(t, f, 100_000,
		postFile{name: "Movie.2024.mkv", data: video},
		postFile{name: "Movie.2024.par2", data: par2Index(16_384, par2test.File{Name: "Movie.2024.mkv", Data: video})},
	)
	gf := newGatedPar2Fetcher(f, "Movie.2024.par2.")
	t.Cleanup(func() { close(gf.gate) })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e := New(gf, nil, Options{HealthSamples: 4}, logger)
	t.Cleanup(func() { _ = e.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	ok, err := e.CheckRelease(ctx, "rel-par2-slow", doc)
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CheckRelease = (%v, %v), want (false, DeadlineExceeded)", ok, err)
	}
	if tr := e.HealthTimings(); tr.Par2 <= 0 {
		t.Fatalf("HealthTimings().Par2 = %v, want > 0", tr.Par2)
	}
	logged := logBuf.String()
	for _, field := range []string{"release health slow", "plan_ms=", "par2_ms=", "stat_ms=", "total_ms="} {
		if !strings.Contains(logged, field) {
			t.Fatalf("slow INFO log missing %q:\n%s", field, logged)
		}
	}
}

// A small tail read near EOF (e.g. MKV Cues) on a large file must not create a
// competing cursor, evict the offset-0 cursor, or schedule speculative fetches
// for the remainder of the tail. Sequential playback already covering the tail
// still advances normally.
func TestTailProbeSkipsReadAheadAndPreservesOpeningCursor(t *testing.T) {
	const (
		part = 1 << 20
		size = 36 << 20
	)
	f := newFakeFetcher()
	doc := post(t, f, part, postFile{name: "remux.mkv", data: mkvBytes(64, size)})
	e := newTestEngine(t, f, nil, Options{
		ReadAheadMin:      4 << 20,
		ReadAheadMax:      64 << 20,
		ReadAheadParallel: 4,
	})
	src := openSource(t, e, "remux-tail", doc).(*source)

	// Opening read at offset 0 creates the opening cursor and boosts its
	// initial window to 2*targetLimit*partSize (8 MiB > ReadAheadMin 4 MiB).
	if _, err := src.ReadAt(make([]byte, 64<<10), 0); err != nil {
		t.Fatalf("opening ReadAt: %v", err)
	}
	src.raWG.Wait()
	src.mu.Lock()
	if len(src.cursors) != 1 || src.cursors[0].requestBegin != 0 {
		src.mu.Unlock()
		t.Fatalf("expected single cursor at offset 0, got %d cursors", len(src.cursors))
	}
	openWindow := src.cursors[0].window
	src.mu.Unlock()
	if openWindow != 8<<20 {
		t.Fatalf("opening window = %d, want %d", openWindow, int64(8<<20))
	}

	// Small tail probe (MKV Cues) at size-2 MiB: reads only the demanded
	// segment, creates no tail cursor, and fetches nothing further toward EOF.
	f.resetCounts()
	tailOff := int64(size - 2<<20)
	if _, err := src.ReadAt(make([]byte, 64<<10), tailOff); err != nil {
		t.Fatalf("tail probe ReadAt: %v", err)
	}
	src.raWG.Wait()
	src.mu.Lock()
	cursors := len(src.cursors)
	reqBegin := src.cursors[0].requestBegin
	src.mu.Unlock()
	if cursors != 1 || reqBegin != 0 {
		t.Fatalf("tail probe disturbed opening cursor: cursors=%d requestBegin=%d", cursors, reqBegin)
	}
	if calls := f.calls(postID("remux.mkv", 35)); calls != 1 {
		t.Fatalf("tail probe demanded part 35 calls = %d, want 1", calls)
	}
	if calls := f.calls(postID("remux.mkv", 36)); calls != 0 {
		t.Fatalf("tail probe speculatively prefetched trailing part 36 (%d calls)", calls)
	}

	// If an existing sequential cursor already covers the tail region, reads
	// there are NOT treated as tail probes.
	src.mu.Lock()
	src.cursors[0].next = size - 3<<20
	src.cursors[0].window = 8 << 20
	src.mu.Unlock()
	if src.isTailProbe(tailOff, 64<<10, size) {
		t.Fatal("isTailProbe returned true for region already covered by an active cursor")
	}
}

// SetPlaybackRate immediately widens an existing opening cursor's window and
// kicks read-ahead without waiting for the next foreground ReadAt.
func TestSetPlaybackRateWidensOpeningCursorWindow(t *testing.T) {
	const (
		part = 1 << 20
		size = 36 << 20
	)
	f := newFakeFetcher()
	doc := post(t, f, part, postFile{name: "remux-rate.mkv", data: mkvBytes(65, size)})
	e := newTestEngine(t, f, nil, Options{
		ReadAheadMin:      4 << 20,
		ReadAheadMax:      64 << 20,
		ReadAheadParallel: 4,
	})
	src := openSource(t, e, "remux-rate", doc).(*source)

	if _, err := src.ReadAt(make([]byte, 64<<10), 0); err != nil {
		t.Fatalf("opening ReadAt: %v", err)
	}
	src.raWG.Wait()

	src.SetPlaybackRate(10_000_000) // 80 Mbps -> 50 MB 5-second window
	src.raWG.Wait()

	src.mu.Lock()
	window := src.cursors[0].window
	frontier := src.cursors[0].frontier
	src.mu.Unlock()
	if window != 50_000_000 {
		t.Fatalf("cursor window after SetPlaybackRate = %d, want 50000000", window)
	}
	if frontier != size {
		t.Fatalf("cursor frontier after SetPlaybackRate = %d, want %d", frontier, int64(size))
	}
}
