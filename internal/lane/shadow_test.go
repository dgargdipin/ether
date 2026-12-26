package lane

import (
	"context"
	"fmt"
	"log/slog"
	"math/bits"
	"strings"
	"sync"
	"testing"
	"time"
)

// useRecorder gives the test a fresh recorder and a clock it moves itself.
func useRecorder(t *testing.T) (*recorder, *time.Time) {
	t.Helper()
	oldShadow, oldNow := shadow, now
	clock := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	shadow, now = newRecorder(), func() time.Time { return clock }
	t.Cleanup(func() { shadow, now = oldShadow, oldNow })
	return shadow, &clock
}

type logLine struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureHandler struct {
	mu    sync.Mutex
	lines []logLine
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *captureHandler) WithGroup(string) slog.Handler            { return h }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	line := logLine{level: r.Level, msg: r.Message, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool { line.attrs[a.Key] = a.Value.String(); return true })
	h.mu.Lock()
	h.lines = append(h.lines, line)
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) all() []logLine {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]logLine(nil), h.lines...)
}

var playRead = FromMarks(MarkExplicitPlay, PurposePlayback)

func TestShadowMatchIsOnlyCounted(t *testing.T) {
	rc, _ := useRecorder(t)
	Shadow(SiteCallAdd, playRead, Add, AddOnly, Yes)
	if rc.same[SiteCallAdd][Play].Load() != 1 || rc.differ[SiteCallAdd][Play].Load() != 0 || len(rc.events) != 0 {
		t.Fatalf("a match must only be counted: same %d differ %d events %d",
			rc.same[SiteCallAdd][Play].Load(), rc.differ[SiteCallAdd][Play].Load(), len(rc.events))
	}
	if n := testing.AllocsPerRun(100, func() { Shadow(SiteCallAdd, playRead, Add, AddOnly, Yes) }); n != 0 {
		t.Fatalf("the match path allocated %v times", n)
	}
}

func TestShadowDifferenceIsLoggedOncePerKeyPerHour(t *testing.T) {
	rc, clock := useRecorder(t)
	ask := FromMarks(MarkHealthCheck, PurposeConsole)
	for range 3 {
		Shadow(SiteCallAdd, ask, Add, AddOnly, Yes)
	}
	if got := rc.differ[SiteCallAdd][Ask].Load(); got != 3 {
		t.Fatalf("differ = %d, want 3", got)
	}
	if len(rc.events) != 1 {
		t.Fatalf("one key gave %d lines, want 1", len(rc.events))
	}
	// Another key is not held back by the first.
	Shadow(SiteCallAdd, ask, Add, CacheChecked, No)
	if len(rc.events) != 2 {
		t.Fatalf("a second key gave no line")
	}
	*clock = clock.Add(logEvery)
	Shadow(SiteCallAdd, ask, Add, AddOnly, Yes)
	if len(rc.events) != 3 {
		t.Fatalf("a due key gave no line")
	}
	<-rc.events
	<-rc.events
	if ev := <-rc.events; ev.held != 2 || ev.today != Yes || ev.table != No || ev.frames == 0 {
		t.Fatalf("due line: %+v, want 2 repeats, today yes, table no and the caller's frames", ev)
	}
}

func TestShadowNeverBlocks(t *testing.T) {
	rc, _ := useRecorder(t)
	// Nobody reads the events: every distinct key past the buffer is dropped.
	for c := range numClasses {
		for p := range numPurposes {
			for m := range Marks(1 << numMarks) {
				Shadow(SiteCallAdd, Read{Lane: Background, Marks: m, Purpose: p}, Add, c, Yes)
			}
		}
	}
	if rc.dropped.Load() == 0 && rc.overflow.Load() == 0 {
		t.Fatal("a full buffer must drop, not block")
	}
}

func TestDroppedLineStaysDue(t *testing.T) {
	rc, _ := useRecorder(t)
	for i := range cap(rc.events) {
		Shadow(SiteCallAdd, Read{Lane: Background, Marks: Marks(i)}, Add, AddOnly, Yes)
	}
	r := Read{Lane: Background, Purpose: PurposeFeed}
	for range 3 {
		Shadow(SiteCallAdd, r, Add, AddOnly, Yes) // buffer full: dropped, no frames read, turn unspent
	}
	if s := rc.slot(packKey(false, SiteCallAdd, r, Add, AddOnly, Yes, No)); s.due.Load() != 0 {
		t.Fatal("a line dropped on a full buffer spent the key's hourly turn")
	}
	<-rc.events
	Shadow(SiteCallAdd, r, Add, AddOnly, Yes) // still due: sent now
	if rc.dropped.Load() != 3 || len(rc.events) != cap(rc.events) {
		t.Fatalf("dropped=%d queued=%d: a dropped line must not spend the hour", rc.dropped.Load(), len(rc.events))
	}
	for len(rc.events) > 1 {
		<-rc.events
	}
	if ev := <-rc.events; ev.read != r || ev.held != 3 {
		t.Fatalf("got %+v, want the dropped key with three repeats", ev)
	}
}

func TestKeyKeepsEveryField(t *testing.T) {
	for _, f := range []struct {
		name  string
		count int
		bits  int
	}{
		{"cells", int(numCells), keyCellBits}, {"marks", int(numMarks), keyMarkBits}, {"sites", int(numSites), keySiteBits},
		{"actions", int(numActions), keyActionBits}, {"classes", int(numClasses), keyClassBits},
		{"purposes", int(numPurposes), keyPurposeBits}, {"lanes", int(numLanes), keyLaneBits},
	} {
		limit := 1 << f.bits
		if f.name == "marks" {
			limit = f.bits // one bit per mark
		}
		if f.count > limit {
			t.Fatalf("%s outgrew their width in packKey: %d > %d", f.name, f.count, limit)
		}
	}
	base := Read{Lane: Prepare, Purpose: PurposePlayback}
	seen := map[uint64]string{}
	for i, r := range []Read{base, {Lane: Prepare, Purpose: PurposePlayback, Live: true}, {Lane: Prepare, Purpose: PurposePlayback, Asked: true},
		{Lane: Prepare, Purpose: PurposePlayback, Granted: true}, {Lane: Prepare, Purpose: PurposePlayback, CachedOnly: true}} {
		k := packKey(false, numSites-1, r, numActions-1, numClasses-1, numCells-1, numCells-1)
		if prev, ok := seen[k]; ok {
			t.Fatalf("read %d shares a key with %s", i, prev)
		}
		seen[k] = fmt.Sprint(i)
	}
}

// TestKeyFieldsDoNotOverlap sets one field at a time to every bit it may
// use and checks no two fields share a bit, and that bit 63 is the marker.
func TestKeyFieldsDoNotOverlap(t *testing.T) {
	zero := packKey(false, 0, Read{}, 0, 0, 0, 0)
	allMarks := Marks(1<<numMarks - 1)
	fields := map[string]uint64{
		"unmarked": packKey(true, 0, Read{}, 0, 0, 0, 0),
		"table":    packKey(false, 0, Read{}, 0, 0, 0, 1<<keyCellBits-1),
		"today":    packKey(false, 0, Read{}, 0, 0, 1<<keyCellBits-1, 0),
		"class":    packKey(false, 0, Read{}, 0, Class(1<<keyClassBits-1), 0, 0),
		"purpose":  packKey(false, 0, Read{Purpose: Purpose(1<<keyPurposeBits - 1)}, 0, 0, 0, 0),
		"marks":    packKey(false, 0, Read{Marks: allMarks}, 0, 0, 0, 0),
		"lane":     packKey(false, 0, Read{Lane: Lane(1<<keyLaneBits - 1)}, 0, 0, 0, 0),
		"site":     packKey(false, Site(1<<keySiteBits-1), Read{}, 0, 0, 0, 0),
		"action":   packKey(false, 0, Read{}, Action(1<<keyActionBits-1), 0, 0, 0),
		"flags":    packKey(false, 0, Read{Live: true, Asked: true, Granted: true, CachedOnly: true}, 0, 0, 0, 0),
	}
	if zero != 1<<63 {
		t.Fatalf("empty key %#x, want only bit 63", zero)
	}
	widths := map[string]int{"unmarked": 1, "table": keyCellBits, "today": keyCellBits, "class": keyClassBits, "purpose": keyPurposeBits, "marks": int(numMarks), "lane": keyLaneBits, "site": keySiteBits, "action": keyActionBits, "flags": keyFlagCount}
	owner := map[int]string{}
	for name, k := range fields {
		// A field hitting the marker loses a bit when the marker is removed.
		if got := bits.OnesCount64(k &^ zero); got != widths[name] {
			t.Errorf("%s sets %d distinct data bits, want %d", name, got, widths[name])
		}
		for b := range 64 {
			if (k&^zero)&(1<<b) == 0 {
				continue
			}
			if other, ok := owner[b]; ok {
				t.Errorf("bit %d is shared by %s and %s", b, other, name)
			}
			owner[b] = name
		}
	}
}

// TestEveryMarkSetAndLanePacksUniquely packs every combination of marks
// with every lane: two different reads must never share a key.
func TestEveryMarkSetAndLanePacksUniquely(t *testing.T) {
	seen := make(map[uint64][2]int, int(numLanes)<<numMarks)
	for l := range numLanes {
		for m := range Marks(1 << numMarks) {
			k := packKey(false, numSites-1, Read{Lane: l, Marks: m, Purpose: numPurposes - 1}, numActions-1, numClasses-1, numCells-1, numCells-1)
			if prev, ok := seen[k]; ok {
				t.Fatalf("lane %s marks %b shares a key with lane %s marks %b", l, m, Lane(prev[0]), prev[1])
			}
			seen[k] = [2]int{int(l), int(m)}
		}
	}
	for _, m := range []Marks{MarkKeepAdd, MarkKeptBackground} {
		if packKey(false, 0, Read{Marks: m}, 0, 0, 0, 0) == packKey(false, 0, Read{Lane: BackgroundKept}, 0, 0, 0, 0) {
			t.Fatalf("mark %b packs like a lane", m)
		}
	}
}

func TestShadowCensusOfUnmarkedPlay(t *testing.T) {
	rc, _ := useRecorder(t)
	unmarked := FromMarks(0, PurposeOther)
	Shadow(SiteCallAdd, unmarked, Add, AddOnly, Yes)
	if rc.unmarked[SiteCallAdd].Load() != 1 || rc.same[SiteCallAdd][Play].Load() != 1 {
		t.Fatal("an unmarked Play that matches is still counted by the census")
	}
	ev := <-rc.events
	if !ev.unmarked || !strings.Contains(callers(ev.pc[:ev.frames]), "TestShadowCensusOfUnmarkedPlay") {
		t.Fatalf("census line does not name the caller: %+v %q", ev, callers(ev.pc[:ev.frames]))
	}
	Shadow(SiteCallAdd, playRead, Add, AddOnly, Yes)
	if rc.unmarked[SiteCallAdd].Load() != 1 {
		t.Fatal("a marked Play was counted as unmarked")
	}
}

func TestRunLogsLinesAndSummary(t *testing.T) {
	rc, _ := useRecorder(t)
	h := &captureHandler{}
	log := slog.New(h)
	ctx, cancel := context.WithCancel(context.Background())
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() { rc.run(ctx, log, tick); close(done) }()

	Shadow(SiteCeiling, FromMarks(MarkNextEpisode, PurposePlayback), Ceiling, Indexer, No)
	Shadow(SiteReserve, FromMarks(0, PurposeOther), Wait, AddOnly, Waits)
	Shadow(SiteCeiling, FromMarks(MarkUnattended, PurposeWarmup), Ceiling, Indexer, Yes)
	tick <- time.Time{} // the counters are already set; the lines may follow the summary
	tick <- time.Time{}
	cancel()
	<-done

	var differs, unmarked, summaries []logLine
	for _, l := range h.all() {
		switch l.msg {
		case "lane shadow: differs":
			differs = append(differs, l)
		case "lane shadow: unmarked":
			unmarked = append(unmarked, l)
		case "lane shadow: summary":
			summaries = append(summaries, l)
		default:
			t.Errorf("unexpected line %q", l.msg)
		}
	}
	if len(differs) != 1 || differs[0].attrs["site"] != "newznab.ceiling" || differs[0].attrs["lane"] != "prepare" ||
		differs[0].attrs["today"] != "no" || differs[0].attrs["table"] != "yes" || differs[0].attrs["check"] != "backgroundSearch (caps override)" || differs[0].level != slog.LevelDebug {
		t.Fatalf("differs lines: %+v", differs)
	}
	if len(unmarked) != 1 || unmarked[0].attrs["lane"] != "play(unmarked)" || unmarked[0].attrs["site"] != "debrid.reserve" {
		t.Fatalf("unmarked lines: %+v", unmarked)
	}
	if len(summaries) != 3 {
		t.Fatalf("want two hourly summaries and a last one, got %d", len(summaries))
	}
	first := summaries[0]
	if first.level != slog.LevelInfo || first.attrs["differ"] != "1" || first.attrs["unmarked"] != "1" || first.attrs["compared"] != "3" {
		t.Fatalf("first summary: %+v", first)
	}
	for _, want := range []string{"debrid.reserve: play=1", "newznab.ceiling: prepare=1/1 background=1"} {
		if !strings.Contains(first.attrs["coverage"], want) {
			t.Errorf("coverage %q lacks %q", first.attrs["coverage"], want)
		}
	}
	if quiet := summaries[1]; quiet.level != slog.LevelDebug || quiet.attrs["compared"] != "0" || quiet.attrs["coverage"] != first.attrs["coverage"] {
		t.Fatalf("an hour with nothing new: %+v", quiet)
	}
}

// TestLogLinesCarryOnlyLaneFacts pins the attribute set: no release, hash,
// title, account or URL can be added without changing this test.
func TestLogLinesCarryOnlyLaneFacts(t *testing.T) {
	rc, _ := useRecorder(t)
	h := &captureHandler{}
	log := slog.New(h)
	Shadow(SiteCallAdd, FromMarks(MarkHealthCheck, PurposeConsole), Add, AddOnly, Yes)
	Shadow(SiteCallAdd, FromMarks(0, PurposeOther), Add, AddOnly, Yes)
	for len(rc.events) > 0 {
		logEvent(context.Background(), log, <-rc.events)
	}
	rc.summarize(context.Background(), log, hour{})
	allowed := map[string]bool{
		"site": true, "lane": true, "action": true, "class": true, "purpose": true, "marks": true,
		"check": true, "today": true, "table": true, "repeats": true, "caller": true,
		"compared": true, "differ": true, "unmarked": true, "dropped": true, "overflow": true, "coverage": true,
	}
	lines := h.all()
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
	for _, l := range lines {
		for k := range l.attrs {
			if !allowed[k] {
				t.Errorf("%s carries %q", l.msg, k)
			}
		}
	}
}

func TestRunOnlyOnce(t *testing.T) {
	rc, _ := useRecorder(t)
	rc.running.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Run(ctx, slog.New(&captureHandler{})) // returns at once: another Run logs
	if !rc.running.Load() {
		t.Fatal("a second Run must leave the first one running")
	}
}

func TestEverySiteIsNamed(t *testing.T) {
	seen := map[string]bool{}
	for s := range numSites {
		n := s.String()
		if n == "" || n == "unknown" || seen[n] || siteChecks[s] == "" {
			t.Errorf("site %d has name %q", s, n)
		}
		seen[n] = true
	}
}
