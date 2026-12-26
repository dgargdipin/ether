package playback

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

const reservePart = 128 << 10

type reservePosting struct {
	core.ArticleFetcher
	name    string
	data    []byte
	mu      sync.Mutex
	calls   map[string]int
	stall   chan struct{}
	stalled atomic.Int32
}

func (f *reservePosting) nzb() []byte {
	total := (len(f.data) + reservePart - 1) / reservePart
	file := nntptest.PostedFile{Name: f.name, Subject: fmt.Sprintf(`"%s" yEnc (1/%d)`, f.name, total)}
	for off := 0; off < len(f.data); off += reservePart {
		n := off/reservePart + 1
		file.Segments = append(file.Segments, nntptest.PostedSegment{
			Number: n, MessageID: fmt.Sprintf("%d@test", n), Bytes: min(reservePart, len(f.data)-off) + 400,
		})
	}
	return nntptest.BuildNZB([]nntptest.PostedFile{file}, nntptest.PostOptions{})
}

func (f *reservePosting) BodyPart(ctx context.Context, id string, _ []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	var n int
	if _, err := fmt.Sscanf(id, "%d@test", &n); err != nil {
		return nil, core.ArticlePart{}, err
	}
	f.mu.Lock()
	f.calls[id]++
	f.mu.Unlock()
	if f.stall != nil && prio == core.PriorityPrefetch {
		f.stalled.Add(1)
		defer f.stalled.Add(-1)
		select {
		case <-f.stall:
		case <-ctx.Done():
			return nil, core.ArticlePart{}, ctx.Err()
		}
	}
	lo, hi := (n-1)*reservePart, min(n*reservePart, len(f.data))
	return bytes.Clone(f.data[lo:hi]), core.ArticlePart{
		Name: f.name, FileSize: int64(len(f.data)), Part: n, Total: (len(f.data) + reservePart - 1) / reservePart,
		Begin: int64(lo + 1), End: int64(hi),
	}, nil
}

type prefixCache struct {
	*fakeCache
	parts sync.Map
	limit int64
}

func (c *prefixCache) Get(_ string, i int) ([]byte, bool) {
	v, ok := c.parts.Load(i)
	if !ok {
		return nil, false
	}
	return bytes.Clone(v.([]byte)), true
}

func (c *prefixCache) Put(_ string, i int, b []byte) error {
	c.parts.Store(i, bytes.Clone(b))
	return nil
}

func (c *prefixCache) UsageLimit() int64 { return c.limit }

func (c *prefixCache) Has(_ string, i int) bool                { _, ok := c.parts.Load(i); return ok }
func (c *prefixCache) HasIndexedSegment(id string, i int) bool { return c.Has(id, i) }

// The selected reader must be within the reporting viewer's lead and buffer
// to take over that session's reserve, including on a shared source.
// The cached read must succeed without admitting the generation to Usenet.
func TestDirectPlayCachedPrefix(t *testing.T) {
	for _, kind := range []string{"plain", "rar"} {
		for _, mode := range []string{"batch", "rolling"} {
			for _, scenario := range []string{
				"open", "seek", "cached", "paused", "idle", "cold", "zero cap", "handover", "between reports", "drain", "encoder leaves",
				"shared opening", "shared opening inside lead", "caught up", "remux switch", "unknown switch", "slow seek",
				"cap report first", "cap worker first", "lost duration",
			} {
				t.Run(kind+"/"+mode+"/"+scenario, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) { checkReservePrefix(t, kind, mode, scenario) })
				})
			}
		}
	}
}

func checkReservePrefix(t *testing.T, kind, mode, scenario string) {
	duration := 256 * time.Second
	insideLead := scenario == "shared opening inside lead"
	shared := scenario == "shared opening" || insideLead || scenario == "caught up"
	if shared {
		duration = 1024 * time.Second
	}
	const size = 4 << 20
	f := &reservePosting{name: "movie.mkv", data: decoyMKV(duration, size), calls: make(map[string]int)}
	if kind == "rar" {
		vols, err := archivetest.BuildRAR([]archivetest.RARFile{{Name: f.name, Data: f.data}}, archivetest.RAROptions{Version: 5})
		if err != nil {
			t.Fatal(err)
		}
		f.name, f.data = "movie.rar", vols[0]
	}
	doc := f.nzb()
	cache := &prefixCache{fakeCache: newFakeCache(), limit: -1}
	recoverCap := scenario == "cap report first" || scenario == "cap worker first"
	if scenario == "zero cap" || recoverCap {
		cache.limit = 0
	} else if scenario == "slow seek" || scenario == "lost duration" {
		// Keep ordinary depth near the old reader, short of the cache edge.
		cache.limit = 4 * reservePart
	}
	opts := stream.Options{
		PlaybackReadAhead: 5 * time.Minute, ReadAheadMin: reservePart, ReadAheadMax: reservePart, PrefetchParallel: 1,
	}
	if mode == "rolling" {
		opts.ReadAheadParallel = 16
	}
	e := stream.New(f, cache, opts, nil)
	defer e.Close()
	src, err := e.Open(t.Context(), "movie", doc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	src.(core.PlaybackDurationSetter).SetPlaybackDuration(duration)
	tm := TimeMap{Size: size, Duration: duration}
	var pos time.Duration
	if scenario == "seek" {
		pos = 96 * time.Second
	}
	off := tm.OffsetAt(pos)
	edge := off + 1<<20
	if shared {
		edge = 32 << 10
	}
	if scenario == "cached" {
		edge = size
	}
	if scenario == "cold" || scenario == "zero cap" || recoverCap {
		edge = 0
	}
	if err := e.Prefetch(t.Context(), "movie", doc, 0, edge); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	clear(f.calls)
	s := newSession("play", identity{key: movieKey}, owner, defaultCaps("player"), &core.Title{}, "", time.Now())
	defer s.stopCancel()
	defer s.sources.seal()
	g := &generation{
		ctx: t.Context(), sess: s, src: src, tmap: tm, info: core.MediaInfo{Size: size, Duration: duration},
		res: &core.Resolution{Release: core.Release{ID: "movie", Protocol: core.ProtocolUsenet}, NZB: doc},
	}
	s.cur, s.decision, s.viewerState = g, core.DecisionDirectPlay, "playing"
	s.lastProgressAt = time.Now()
	m := &Manager{
		now: time.Now, log: slog.New(slog.DiscardHandler), deps: Deps{Cache: cache, Engine: e},
		sessions: map[string]*session{s.id: s},
	}
	readFor := func(g *generation, at int64) {
		t.Helper()
		ctx := m.withUsenetRead(t.Context(), g)
		ctx = core.WithPlaybackRead(ctx, core.PlaybackRead{PlayID: g.sess.id})
		if _, err := src.(core.ContextReaderAt).ReadAtContext(ctx, make([]byte, 4096), at); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
	}
	read := func(at int64) { readFor(g, at) }
	if shared {
		// At 4 KiB/s the leader is 512 seconds into the same file,
		// beyond both the 300 second lead and the extra 15 seconds.
		leader := newSession("front", s.ident, owner, defaultCaps("front"), s.title, "", time.Now())
		defer leader.stopCancel()
		defer leader.sources.seal()
		defer leader.reserve.stop()
		defer s.reserve.stop()
		front := &generation{ctx: t.Context(), sess: leader, src: src, tmap: tm, info: g.info, res: g.res}
		leader.cur, leader.decision, leader.viewerState = front, core.DecisionDirectPlay, "playing"
		leader.lastProgressAt = time.Now()
		m.sessions[leader.id] = leader
		f.stall = make(chan struct{})
		ahead := int64(2 << 20)
		if insideLead {
			ahead = 768 << 10 // 192 seconds, inside the trailing viewer's lead
		}
		leaderPos := tm.TimeAt(ahead)
		readFor(front, ahead)
		readFor(front, ahead+4096)
		readFor(front, ahead+64<<10)
		maintainReserveAt(m, leader, leaderPos, "playing")
		synctest.Wait()
		if !front.usesUsenet() || f.stalled.Load() == 0 {
			t.Fatal("expected a cold leading reader with a stalled fill")
		}
		read(0)
		maintainReserveAt(m, s, 0, "playing")
		synctest.Wait()
		driver := src.(core.ReadAheadLeadSetter)
		lead := tm.OffsetAt(300 * time.Second)
		if insideLead {
			if cache.Has("movie", 2) || !driver.DrivingReadAhead(leader.id, 0, lead) {
				t.Fatal("fixture needs an eligible reader inside the lead with an uncached hole")
			}
			if driver.DrivingReadAhead(s.id, 0, lead) || !s.reserve.running {
				t.Fatal("another viewer's cursor displaced the opening reserve across a hole")
			}
		}
		// Let the planner recheck the reader before the leader reports.
		time.Sleep(2 * time.Second)
		maintainReserveAt(m, s, 2*time.Second, "playing")
		synctest.Wait()
		maintainReserveAt(m, leader, leaderPos+time.Second, "playing")
		synctest.Wait()
		close(f.stall)
		synctest.Wait()
		if !cache.Has("movie", int(ahead/reservePart)+7) {
			t.Fatal("leader lost its fill")
		}
		if (scenario == "shared opening" || insideLead) && (!cache.Has("movie", 2) || g.usesUsenet()) {
			t.Fatal("trailing reserve did not cross the cached opening before a demand miss")
		}
		if insideLead {
			if err := e.Prefetch(t.Context(), "movie", doc, 0, ahead+68<<10); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if !driver.DrivingReadAhead(s.id, 0, lead) {
				t.Fatal("a fully cached bridge did not let the shared reader take over")
			}
		}
		if scenario == "caught up" {
			// The leader has read 68 KiB past 512 s. Catch up exactly.
			read(ahead + 68<<10)
			maintainReserveAt(m, s, 529*time.Second, "playing")
			synctest.Wait()
			if s.reserve.generation != nil || g.usesUsenet() {
				t.Fatal("viewer at the leading reader kept a reserve or used a slot")
			}
		}
		for id, n := range f.calls {
			if n > 1 {
				t.Errorf("shared article %s fetched %d times", id, n)
			}
		}
		return
	}
	if scenario == "cold" || scenario == "zero cap" || recoverCap {
		// An uncached read admits the generation. The next read creates
		// the cursor before the first playing report.
		read(2 * reservePart)
		if !g.usesUsenet() {
			t.Fatal("cold read did not claim a slot")
		}
		read(2*reservePart + 4096)
		if recoverCap {
			f.stall = make(chan struct{})
			defer s.reserve.stop()
		}
		pos = 16 * time.Second
		maintainReserveAt(m, s, pos, "playing")
		synctest.Wait()
		if recoverCap {
			if !s.reserve.running || f.stalled.Load() == 0 || cache.Has("movie", 24) {
				t.Fatal("expected a stalled reserve with the engine parked")
			}
			cache.limit = -1
			if scenario == "cap report first" {
				maintainReserveAt(m, s, pos, "playing")
				synctest.Wait()
				if s.reserve.running {
					t.Fatal("unchanged report did not retire the reserve")
				}
			}
			// Otherwise only the worker sees the restored cap. No further
			// read or report can wake the loop in either order.
			close(f.stall)
			synctest.Wait()
			if !cache.Has("movie", 24) {
				t.Fatal("engine did not fill beyond the reserve on cap recovery")
			}
			return
		}
		if scenario == "zero cap" {
			// Beta can request the reserve even if retention is limited.
			if s.reserve.generation != g || !cache.Has("movie", 13) || cache.Has("movie", 24) {
				t.Fatal("zero cap did not leave the reserve alone to fill")
			}
			return
		}
		if s.reserve.generation != nil || !cache.Has("movie", 24) {
			t.Fatal("cold reader did not fill alone")
		}
		return
	}
	if scenario == "seek" {
		read(0)
	}
	read(off)
	if len(f.calls) != 0 || g.usesUsenet() {
		t.Fatal("opening read missed the cache")
	}
	switch scenario {
	case "handover", "between reports", "drain", "encoder leaves", "remux switch", "unknown switch", "slow seek", "lost duration":
		f.stall = make(chan struct{})
		defer s.reserve.stop()
	case "paused":
		s.viewerState = "paused"
	case "idle":
		time.Sleep(time.Hour)
	}
	if (scenario != "idle" && scenario != "paused") != m.sessionCountsForLimit(s, time.Now()) {
		t.Fatal("wrong session liveness")
	}
	if scenario == "remux switch" || scenario == "unknown switch" {
		s.decision = core.DecisionRemux
		if scenario == "unknown switch" {
			s.decision = ""
		}
		maintainReserveAt(m, s, pos, "playing")
		synctest.Wait()
		if !s.reserve.running || f.stalled.Load() == 0 {
			t.Fatal("expected a stalled reserve before direct play")
		}
		s.decision = core.DecisionDirectPlay
	}
	if scenario == "encoder leaves" {
		// Hold a reserve article while the encoder vetoes the lead. The
		// next report can publish a lead, but still has no reader.
		encoder := &session{id: "encoder", decision: core.DecisionRemux, cur: &generation{src: src}}
		m.sessions[encoder.id] = encoder
		maintainReserveAt(m, s, pos, s.viewerState)
		synctest.Wait()
		if !s.reserve.running || len(f.calls) == 0 {
			t.Fatal("vetoed reserve did not start")
		}
		delete(m.sessions, encoder.id)
	}
	maintainReserveAt(m, s, pos, s.viewerState)
	synctest.Wait()
	if g.usesUsenet() {
		t.Fatal("reserve charged a viewer slot")
	}
	if f.stall != nil {
		firstMissing := 0
		for cache.Has("movie", firstMissing) {
			firstMissing++
		}
		if len(f.calls) == 0 || !s.reserve.running {
			t.Fatal("reserve did not start")
		}
		if scenario == "slow seek" || scenario == "lost duration" {
			if scenario == "slow seek" {
				// A buffered seek needs no range read to reset slow delivery.
				for range 4 {
					s.noteFetch(64<<10, 5*time.Second, time.Now())
				}
			} else {
				// Another viewer keeps the shared lead when this one loses duration.
				m.sessions["other"] = &session{cur: &generation{src: src}, viewerState: "playing", decision: core.DecisionDirectPlay}
				g.mu.Lock()
				g.info.Duration = 0
				g.mu.Unlock()
			}
			maintainReserveAt(m, s, 48*time.Second, "playing")
			synctest.Wait()
			// Admit elsewhere, then establish an ordinary reader at 16 s.
			// It matches the opening report but is behind the seek.
			read(3 << 20)
			read(0)
			read(reservePart)
			read(2 * reservePart)
			driver := src.(core.ReadAheadLeadSetter)
			if !driver.DrivingReadAhead(s.id, 0, size) || driver.DrivingReadAhead(s.id, tm.OffsetAt(48*time.Second), size) {
				t.Fatal("expected a reader inside only the old bounds")
			}
			close(f.stall)
			synctest.Wait()
			if !cache.Has("movie", 11) {
				t.Fatal("reserve yielded on stale playhead bounds")
			}
			return
		}
		// A miss elsewhere admits the generation without consuming the
		// stalled article. Read the playhead again with the lead in place.
		read(3 << 20)
		// A second reader can start between progress reports. Its lead
		// must retire the old range before the next article is started.
		if scenario != "handover" {
			read(3<<20 + 4096)
			read(3<<20 + 128<<10)
			read(3<<20 + 256<<10)
			if scenario == "drain" {
				maintainReserveAt(m, s, 208*time.Second, "playing")
				synctest.Wait()
			}
			close(f.stall)
			synctest.Wait()
			if scenario == "drain" && !cache.Has("movie", firstMissing) {
				t.Fatal("handover discarded the outstanding article")
			}
			if s.reserve.running || cache.Has("movie", 11) || !cache.Has("movie", 30) {
				t.Fatal("reserve kept filling behind the new reader")
			}
			return
		}
		joined := e.Stats().Coalesced
		read(4096)
		if e.Stats().Coalesced == joined {
			t.Fatal("engine did not join the stalled reserve fetch")
		}
		maintainReserveAt(m, s, pos, "playing")
		synctest.Wait()
		if s.reserve.generation != nil || s.reserve.running {
			t.Fatal("reader did not take over")
		}
		close(f.stall)
		synctest.Wait()
		if !cache.Has("movie", 24) {
			t.Fatal("engine did not continue past the reserve")
		}
		for id, n := range f.calls {
			if n > 1 {
				t.Errorf("article %s fetched %d times", id, n)
			}
		}
	} else if scenario == "open" || scenario == "seek" {
		// Each article spans eight seconds. The normal 90 s reserve
		// with four seconds of slack ends in the twelfth article.
		last := int(off/reservePart) + 11
		if len(f.calls) == 0 || !cache.Has("movie", last) || cache.Has("movie", last+1) {
			t.Fatalf("want the reserve across the cache edge through segment %d, fetched %v", last, f.calls)
		}
	} else if len(f.calls) != 0 {
		t.Fatalf("unexpected provider fetches: %v", f.calls)
	}
}
