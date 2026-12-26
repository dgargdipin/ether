package playback

import (
	"context"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	mbps20 = 2_500_000  // bytes per second
	mbps80 = 10_000_000 // bytes per second
)

// cbrMap is a constant-bitrate two-hour file.
func cbrMap(bytesPerSecond int64) TimeMap {
	return TimeMap{Size: bytesPerSecond * 7200, Duration: 2 * time.Hour}
}

// vbrMap runs at 10 MB/s to 600 s, 40 MB/s to 700 s, then 5 MB/s to the end.
// Its whole-file average (about 5.9 MB/s) is far from the scene at 600 s.
func vbrMap() TimeMap {
	return TimeMap{Size: 10_000_000_000 + 6500*5_000_000, Duration: 2 * time.Hour, Points: []IndexPoint{
		{Offset: 6_000_000_000, Time: 600 * time.Second},
		{Offset: 10_000_000_000, Time: 700 * time.Second},
	}}
}

// The direct-play goal is the time-map delta from the playhead to
// max(floor, read-ahead) later; a lead past the end of the media takes the
// rest of the file. Expected bytes are worked out by hand from each map.
func TestDirectPlayGoalFromTime(t *testing.T) {
	const floor = 90 * time.Second
	for _, tc := range []struct {
		name               string
		tm                 TimeMap
		duration           time.Duration // 0: the map's
		pos, readAhead     time.Duration
		floor              time.Duration // 0: 90 s
		wantFrom, wantSize int64
	}{
		{name: "80 Mbit/s default 5 min", tm: cbrMap(mbps80), pos: 600 * time.Second, readAhead: 5 * time.Minute,
			wantFrom: 6_000_000_000, wantSize: 3_000_000_000},
		{name: "20 Mbit/s default 5 min", tm: cbrMap(mbps20), pos: 600 * time.Second, readAhead: 5 * time.Minute,
			wantFrom: 1_500_000_000, wantSize: 750_000_000},
		{name: "1 min read-ahead keeps the 90 s floor", tm: cbrMap(mbps80), pos: 600 * time.Second, readAhead: time.Minute,
			wantFrom: 6_000_000_000, wantSize: 900_000_000},
		{name: "a 2 min floor", tm: cbrMap(mbps80), pos: 600 * time.Second, readAhead: time.Minute, floor: 2 * time.Minute,
			wantFrom: 6_000_000_000, wantSize: 1_200_000_000},
		{name: "30 min maximum", tm: cbrMap(mbps80), pos: 600 * time.Second, readAhead: 30 * time.Minute,
			wantFrom: 6_000_000_000, wantSize: 18_000_000_000},
		{name: "VBR high-bitrate scene", tm: vbrMap(), pos: 600 * time.Second, readAhead: time.Minute,
			wantFrom: 6_000_000_000, wantSize: 3_600_000_000},
		{name: "VBR scene boundary", tm: vbrMap(), pos: 650 * time.Second, readAhead: time.Minute,
			wantFrom: 8_000_000_000, wantSize: 2_200_000_000},
		{name: "lead past the end", tm: cbrMap(mbps80), pos: 7100 * time.Second, readAhead: 5 * time.Minute,
			wantFrom: 71_000_000_000, wantSize: 1_000_000_000},
		{name: "media shorter than the map", tm: cbrMap(mbps80), duration: 7000 * time.Second, pos: 6900 * time.Second, readAhead: 5 * time.Minute,
			wantFrom: 69_000_000_000, wantSize: 3_000_000_000},
		{name: "media longer than the map", tm: cbrMap(mbps80), duration: 7300 * time.Second, pos: 6950 * time.Second, readAhead: 5 * time.Minute,
			wantFrom: 69_500_000_000, wantSize: 2_500_000_000},
		{name: "negative position plans from the start", tm: cbrMap(mbps80), pos: -5 * time.Second, readAhead: 5 * time.Minute,
			wantFrom: 0, wantSize: 3_000_000_000},
		{name: "largest read-ahead", tm: cbrMap(mbps80), pos: 600 * time.Second, readAhead: math.MaxInt64,
			wantFrom: 6_000_000_000, wantSize: 66_000_000_000},
		{name: "playhead at the end", tm: cbrMap(mbps80), pos: 2 * time.Hour, readAhead: 5 * time.Minute,
			wantFrom: 72_000_000_000, wantSize: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duration := tc.duration
			if duration == 0 {
				duration = tc.tm.Duration
			}
			f := tc.floor
			if f == 0 {
				f = floor
			}
			from, end := directPlayGoal(tc.tm, duration, tc.pos, max(f, tc.readAhead))
			if from != tc.wantFrom || end-from != tc.wantSize {
				t.Fatalf("goal [%d, %d) = %d bytes, want %d bytes from %d", from, end, end-from, tc.wantSize, tc.wantFrom)
			}
		})
	}
}

type goalCall struct {
	position int64
	release  string
	lead     int64
	accepted bool
}

// goalEngine opens sources whose read-ahead takes a goal, recording every
// goal published.
type goalEngine struct {
	*fakeEngine
	refuse bool
	goals  chan goalCall

	mu     sync.Mutex
	events []string // goal, withdraw, pause, resume, release in order
}

func (e *goalEngine) note(ev string) {
	e.mu.Lock()
	e.events = append(e.events, ev)
	e.mu.Unlock()
}

// takeEvents returns the events since the last call.
func (e *goalEngine) takeEvents() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.events
	e.events = nil
	return out
}

func (e *goalEngine) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	src, err := e.fakeEngine.Open(ctx, releaseID, nzb)
	if err != nil {
		return nil, err
	}
	return &goalFakeSource{fakeSource: src.(*fakeSource), e: e}, nil
}

type goalFakeSource struct {
	*fakeSource
	e       *goalEngine
	driving atomic.Bool
	drive   func() bool
}

func (s *goalFakeSource) SetPlaybackPaused(paused bool) {
	if paused {
		s.e.note("pause")
	} else {
		s.e.note("resume")
	}
}

func (s *goalFakeSource) ReleasePausedBuffers() { s.e.note("release") }

func (s *goalFakeSource) DrivingReadAhead(string, int64, int64) bool {
	if s.drive != nil {
		return s.drive()
	}
	return s.driving.Load()
}

func (s *goalFakeSource) SetReadAheadLead(position, n int64) bool {
	s.driving.Store(n > 0 && !s.e.refuse)
	if n > 0 {
		s.e.note("goal")
	} else {
		s.e.note("withdraw")
	}
	select {
	case s.e.goals <- goalCall{release: s.rel.ID, position: position, lead: n, accepted: !s.e.refuse}:
	default:
		panic("goal calls not drained")
	}
	return !s.e.refuse
}

// limitCache counts reads of the cache's limit and room.
type limitCache struct {
	*fakeCache
	reads atomic.Int32
}

func (c *limitCache) UsageLimit() int64     { c.reads.Add(1); return 1 << 40 }
func (c *limitCache) AdmissibleRoom() int64 { c.reads.Add(1); return 1 << 40 }

func goalHarness(t *testing.T, refuse bool, rels ...*fakeRelease) (*harness, *goalEngine, *limitCache) {
	t.Helper()
	var e *goalEngine
	var cache *limitCache
	if len(rels) == 0 {
		rels = []*fakeRelease{mkv("A", 100_000_000, 100*time.Second)}
	}
	h := newHarness(t, rels, []string{rels[0].ID}, func(h *harness, _ *Options) {
		e = &goalEngine{fakeEngine: h.engine, refuse: refuse, goals: make(chan goalCall, 64)}
		h.testEngine = e
		cache = &limitCache{fakeCache: h.cache}
		h.testCache = cache
	})
	return h, e, cache
}

// prepareDirect prepares a session that has started direct play, the only
// delivery that takes a lead.
func prepareDirect(h *harness, client string) *core.PlaySession {
	h.t.Helper()
	ps := h.prepare(owner, movieKey, client)
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
	return ps
}

// nextGoal returns the next goal published, failing rather than waiting
// when there is none: goals are published inside the progress report.
func nextGoal(t *testing.T, e *goalEngine) goalCall {
	t.Helper()
	select {
	case g := <-e.goals:
		return g
	default:
		t.Fatal("the progress report published no goal")
		return goalCall{}
	}
}

func drainGoals(e *goalEngine) {
	for {
		select {
		case <-e.goals:
		default:
			return
		}
	}
}

func testReserveRequest(s *session, position time.Duration, state string) reserveRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserveRequestLocked(position, state)
}

func maintainReserveAt(m *Manager, s *session, position time.Duration, state string) {
	m.maintainReserve(s, testReserveRequest(s, position, state))
}

// reserveStarted reports whether playback's own reserve holds or runs a
// window for the session's current source.
func reserveStarted(h *harness, id string) bool {
	s := h.m.lookup(id)
	g := s.current()
	s.reserve.mu.Lock()
	defer s.reserve.mu.Unlock()
	return g != nil && s.reserve.generation == g
}

// Direct play hands the lead to a source that takes a goal: the goal runs
// from the playhead to five minutes later (to the end of this 100 s file),
// playback starts no reserve of its own, and the report reads nothing from
// the cache.
func TestDirectPlayPublishesTheGoalAndStartsNoReserve(t *testing.T) {
	h, e, cache := goalHarness(t, false)
	ps := prepareDirect(h, "goal")
	drainGoals(e)
	reads := cache.reads.Load()
	h.m.PlaybackProgress(owner.ID, "goal", movieKey, 10*time.Second, "playing")
	g := nextGoal(t, e)
	if g.release != "A" || g.position != 10_000_000 || g.lead != 90_000_000 {
		t.Fatalf("goal %+v, want [10 MB, end of file) of A", g)
	}
	if reserveStarted(h, ps.ID) {
		t.Fatal("playback started its own reserve for a source that took the goal")
	}
	if n := cache.reads.Load() - reads; n != 0 {
		t.Fatalf("the progress report read the cache %d times", n)
	}
	// A later report moves the goal with the playhead.
	h.m.PlaybackProgress(owner.ID, "goal", movieKey, 20*time.Second, "playing")
	if g := nextGoal(t, e); g.position != 20_000_000 || g.lead != 80_000_000 {
		t.Fatalf("goal after 10 s of play %+v", g)
	}
}

// An encoder session gets no goal and keeps the reserve exactly as before;
// so does a direct play whose source does not take the goal.
func TestGoalOnlyForDirectPlayOnSourcesThatTakeIt(t *testing.T) {
	t.Run("encoder session", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		ps := prepareDirect(h, "remux")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
		drainGoals(e)
		h.m.PlaybackProgress(owner.ID, "remux", movieKey, 10*time.Second, "playing")
		select {
		case g := <-e.goals:
			if g.lead > 0 {
				t.Fatalf("an encoder session got a goal %+v", g)
			}
		default:
		}
		if !reserveStarted(h, ps.ID) {
			t.Fatal("an encoder session lost its reserve")
		}
		// Back to direct play: the goal returns and the reserve stops.
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
		h.m.PlaybackProgress(owner.ID, "remux", movieKey, 12*time.Second, "playing")
		if g := nextGoal(t, e); g.lead <= 0 {
			t.Fatalf("direct play again published %+v", g)
		}
		if reserveStarted(h, ps.ID) {
			t.Fatal("the encoder reserve survived the return to direct play")
		}
	})
	t.Run("no delivery decision yet", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		ps := h.prepare(owner, movieKey, "undecided")
		drainGoals(e)
		h.m.PlaybackProgress(owner.ID, "undecided", movieKey, 10*time.Second, "playing")
		select {
		case g := <-e.goals:
			t.Fatalf("a session with no delivery decision got a lead %+v", g)
		default:
		}
		if !reserveStarted(h, ps.ID) {
			t.Fatal("a session with no delivery decision lost the reserve")
		}
	})
	t.Run("source refuses the goal", func(t *testing.T) {
		h, e, _ := goalHarness(t, true)
		ps := prepareDirect(h, "refused")
		drainGoals(e)
		h.m.PlaybackProgress(owner.ID, "refused", movieKey, 10*time.Second, "playing")
		if g := nextGoal(t, e); g.accepted {
			t.Fatal("fixture: the goal was taken")
		}
		if !reserveStarted(h, ps.ID) {
			t.Fatal("a source that refused the goal got no reserve")
		}
	})
}

// The manager sizes the goal from the owner's read-ahead above the handoff
// floor: 1 minute keeps the 90 s floor, 10 minutes is 10 minutes.
func TestDirectPlayGoalFollowsTheReadAheadAboveTheFloor(t *testing.T) {
	for _, tc := range []struct {
		minutes  int
		wantSize int64
	}{{1, 90_000_000}, {5, 300_000_000}, {10, 600_000_000}} {
		h, e, _ := goalHarness(t, false, mkv("A", 1_000_000_000, 1000*time.Second))
		minutes := tc.minutes
		h.cfg.Cache.PlaybackReadAheadMinutes = &minutes
		h.m.SetConfig(h.cfg)
		prepareDirect(h, "floor")
		drainGoals(e)
		h.m.PlaybackProgress(owner.ID, "floor", movieKey, 100*time.Second, "playing")
		if g := nextGoal(t, e); g.lead != tc.wantSize {
			t.Fatalf("%d min read-ahead: lead %d, want %d bytes", tc.minutes, g.lead, tc.wantSize)
		}
	}
}

// A viewer that pauses or stops withdraws the lead unless another viewer of
// the backend is playing, and the next playing report republishes it; a
// change to an encoder withdraws it at once.
func TestDirectPlayGoalLifecycle(t *testing.T) {
	has := func(evs []string, ev string) bool { return slices.Contains(evs, ev) }
	t.Run("pause withdraws, resume republishes", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		ps := prepareDirect(h, "pause")
		h.m.PlaybackProgress(owner.ID, "pause", movieKey, 10*time.Second, "playing")
		e.takeEvents()
		h.m.PlaybackProgress(owner.ID, "pause", movieKey, 11*time.Second, "paused")
		if evs := e.takeEvents(); !has(evs, "withdraw") || has(evs, "goal") {
			t.Fatalf("events on pause %v, want the goal withdrawn", evs)
		}
		if reserveStarted(h, ps.ID) {
			t.Fatal("a pause started the reserve")
		}
		h.m.PlaybackProgress(owner.ID, "pause", movieKey, 11*time.Second, "playing")
		if evs := e.takeEvents(); !has(evs, "resume") || !has(evs, "goal") {
			t.Fatalf("events on resume %v, want the source resumed and the goal published", evs)
		}
	})
	t.Run("a timeline pause withdraws", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		prepareDirect(h, "timeline")
		h.m.PlaybackProgress(owner.ID, "timeline", movieKey, 10*time.Second, "playing")
		e.takeEvents()
		h.m.Timeline(owner.ID, movieKey, "paused")
		if evs := e.takeEvents(); !has(evs, "withdraw") {
			t.Fatalf("events on a timeline pause %v, want the lead withdrawn", evs)
		}
	})
	t.Run("stop from pause withdraws", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		prepareDirect(h, "stop")
		h.m.PlaybackProgress(owner.ID, "stop", movieKey, 10*time.Second, "playing")
		h.m.PlaybackProgress(owner.ID, "stop", movieKey, 11*time.Second, "paused")
		e.takeEvents()
		h.m.PlaybackProgress(owner.ID, "stop", movieKey, 11*time.Second, "stopped")
		evs := e.takeEvents()
		if w := slices.Index(evs, "withdraw"); w < 0 || has(evs[w:], "goal") {
			t.Fatalf("events on stop %v, want the lead withdrawn and not republished", evs)
		}
	})
	t.Run("direct play then remux", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		ps := prepareDirect(h, "switch")
		h.m.PlaybackProgress(owner.ID, "switch", movieKey, 10*time.Second, "playing")
		e.takeEvents()
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
		if evs := e.takeEvents(); !has(evs, "withdraw") {
			t.Fatalf("events on the change to remux %v, want the goal withdrawn at once", evs)
		}
	})
	// A second holder attaching withdraws the lead at once; a direct-play
	// report puts it back unless a session on the backend is not direct play.
	for _, second := range []core.DecisionKind{core.DecisionDirectPlay, core.DecisionRemux} {
		t.Run("a second holder attaching: "+string(second), func(t *testing.T) {
			h, e, _ := goalHarness(t, false)
			direct := prepareDirect(h, "direct")
			h.m.PlaybackProgress(owner.ID, "direct", movieKey, 10*time.Second, "playing")
			e.takeEvents()
			other := prepareDirect(h, "other")
			if h.m.lookup(direct.ID).current().src != h.m.lookup(other.ID).current().src {
				t.Fatal("fixture: the two sessions do not share the backend")
			}
			if evs := e.takeEvents(); !has(evs, "withdraw") {
				t.Fatalf("events on attach %v, want the lead withdrawn at once", evs)
			}
			h.m.SetDecision(other.ID, core.Decision{Kind: second})
			e.takeEvents()
			h.m.PlaybackProgress(owner.ID, "direct", movieKey, 12*time.Second, "playing")
			wantLead := second == core.DecisionDirectPlay
			if evs := e.takeEvents(); has(evs, "goal") != wantLead || has(evs, "withdraw") == wantLead {
				t.Fatalf("events %v, want a lead: %v (else withdrawn by the report)", evs, wantLead)
			}
			if reserveStarted(h, direct.ID) == wantLead {
				t.Fatalf("reserve running %v with a lead %v", !wantLead, wantLead)
			}
		})
	}
	t.Run("one of two viewers pausing or stopping keeps the other's lead, the last one withdraws it", func(t *testing.T) {
		h, e, _ := goalHarness(t, false)
		prepareDirect(h, "first")
		prepareDirect(h, "second")
		h.m.PlaybackProgress(owner.ID, "first", movieKey, 10*time.Second, "playing")
		h.m.PlaybackProgress(owner.ID, "second", movieKey, 10*time.Second, "playing")
		e.takeEvents()
		h.m.PlaybackProgress(owner.ID, "second", movieKey, 11*time.Second, "paused")
		h.m.PlaybackProgress(owner.ID, "second", movieKey, 11*time.Second, "stopped")
		if evs := e.takeEvents(); has(evs, "withdraw") {
			t.Fatalf("events %v, want the other viewer's lead kept", evs)
		}
		h.m.PlaybackProgress(owner.ID, "first", movieKey, 12*time.Second, "paused")
		if evs := e.takeEvents(); !has(evs, "withdraw") {
			t.Fatalf("events %v, want the lead withdrawn once no viewer plays", evs)
		}
	})
}

func TestDirectPlayLeadWithdrawal(t *testing.T) {
	for _, reason := range []string{"inactive", "cache off", "no cache", "zero read-ahead", "lost duration", "shared lost duration", "disable shared", "end"} {
		t.Run(reason, func(t *testing.T) {
			h, e, _ := goalHarness(t, false)
			ps := prepareDirect(h, "lead")
			s := h.m.lookup(ps.ID)
			if reason == "shared lost duration" || reason == "disable shared" {
				prepareDirect(h, "other")
				h.m.PlaybackProgress(owner.ID, "other", movieKey, 10*time.Second, "playing")
			}
			drainGoals(e)
			h.m.PlaybackProgress(owner.ID, "lead", movieKey, 10*time.Second, "playing")
			if nextGoal(t, e).lead <= 0 {
				t.Fatal("missing initial lead")
			}
			g := s.current()
			switch reason {
			case "inactive":
				s.rawTicket = true
			case "cache off", "disable shared":
				h.cfg.Cache.Mode = "off"
				h.m.SetConfig(h.cfg)
				if nextGoal(t, e).lead != 0 {
					t.Fatal("config disable kept lead")
				}
				drainGoals(e)
			case "no cache":
				h.m.deps.Cache = nil
			case "zero read-ahead":
				zero := 0
				h.cfg.Cache.PlaybackReadAheadMinutes = &zero
				h.m.SetConfig(h.cfg)
				if nextGoal(t, e).lead != 0 {
					t.Fatal("config disable kept lead")
				}
			case "lost duration", "shared lost duration":
				g.mu.Lock()
				g.info.Duration = 0
				g.mu.Unlock()
			case "end":
				if h.m.publishReadAheadLead(s, testReserveRequest(s, 100*time.Second, "playing"), h.m.reserveConfigVersion.Load(), 100*time.Second, time.Minute) != nil {
					t.Error("zero lead suppressed reserve")
				}
			}
			if reason != "end" {
				maintainReserveAt(h.m, s, 11*time.Second, "playing")
			}
			if reason == "shared lost duration" {
				select {
				case got := <-e.goals:
					t.Fatalf("other viewer lost lead: %+v", got)
				default:
				}
			} else if nextGoal(t, e).lead != 0 {
				t.Fatal("lead remained")
			}
		})
	}
}

func TestStaleReserveReportCannotRepublishLead(t *testing.T) {
	for _, action := range []string{"stop", "encoder"} {
		t.Run(action, func(t *testing.T) {
			h, e, _ := goalHarness(t, false)
			ps := prepareDirect(h, "viewer")
			h.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
			s := h.m.lookup(ps.ID)
			inFlight := testReserveRequest(s, 10*time.Second, "playing")
			drainGoals(e)
			if action == "stop" {
				h.m.PlaybackSessionProgress(ps.ID, 11*time.Second, "stopped")
			} else {
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
			}
			if got := nextGoal(t, e); got.lead != 0 {
				t.Fatalf("withdrawal published a lead: %+v", got)
			}
			h.m.maintainReserve(s, inFlight)
			select {
			case got := <-e.goals:
				t.Fatalf("stale report mutated the withdrawn lead: %+v", got)
			default:
			}
		})
	}
}

func TestStaleHandoverKeepsReplacementReserve(t *testing.T) {
	h, _, _ := goalHarness(t, false)
	ps := prepareDirect(h, "viewer")
	h.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
	s := h.m.lookup(ps.ID)
	old := s.current()
	source := old.src.(*goalFakeSource)
	entered, unblock, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	source.drive = func() bool {
		close(entered)
		<-unblock
		return true
	}
	report := testReserveRequest(s, 10*time.Second, "playing")
	go func() {
		defer close(done)
		h.m.maintainReserve(s, report)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(unblock)
		<-done
		t.Fatal("the old report did not check handover")
	}
	// Install the state of a newer adaptive reserve, which has no Usenet
	// handover report and must keep running after the old driver returns.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	replacement := &generation{}
	s.mu.Lock()
	s.cur = replacement
	s.reserve.mu.Lock()
	s.reserve.generation, s.reserve.ctx, s.reserve.cancel = replacement, ctx, cancel
	s.reserve.running = true
	s.reserve.mu.Unlock()
	s.mu.Unlock()
	close(unblock)
	<-done
	s.mu.Lock()
	s.cur = old
	s.mu.Unlock()
	s.reserve.mu.Lock()
	kept := s.reserve.generation == replacement && s.reserve.running && s.reserve.ctx == ctx
	s.reserve.mu.Unlock()
	if !kept || ctx.Err() != nil {
		t.Fatal("stale handover discarded or cancelled the replacement reserve")
	}
}

func TestReadAheadReductionWithdrawsLead(t *testing.T) {
	h, e, _ := goalHarness(t, false, mkv("A", 100_000_000, 10*time.Minute))
	ps := prepareDirect(h, "viewer")
	h.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
	before := nextGoal(t, e).lead
	minutes := 1
	h.cfg.Cache.PlaybackReadAheadMinutes = &minutes
	h.m.SetConfig(h.cfg)
	if got := nextGoal(t, e).lead; got != 0 {
		t.Fatalf("reducing the lead left %d bytes published", got)
	}
	h.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
	if after := nextGoal(t, e).lead; after <= 0 || after >= before {
		t.Fatalf("next report used %d bytes after reducing %d", after, before)
	}
}

func TestParkedHolderCannotVetoOrKeepReadAheadLead(t *testing.T) {
	h, e, _ := goalHarness(t, false)
	player := prepareDirect(h, "player")
	parked := prepareDirect(h, "parked")
	h.m.PlaybackSessionProgress(parked.ID, 10*time.Second, "playing")
	h.m.SetDecision(parked.ID, core.Decision{Kind: core.DecisionRemux})
	if !h.m.MarkSurfacePrepared(parked.ID) {
		t.Fatal("could not park sibling")
	}
	s := h.m.lookup(parked.ID)
	if player.Source != s.current().src || s.viewerState != "playing" {
		t.Fatal("fixture needs a parked holder of the same source with a playing report")
	}
	drainGoals(e)
	h.m.PlaybackSessionProgress(player.ID, 10*time.Second, "playing")
	if nextGoal(t, e).lead <= 0 {
		t.Fatal("parked encoder vetoed the live viewer's lead")
	}
	h.m.PlaybackSessionProgress(player.ID, 11*time.Second, "stopped")
	if nextGoal(t, e).lead != 0 {
		t.Fatal("parked holder kept the lead after the last viewer stopped")
	}
}

func TestSurfaceWithdrawalKeepsLiveSiblingLead(t *testing.T) {
	for _, action := range []string{"park", "remux after parking", "remux after stopping"} {
		t.Run(action, func(t *testing.T) {
			h, e, _ := goalHarness(t, false)
			player := prepareDirect(h, "player")
			sibling := prepareDirect(h, "sibling")
			if player.Source != h.m.lookup(sibling.ID).current().src {
				t.Fatal("fixture needs two holders of the same source")
			}
			h.m.PlaybackSessionProgress(sibling.ID, 10*time.Second, "playing")
			switch action {
			case "remux after parking":
				if !h.m.MarkSurfacePrepared(sibling.ID) {
					t.Fatal("could not park sibling")
				}
			case "remux after stopping":
				h.m.PlaybackSessionProgress(sibling.ID, 11*time.Second, "stopped")
			}
			drainGoals(e)
			h.m.PlaybackSessionProgress(player.ID, 12*time.Second, "playing")
			if nextGoal(t, e).lead <= 0 {
				t.Fatal("live viewer did not publish a lead")
			}
			if action == "park" {
				if !h.m.MarkSurfacePrepared(sibling.ID) {
					t.Fatal("could not park sibling")
				}
			} else {
				h.m.SetDecision(sibling.ID, core.Decision{Kind: core.DecisionRemux})
			}
			select {
			case got := <-e.goals:
				t.Fatalf("inactive sibling changed the live viewer's lead: %+v", got)
			default:
			}
		})
	}
}

func TestProgressWithdrawalSurvivesUnrelatedConfigChange(t *testing.T) {
	for _, state := range []string{"paused", "stopped"} {
		t.Run(state, func(t *testing.T) {
			h, e, _ := goalHarness(t, false)
			ps := prepareDirect(h, "viewer")
			h.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
			if nextGoal(t, e).lead <= 0 {
				t.Fatal("viewer did not publish a lead")
			}
			s := h.m.lookup(ps.ID)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.mu.Lock()
			s.setViewerStateLocked(state, h.m.now())
			q := s.reserveRequestLocked(11*time.Second, state)
			s.reserve.mu.Lock()
			s.reserve.generation, s.reserve.ctx, s.reserve.cancel = q.generation, ctx, cancel
			s.reserve.running = true
			s.reserve.mu.Unlock()
			s.mu.Unlock()

			version := h.m.reserveConfigVersion.Load()
			h.cfg.Server.DefaultStreamLimit++
			h.m.SetConfig(h.cfg)
			if h.m.reserveConfigVersion.Load() == version || ctx.Err() != nil {
				t.Fatal("fixture needs a config change that leaves the reserve running")
			}
			h.m.clearReserveRequest(s, q, version, true, false)
			if ctx.Err() == nil || reserveStarted(h, ps.ID) {
				t.Fatal("progress did not cancel and clear the reserve")
			}
			if got := nextGoal(t, e).lead; got != 0 {
				t.Fatalf("progress left a lead of %d bytes", got)
			}
		})
	}
}
