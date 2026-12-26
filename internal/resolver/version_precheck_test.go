package resolver

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// releaseHealthCounter counts health checks per release (the fake NZB is
// "nzb:<id>").
type releaseHealthCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func (h *releaseHealthCounter) Check(_ context.Context, nzb []byte) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.n == nil {
		h.n = map[string]int{}
	}
	h.n[strings.TrimPrefix(string(nzb), "nzb:")]++
	return true, nil
}

func (h *releaseHealthCounter) count(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n[id]
}

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type precheckFixture struct {
	svc    *Service
	health *releaseHealthCounter
	log    *lockedLog
	req    core.ResolveRequest
	auto   string // the release Auto plays
	slot   core.ReleaseVariant
}

func newPrecheckFixture(t *testing.T, mutate func(*config.Config)) precheckFixture {
	t.Helper()
	return newPrecheckFixtureWith(t, mutate, &fakeIndexer{releases: variantReleases()})
}

func newPrecheckFixtureWith(t *testing.T, mutate func(*config.Config), idx core.Indexer) precheckFixture {
	t.Helper()
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 2
	if mutate != nil {
		mutate(&cfg)
	}
	f := precheckFixture{health: &releaseHealthCounter{}, log: &lockedLog{}}
	f.svc = New(idx, f.health, nil, cfg, Options{Logger: slog.New(slog.NewTextHandler(f.log, nil))})
	t.Cleanup(func() { f.svc.Close() })
	f.req = core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	res, err := f.svc.Resolve(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	f.auto = res.Release.ID
	slots, err := f.svc.VersionSlots(context.Background(), f.req, core.MaxVariants, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range slots {
		if !v.Auto && v.Release.ID != "" && v.Release.ID != v.ID && v.Release.ID != f.auto && f.svc.precheckable(context.Background(), v.Release) {
			f.slot = v
			break
		}
	}
	if f.slot.ID == "" {
		t.Fatalf("no filled, unchecked version slot among %d", len(slots))
	}
	return f
}

func (f precheckFixture) entry(t *testing.T, id string) *versionPrecheck {
	t.Helper()
	f.svc.versionPrechecks.mu.Lock()
	defer f.svc.versionPrechecks.mu.Unlock()
	return f.svc.versionPrechecks.entries[versionPrecheckKey{title: f.req.Title.Key, release: id}]
}

func (f precheckFixture) waitChecked(t *testing.T, id string) {
	t.Helper()
	e := f.entry(t, id)
	if e == nil {
		t.Fatalf("no pre-check for %s", id)
	}
	select {
	case <-e.check.done:
	case <-time.After(10 * time.Second):
		t.Fatal("pre-check never finished")
	}
}

// A picked slot's Play reuses the check run ahead of it: the slot's release
// plays and its health is checked once, not again at Play. The pre-check
// alone does not mark the release verified.
func TestPickedVersionPlayReusesPrecheck(t *testing.T) {
	f := newPrecheckFixture(t, nil)
	ctx := context.Background()
	id := f.slot.Release.ID
	if n := f.svc.PrecheckVersions(ctx, f.req, f.slot.ID, core.Release{}, 1); n != 1 {
		t.Fatalf("pre-checks started = %d", n)
	}
	f.waitChecked(t, id)
	if got := f.health.count(id); got != 1 {
		t.Fatalf("pre-check health checks = %d", got)
	}
	if f.svc.recentlyVerifiedKeys(ctx, f.svc.allVerificationKeys(f.slot.Release)) {
		t.Fatal("a speculative pre-check marked the release verified")
	}
	pick := f.req
	pick.Prefer, pick.PreferredOnly = f.slot.ID, true
	res, err := f.svc.Resolve(ctx, pick)
	if err != nil || res == nil || res.Release.ID != id {
		t.Fatalf("picked play = %+v, %v; want %s", res, err, id)
	}
	if got := f.health.count(id); got != 1 {
		t.Fatalf("Play checked the pre-checked release again: %d checks", got)
	}
	if f.entry(t, id) != nil {
		t.Fatal("pre-check was not taken by the Play")
	}
	for _, want := range []string{"picked version warm started", "picked version warm completed", "picked version warm reused", "saved_ms=", "release_ref="} {
		if !strings.Contains(f.log.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, f.log.String())
		}
	}
	for _, line := range strings.Split(f.log.String(), "\n") {
		if strings.Contains(line, "picked version warm") && (strings.Contains(line, "Signal") || strings.Contains(line, "release_ref="+id+" ")) {
			t.Fatalf("log names the title or release: %s", line)
		}
	}
}

// Auto never reads a version pre-check: an Auto Play plays the release it
// played before and leaves the pre-check untaken, and Auto itself is never
// pre-checked.
func TestAutoPlayIgnoresVersionPrecheck(t *testing.T) {
	f := newPrecheckFixture(t, nil)
	ctx := context.Background()
	if n := f.svc.PrecheckVersions(ctx, f.req, core.KindAutoVersionID, core.Release{}, 1); n != 0 {
		t.Fatalf("Auto selector pre-checked %d releases", n)
	}
	if n := f.svc.PrecheckVersions(ctx, f.req, f.slot.ID, core.Release{}, 1); n != 1 {
		t.Fatalf("pre-checks started = %d", n)
	}
	f.waitChecked(t, f.slot.Release.ID)
	for _, prefer := range []string{"", core.KindAutoVersionID} {
		req := f.req
		req.Prefer = prefer
		res, err := f.svc.Resolve(ctx, req)
		if err != nil || res == nil || res.Release.ID != f.auto {
			t.Fatalf("Auto (%q) played %+v, %v; want %s", prefer, res, err, f.auto)
		}
	}
	if f.entry(t, f.slot.Release.ID) == nil {
		t.Fatal("an Auto Play took the picked version's pre-check")
	}
}

// Pre-checks are bounded: at most maxVersionPrechecks per page, never twice
// for one release, a per-title cap, Usenet releases only, and none when Play
// would not check (optimistic start) or nothing checks health.
func TestVersionPrechecksBoundedAndGated(t *testing.T) {
	f := newPrecheckFixture(t, nil)
	ctx := context.Background()
	n := f.svc.PrecheckVersions(ctx, f.req, "", core.Release{}, 10)
	if n < 1 || n > maxVersionPrechecks {
		t.Fatalf("detail page pre-checked %d releases", n)
	}
	if again := f.svc.PrecheckVersions(ctx, f.req, "", core.Release{}, 10); again != 0 {
		t.Fatalf("repeat started %d more", again)
	}
	torrent := core.Release{ID: "t1", Protocol: core.ProtocolTorrent, InfoHash: "abc"}
	if f.svc.PrecheckVersions(ctx, f.req, f.slot.ID, torrent, 1) != 0 {
		t.Fatal("a torrent was pre-checked")
	}
	show := *f.req.Title
	show.Key, show.Type = core.ShowKey(1), core.TypeShow
	if f.svc.PrecheckVersions(ctx, core.ResolveRequest{Title: &show, Client: f.req.Client}, "", core.Release{}, 1) != 0 {
		t.Fatal("a series was pre-checked")
	}
	title := &core.Title{Key: core.MovieKey(9001), Type: core.TypeMovie}
	for i := range maxVersionPrechecksPerTitle + 1 {
		started := f.svc.startVersionPrecheck(title, rel(string(rune('a'+i)), "Other.Film.2001.1080p.WEB-DL.H.264-GRP", 4000))
		if started != (i < maxVersionPrechecksPerTitle) {
			t.Fatalf("pre-check %d of one title started=%v", i, started)
		}
	}

	optimistic := newPrecheckFixture(t, func(c *config.Config) { c.Resolver.OptimisticStart = true })
	if optimistic.svc.PrecheckVersions(ctx, optimistic.req, optimistic.slot.ID, core.Release{}, 1) != 0 {
		t.Fatal("pre-checked although Play admits without a check")
	}
	noHealth := New(&fakeIndexer{releases: variantReleases()}, nil, nil, testCfg(), Options{})
	defer noHealth.Close()
	if noHealth.PrecheckVersions(ctx, f.req, f.slot.ID, core.Release{}, 1) != 0 {
		t.Fatal("pre-checked without a health checker")
	}
}

// Jellyfin and Emby open a picked version as the exact release its menu
// showed (the handle names it). Reading that handle checks that release, and
// the exact Play reuses the check. An unknown release is not checked, and
// Auto or an automatically chosen version never takes the check.
func TestPickedReleasePlayReusesPrecheck(t *testing.T) {
	f := newPrecheckFixture(t, nil)
	ctx := context.Background()
	id := f.slot.Release.ID
	if n := f.svc.PrecheckVersions(ctx, f.req, "missing-release", core.Release{}, 1); n != 0 {
		t.Fatalf("an unknown release was pre-checked %d times", n)
	}
	if !strings.Contains(f.log.String(), "reason=unknown_release") {
		t.Fatalf("an unknown release was skipped silently:\n%s", f.log.String())
	}
	if n := f.svc.PrecheckVersions(ctx, f.req, id, core.Release{}, 1); n != 1 {
		t.Fatalf("pre-checks started = %d", n)
	}
	f.waitChecked(t, id)
	if got := f.health.count(id); got != 1 {
		t.Fatalf("pre-check health checks = %d", got)
	}
	pick := f.req
	pick.Prefer, pick.PreferredOnly = id, true
	res, err := f.svc.Resolve(core.WithExactReleaseChoice(ctx, f.slot.Release), pick)
	if err != nil || res == nil || res.Release.ID != id {
		t.Fatalf("picked play = %+v, %v; want %s", res, err, id)
	}
	if got := f.health.count(id); got != 1 {
		t.Fatalf("Play checked the pre-checked release again: %d checks", got)
	}
	if f.entry(t, id) != nil {
		t.Fatal("pre-check was not taken by the Play")
	}
	if !strings.Contains(f.log.String(), "picked version warm reused") {
		t.Fatalf("reuse not logged:\n%s", f.log.String())
	}
	for _, line := range strings.Split(f.log.String(), "\n") {
		if strings.Contains(line, "picked version warm") && (strings.Contains(line, "Signal") || strings.Contains(line, id) || strings.Contains(line, "missing-release")) {
			t.Fatalf("log names the title or release: %s", line)
		}
	}

	// A version chosen automatically (a remembered release, not this pick)
	// leaves the pre-check alone and checks for itself.
	g := newPrecheckFixture(t, nil)
	gid := g.slot.Release.ID
	if n := g.svc.PrecheckVersions(ctx, g.req, gid, core.Release{}, 1); n != 1 {
		t.Fatalf("pre-checks started = %d", n)
	}
	g.waitChecked(t, gid)
	auto, err := g.svc.Resolve(ctx, g.req)
	if err != nil || auto == nil || auto.Release.ID != g.auto || g.entry(t, gid) == nil {
		t.Fatalf("Auto played %+v, %v (want %s) or took the pick's pre-check", auto, err, g.auto)
	}
	automatic := g.req
	automatic.Prefer, automatic.PreferredOnly = gid, true
	if _, err := g.svc.Resolve(core.WithAutomaticVersion(ctx), automatic); err != nil {
		t.Fatal(err)
	}
	if g.entry(t, gid) == nil {
		t.Fatal("an automatic version took the pick's pre-check")
	}
}

// A picked version is recorded under its slot (playback does this for a slot
// opened by its selector and for its listed release opened exactly). The
// menu then keeps the picked release behind that slot and Auto keeps its own
// choice; the next Play of the same pick opens the same release with no new
// health check.
func TestPickedSlotKeepsItsReleaseAcrossPlays(t *testing.T) {
	f := newPrecheckFixture(t, nil)
	ctx := context.Background()
	id := f.slot.Release.ID
	pick := f.req
	pick.Prefer, pick.PreferredOnly = id, true
	pickCtx := core.WithExactReleaseChoice(ctx, f.slot.Release)
	first, err := f.svc.Resolve(pickCtx, pick)
	if err != nil || first == nil || first.Release.ID != id {
		t.Fatalf("first picked play = %+v, %v; want %s", first, err, id)
	}
	checks := f.health.count(id)

	after := f.req
	after.PlayedRelease, after.PlayedSelector = id, f.slot.ID
	slots, err := f.svc.VersionSlots(ctx, after, core.MaxVariants, true)
	if err != nil {
		t.Fatal(err)
	}
	sawSlot := false
	for _, v := range slots {
		if v.Auto && v.Release.ID != f.auto {
			t.Fatalf("Auto became %s after a picked play; want %s", v.Release.ID, f.auto)
		}
		if v.ID == f.slot.ID {
			sawSlot = true
			if v.Release.ID != id {
				t.Fatalf("%s now shows %s; want the picked %s", v.Label, v.Release.ID, id)
			}
		}
	}
	if !sawSlot {
		t.Fatal("the picked slot left the menu")
	}

	again := after
	again.Prefer, again.PreferredOnly = id, true
	second, err := f.svc.Resolve(pickCtx, again)
	if err != nil || second == nil || second.Release.ID != id {
		t.Fatalf("second picked play = %+v, %v; want %s", second, err, id)
	}
	if got := f.health.count(id); got != checks {
		t.Fatalf("second picked play checked health again: %d -> %d", checks, got)
	}
	auto, err := f.svc.Resolve(ctx, after)
	if err != nil || auto == nil || auto.Release.ID != f.auto {
		t.Fatalf("Auto after a picked play = %+v, %v; want %s", auto, err, f.auto)
	}
}

type precheckRefillIndexer struct {
	*fakeIndexer
	started chan context.Context
	release chan struct{}
}

func (i *precheckRefillIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	select {
	case i.started <- ctx:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-i.release:
		return i.fakeIndexer.Search(ctx, req)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A foreground search can end empty before the detail page's cache refill.
// The precheck and page share exactly one refill, and Play reuses the check
// for the filled slot.
func TestColdDetailPrecheckWaitsForPageSearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.SameQualityAlternatives = 2
		health := &releaseHealthCounter{}
		log := &lockedLog{}
		idx := &precheckRefillIndexer{
			fakeIndexer: &fakeIndexer{releases: variantReleases()},
			started:     make(chan context.Context, 2),
			release:     make(chan struct{}),
		}
		svc := New(idx, health, nil, cfg, Options{Logger: slog.New(slog.NewTextHandler(log, nil))})
		defer svc.Close()
		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
		ctx := t.Context()
		canceled := svc.beginLiveSearch(svc.titleSearchRequest(req.Title))
		started := make(chan int, 1)
		go func() { started <- svc.PrecheckVersions(ctx, req, "", core.Release{}, 1) }()
		synctest.Wait()
		select {
		case <-idx.started:
			t.Fatal("precheck started another search while the first search was active")
		case <-started:
			t.Fatal("precheck returned before the active search finished")
		default:
		}
		svc.finishLiveSearch(canceled, nil)

		select {
		case searchCtx := <-idx.started:
			if !core.CachedIndexerSearch(searchCtx) {
				t.Fatal("precheck started a live search")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cold precheck waited for an unrelated search instead of starting the shared refill")
		}
		refilled := svc.RefillSearchCache(req.Title)
		if refilled == nil {
			t.Fatal("the detail page did not join the precheck's refill")
		}
		close(idx.release)
		waitRefill(t, refilled)

		select {
		case n := <-started:
			if n != 1 {
				t.Fatalf("pre-checks started = %d, want 1", n)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the pre-check never finished")
		}
		if n := idx.searches.Load(); n != 1 {
			t.Fatalf("indexer cache reads = %d, want 1", n)
		}
		if !strings.Contains(log.String(), "picked version warm waited for search") {
			t.Fatalf("the wait was not logged:\n%s", log.String())
		}
		var checked string
		svc.versionPrechecks.mu.Lock()
		for k, e := range svc.versionPrechecks.entries {
			checked = k.release
			select {
			case <-e.check.done:
			case <-time.After(10 * time.Second):
				svc.versionPrechecks.mu.Unlock()
				t.Fatal("pre-check never finished")
			}
		}
		n := len(svc.versionPrechecks.entries)
		svc.versionPrechecks.mu.Unlock()
		if n != 1 || health.count(checked) != 1 {
			t.Fatalf("pre-checks = %d, health checks of %q = %d; want one", n, checked, health.count(checked))
		}

		slots, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
		if err != nil {
			t.Fatal(err)
		}
		slot := ""
		for _, v := range slots {
			if !v.Auto && v.Release.ID == checked {
				slot = v.ID
			}
		}
		if slot == "" {
			t.Fatalf("no slot lists the checked release %q", checked)
		}
		pick := req
		pick.Prefer, pick.PreferredOnly = slot, true
		res, err := svc.Resolve(ctx, pick)
		if err != nil || res == nil || res.Release.ID != checked {
			t.Fatalf("picked play = %+v, %v; want %s", res, err, checked)
		}
		if got := health.count(checked); got != 1 {
			t.Fatalf("the picked play checked %s again: %d checks", checked, got)
		}
	})
}

// laneSpy records the lane of every NZB grab once armed.
type laneSpy struct {
	*fakeIndexer
	armed atomic.Bool
	mu    sync.Mutex
	reads []lane.Read
}

func (s *laneSpy) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if s.armed.Load() {
		s.mu.Lock()
		s.reads = append(s.reads, lane.Of(ctx))
		s.mu.Unlock()
	}
	return s.fakeIndexer.FetchNZB(ctx, r)
}

// A version pre-check uses the background grab allowance.
func TestVersionPrecheckUsesBackgroundGrabAllowance(t *testing.T) {
	spy := &laneSpy{fakeIndexer: &fakeIndexer{releases: variantReleases()}}
	f := newPrecheckFixtureWith(t, nil, spy)
	spy.armed.Store(true)
	if n := f.svc.PrecheckVersions(context.Background(), f.req, f.slot.ID, core.Release{}, 1); n != 1 {
		t.Fatalf("pre-checks started = %d", n)
	}
	f.waitChecked(t, f.slot.Release.ID)
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.reads) == 0 {
		t.Fatal("the pre-check grabbed no NZB")
	}
	for _, r := range spy.reads {
		if r.Lane != lane.Background || r.Marks&lane.MarkUnattended == 0 || r.Purpose != lane.PurposeWarmup {
			t.Fatalf("pre-check grab read %+v, want background warm-up", r)
		}
	}
}
