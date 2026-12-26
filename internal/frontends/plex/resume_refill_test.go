package plex

// Intent: ETHE-18 asks that an admitted remembered-release warm-up let a resumed episode,
// without an owner pin, regain Play Versions after background refill completion.
// Taskmaster identity/key comes from the report. Release descriptors, media
// facts, engine and auth are explicit offline stand-ins, not production evidence.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type etheLabIndexer struct {
	mu       sync.Mutex
	releases []core.Release
	files    []core.Release // in the owner's folders
	searches atomic.Int32
	fetches  atomic.Int32
	started  chan struct{}
	release  chan struct{}
	failure  error
}

func (i *etheLabIndexer) Name() string { return "offline-resume-lab" }
func (i *etheLabIndexer) MayHaveLocalFile(ctx context.Context, req core.SearchRequest) bool {
	return len(i.NativeLocalFileReleases(ctx, req)) != 0
}
func (i *etheLabIndexer) NativeLocalFileReleases(context.Context, core.SearchRequest) []core.Release {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]core.Release(nil), i.files...)
}
func (i *etheLabIndexer) Search(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	if i.started != nil {
		i.started <- struct{}{}
	}
	if i.release != nil {
		select {
		case <-i.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failure != nil {
		return nil, i.failure
	}
	return append([]core.Release(nil), i.releases...), nil
}

func (i *etheLabIndexer) setSearchResult(releases []core.Release, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.releases, i.failure = releases, err
}
func (i *etheLabIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	i.fetches.Add(1)
	return []byte("offline-descriptor-" + r.ID), nil
}

type etheLabEngine struct {
	issue94Engine
	finished chan context.Context
}

func (e *etheLabEngine) Prefetch(ctx context.Context, _ string, _ []byte, _, _ int64) error {
	e.finished <- ctx
	return nil
}

// Observe the real non-blocking scheduling seam without starting work from a test.
type observedRefillResolver struct {
	*resolver.Service
	scheduled     chan (<-chan struct{})
	warmScheduled chan (<-chan struct{})
}

func (r *observedRefillResolver) RefillSearchCache(title *core.Title) <-chan struct{} {
	done := r.Service.RefillSearchCache(title)
	r.scheduled <- done
	return done
}

func (r *observedRefillResolver) RefillWarmupSearchCache(title *core.Title) <-chan struct{} {
	done := r.Service.RefillWarmupSearchCache(title)
	r.warmScheduled <- done
	return done
}

type etheLab struct {
	f        *fixture
	cfg      config.Config
	title    core.Title
	idx      *etheLabIndexer
	engine   *etheLabEngine
	rs       *resolver.Service
	observed *observedRefillResolver
	mgr      *playback.Manager
	db       *sql.DB
	caps     core.ClientCaps
	dir      string
	// resolverDB: the resolver stores to db (newEtheLabWith).
	resolverDB bool
}

func newEtheLab(t *testing.T, resumed bool, remembered string, n int) *etheLab {
	t.Helper()
	return newEtheLabWith(t, resumed, remembered, n, false)
}

// newEtheLabWith is newEtheLab; resolverDB gives the resolver the lab's
// database, so what it stores (the title's release set) outlives a restart.
func newEtheLabWith(t *testing.T, resumed bool, remembered string, n int, resolverDB bool) *etheLab {
	t.Helper()
	x := &etheLab{dir: t.TempDir(), resolverDB: resolverDB}
	x.cfg = config.Defaults(x.dir)
	x.cfg.Resolver.SameQualityAlternatives = n
	x.cfg.Quality.Default = "lab1080"
	x.cfg.Quality.Profiles = []core.QualityProfile{{Name: "lab1080", MaxHeight: 1080}}
	x.cfg.Quality.Rules = nil
	x.cfg.Quality.DefaultAway = ""
	x.title = core.Title{Key: core.RatingKey(4000634040030005), Type: core.TypeEpisode, ShowTitle: "Taskmaster", Title: "Taskmaster S03E05", Year: 2016, Season: 3, Episode: 5, Runtime: 45 * time.Minute, Language: "en"}
	x.idx = &etheLabIndexer{}
	for i, group := range []string{"FLUX", "EDITH", "NTb", "OTHER", "REMEMBERED"} {
		name := fmt.Sprintf("Taskmaster.S03E05.1080p.WEB-DL.DDP5.1.H.264-%s", group)
		x.idx.releases = append(x.idx.releases, core.Release{ID: fmt.Sprintf("offline-%d", i), GUID: fmt.Sprintf("offline-%d", i), Indexer: "offline", Name: name, Size: int64(1500+i*100) << 20, PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)})
	}
	x.engine = &etheLabEngine{finished: make(chan context.Context, 8)}
	x.f = newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return x.cfg })
		d.DisableEnrichment = true
	})
	x.f.catalog.titles[x.title.Key] = x.title
	x.f.state.set(ownerUser.ID, core.WatchStatus{Key: x.title.Key, ViewOffset: 10 * time.Minute})
	var err error
	x.db, err = store.Open(context.Background(), x.dir)
	if err != nil {
		t.Fatal(err)
	}
	x.caps = (&Request{User: &ownerUser, ClientID: "client-1", Product: "Plex Web"}).ClientCaps(x.cfg.Transcode.RemoteMaxBitrateKbps)
	x.start(t)
	if resumed {
		ps, err := x.mgr.PrepareVariant(context.Background(), &ownerUser, x.title.Key, x.caps, remembered)
		if err != nil {
			t.Fatal(err)
		}
		if ps.Resolution.Release.ID != remembered {
			t.Fatalf("seed release = %s", ps.Resolution.Release.ID)
		}
		x.restart(t)
	}
	x.idx.searches.Store(0)
	x.idx.fetches.Store(0)
	t.Cleanup(func() {
		x.f.srv.Close()
		if err := x.mgr.Close(); err != nil {
			t.Errorf("close playback: %v", err)
		}
		x.rs.Close()
		x.db.Close()
	})
	return x
}

// restart is a clean local shutdown and reopen: it preserves the database
// (the resume row, the probe, the issued Part numbers), not the caches. The
// search cache starts empty.
func (x *etheLab) restart(t *testing.T) {
	t.Helper()
	x.f.srv.Close()
	closeErr := x.mgr.Close()
	x.rs.Close()
	x.db.Close()
	if closeErr != nil {
		t.Fatalf("close playback before restart: %v", closeErr)
	}
	var err error
	x.db, err = store.Open(context.Background(), x.dir)
	if err != nil {
		t.Fatal(err)
	}
	x.f = newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return x.cfg })
		d.DisableEnrichment = true
	})
	x.f.catalog.titles[x.title.Key] = x.title
	x.f.state.set(ownerUser.ID, core.WatchStatus{Key: x.title.Key, ViewOffset: 10 * time.Minute})
	x.start(t)
}

func (x *etheLab) start(t *testing.T) {
	t.Helper()
	// A nil resolver DB ensures there are no owner pins or remembered candidates.
	// Every lab copy is saved (verified). Plex rows come from the title's
	// search, never from which copies are saved.
	saved := func(context.Context, *core.Title) []core.Release { return slices.Clone(x.idx.releases) }
	var rdb *sql.DB
	if x.resolverDB {
		rdb = x.db
	}
	x.rs = resolver.New(x.idx, nil, rdb, x.cfg, resolver.Options{Now: func() time.Time { return fixedNow }, SavedVersionCandidates: saved})
	x.observed = &observedRefillResolver{
		Service:       x.rs,
		scheduled:     make(chan (<-chan struct{}), 16),
		warmScheduled: make(chan (<-chan struct{}), 16),
	}
	var err error
	x.mgr, err = playback.New(playback.Deps{Catalog: x.f.catalog, State: x.f.state, Resolver: x.observed, Engine: x.engine, Transcoder: x.f.trans, SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return x.rs.ProfileFor(c, u) }, DB: x.db, NativeProbe: func(_ context.Context, s core.MediaSource) (*core.MediaInfo, error) {
		info := sampleInfo
		info.Streams = append([]core.StreamInfo(nil), sampleInfo.Streams...)
		info.Duration = x.title.Runtime
		info.Size = s.Size()
		return &info, nil
	}}, x.cfg, playback.Options{SessionSurface: func(surface string) string {
		if surface == "plex" {
			return ""
		}
		return surface
	}, DataDir: x.dir, Now: func() time.Time { return fixedNow }, PinInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	x.f.srv.setPlayback(x.mgr)
	x.f.srv.setVariants(x.observed)
}
func (x *etheLab) detail(t *testing.T, label string) []map[string]any {
	t.Helper()
	r := x.f.get(t, "/library/metadata/"+x.title.Key.String(), "X-Plex-Product", "Plex Web", "Accept", "application/json")
	if r.Code != 200 {
		t.Fatalf("detail %s status %d: %s", label, r.Code, r.Body.String())
	}
	var response struct {
		MediaContainer struct {
			Metadata []struct {
				Media []map[string]any `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.MediaContainer.Metadata) != 1 {
		t.Fatal("missing item")
	}
	media := response.MediaContainer.Metadata[0].Media
	t.Logf("%s: Media=%d searches=%d descriptorFetches=%d", label, len(media), x.idx.searches.Load(), x.idx.fetches.Load())
	if dir := os.Getenv("ETHE_LAB_EVIDENCE"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "-")+"-"+label+".json"), r.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return media
}
func (x *etheLab) waitWarm(t *testing.T) {
	t.Helper()
	select {
	case ctx := <-x.engine.finished:
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("warm did not finish")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prewarm never reached offline prefetch")
	}
}

// A persisted probe makes detail rendering independent of source admission.
func (x *etheLab) assertNoWarm(t *testing.T) {
	t.Helper()
	select {
	case <-x.engine.finished:
		t.Fatal("persisted probe reopened the source")
	default:
	}
}
func (x *etheLab) scheduledRefill(t *testing.T) <-chan struct{} {
	t.Helper()
	select {
	case done := <-x.observed.scheduled:
		return done
	case <-time.After(5 * time.Second):
		t.Fatal("remembered detail warm never requested refill")
		return nil
	}
}
func waitResumeRefill(t *testing.T, done <-chan struct{}) {
	t.Helper()
	if done == nil {
		t.Fatal("expected admitted refill")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refill did not complete")
	}
}

func TestResumedDetailColdRestartRefill(t *testing.T) {
	x := newEtheLab(t, true, "offline-1", 3)
	if _, id, ok := x.mgr.ResumedTracks(context.Background(), &ownerUser, x.title.Key, x.caps); !ok || id != "offline-1" {
		t.Fatalf("resume probe missing: %s %t", id, ok)
	}
	if _, ok := x.rs.PinFor(x.title.Key); ok {
		t.Fatal("unexpected owner pin")
	}
	x.detail(t, "first")
	x.assertNoWarm(t)
	waitResumeRefill(t, x.scheduledRefill(t))
	second := x.detail(t, "second")
	// Auto presents the resumed release. The alternatives are filled from the
	// first file of the title's stable order, so they name the same files as
	// on a menu without a resume.
	if len(second) != 4 {
		t.Fatalf("reported intent failed: second page Media=%d, want Auto + 3 alternatives; searches=%d", len(second), x.idx.searches.Load())
	}
	if x.idx.searches.Load() != 1 || x.idx.fetches.Load() != 0 {
		t.Fatal("refill must search only once")
	}
	pin := x.f.srv.playIDs.pinned(playIdentityKey{ownerUser.ID, "client-1", x.title.Key}, false, fixedNow)
	if !pin.resolved {
		t.Fatal("render order missing")
	}
	// Slot IDs remain selectors; cached concrete releases only fill labels
	// and tracks. The remembered release still selects its offered slot.
	for i, v := range pin.variants {
		if v.Release.ID == "offline-1" {
			if second[i]["selected"] != true {
				t.Fatal("offered remembered release not selected")
			}
			return
		}
	}
	t.Fatalf("remembered candidate missing: %v", pin.variants)
}

func TestResumedDetailNoResumeControl(t *testing.T) {
	x := newEtheLab(t, false, "", 3)
	x.detail(t, "first")
	if _, ok := x.mgr.WaitWarmProbe(context.Background(), &ownerUser, x.caps, x.title.Key, 5*time.Second); !ok {
		t.Fatal("detail never published the warm probe")
	}
	waitResumeRefill(t, x.scheduledRefill(t))
	media := x.detail(t, "second")
	if len(media) != 4 {
		t.Fatalf("no-resume control Media=%d want 4", len(media))
	}
	part := media[0]["Part"].([]any)[0].(map[string]any)
	if streams := part["Stream"].([]any); len(streams) != len(sampleInfo.Streams) {
		t.Fatalf("second detail streams=%d, want %d", len(streams), len(sampleInfo.Streams))
	}
}

func TestResumedDetailRefillDoesNotWaitOrChangeSource(t *testing.T) {
	x := newEtheLab(t, true, "offline-1", 3)
	x.idx.started = make(chan struct{}, 1)
	x.idx.release = make(chan struct{})
	x.detail(t, "first")
	x.assertNoWarm(t) // persisted probe renders without reopening the source
	done := x.scheduledRefill(t)
	select {
	case <-x.idx.started:
	case <-time.After(5 * time.Second):
		t.Fatal("search never started")
	}
	select {
	case <-done:
		t.Fatal("warm completion canceled independent search")
	default:
	}
	// A blocked search cannot delay the menu. Until the search completes
	// the release set is not known, so no alternative row is listed yet
	// (a row listed now could name another file once it completes): the
	// menu is Auto alone, and the finished search only adds rows after it.
	blocked := x.detail(t, "search-blocked")
	if len(blocked) != 1 || blocked[0]["id"] != float64(x.title.Key) {
		t.Fatalf("blocked search menu = %v, want Auto alone", blocked)
	}
	// Another client of the same viewer is independently admitted, but joins the
	// episode search. Its canceled request must not cancel either background path.
	caps := x.caps
	caps.ClientID = "client-2"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !x.mgr.Prewarm(ctx, &ownerUser, x.title.Key, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("second client warm refused")
	}
	x.waitWarm(t)
	select {
	case duplicate := <-x.observed.warmScheduled:
		if duplicate != done {
			t.Fatal("detail and warm-up did not share refill")
		}
	default:
		t.Fatal("remembered release warm-up did not request a refill")
	}
	// Resolver owns refill, so even manager closure must not strand or cancel it.
	x.mgr.Close()
	select {
	case <-done:
		t.Fatal("manager/request completion canceled resolver refill")
	default:
	}
	close(x.idx.release)
	waitResumeRefill(t, done)
	media := x.detail(t, "search-completed")
	// Auto (the resumed release) and 3 alternatives.
	if len(media) != 4 || x.idx.searches.Load() != 1 || x.idx.fetches.Load() != 0 {
		t.Fatalf("background refill media=%d searches=%d fetches=%d", len(media), x.idx.searches.Load(), x.idx.fetches.Load())
	}
	for i := range blocked {
		if media[i]["id"] != blocked[i]["id"] {
			t.Fatalf("Media %d was id %v while the search ran, %v after it", i, blocked[i]["id"], media[i]["id"])
		}
	}
	rp, err := x.mgr.ResumePoint(context.Background(), ownerUser.ID, x.title.Key)
	if err != nil || rp == nil || rp.Release.ID != "offline-1" {
		t.Fatal("search changed remembered release")
	}
	if len(x.mgr.Sessions()) != 0 {
		t.Fatal("background search opened a playback session")
	}
}

func TestResumedDetailAlternativeLimitsAfterRefill(t *testing.T) {
	for _, n := range []int{-1, 0, 1, 2, 3} {
		name := fmt.Sprint(n)
		if n < 0 {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			limit := n
			if n < 0 {
				limit = config.Defaults(t.TempDir()).Resolver.SameQualityAlternatives
			}
			x := newEtheLab(t, true, "offline-4", limit)
			x.detail(t, "first")
			x.assertNoWarm(t)
			waitResumeRefill(t, x.scheduledRefill(t))
			media := x.detail(t, "refilled")
			if len(media) != 1+limit {
				t.Fatalf("setting=%d Media=%d want %d", limit, len(media), 1+limit)
			}
			// ETHE-18 explicitly preserves Auto's fallback, not an extra row when
			// the remembered release lies outside this bounded picker.
			if limit > 0 && media[0]["selected"] != true {
				t.Fatal("outside-picker resume must select Auto when a picker exists")
			}
		})
	}
}

func TestResumedDetailRefillFailureKeepsMedia(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"empty", nil}, {"error", errors.New("offline indexer unavailable")}, {"budget", core.ErrBudgetExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newEtheLab(t, true, "offline-1", 3)
			x.idx.setSearchResult(nil, tc.err)
			x.idx.release = make(chan struct{})
			// Publish a menu with the remembered Auto before letting the
			// refill finish. Unfilled alternatives are never listed to Plex.
			// The next read must use the refill's outcome.
			if media := x.detail(t, "search-blocked"); len(media) != 1 {
				t.Fatalf("in-flight search: Media=%d, want Auto only", len(media))
			}
			x.assertNoWarm(t)
			done := x.scheduledRefill(t)
			close(x.idx.release)
			waitResumeRefill(t, done)
			media := x.detail(t, tc.name)
			// No search outcome fills an alternative here: a failed,
			// budget-limited or empty search leaves Auto alone, with its
			// remembered source and tracks.
			if len(media) != 1 {
				t.Fatalf("completed search: Media=%d, want Auto only", len(media))
			}
			if media[0]["id"] != float64(x.title.Key) {
				t.Fatalf("completed search: Auto ID=%v, want %s", media[0]["id"], x.title.Key)
			}
			remembered, releaseID, ok := x.mgr.ResumedTracks(t.Context(), &ownerUser, x.title.Key, x.caps)
			if !ok || releaseID != "offline-1" {
				t.Fatal("unsuccessful search changed remembered source")
			}
			parts := media[0]["Part"].([]any)
			// Persisted resume facts intentionally strip viewer-specific sidecars.
			if len(parts) != 1 || len(parts[0].(map[string]any)["Stream"].([]any)) != len(remembered.Streams) {
				t.Fatal("unsuccessful search lost remembered tracks")
			}
			if x.idx.searches.Load() != 1 || x.idx.fetches.Load() != 0 {
				t.Fatalf("detail refill searches=%d descriptor fetches=%d, want 1 and 0", x.idx.searches.Load(), x.idx.fetches.Load())
			}
		})
	}
}

// A Media id or Part key, once issued for a file, never names another file:
// not after the search refills the menu, not between a cold and a warm read,
// and not across a restart. The lab saw the same ids name different files
// across those renders (1.7 GB, then 1.8 GB behind one Media id).
//
// The indexer is blocked whenever a read must not see a search finish, so
// every read below is cold or warm by construction, never by timing:
//   - with the title's release set stored, a read whose search is blocked
//     (after a restart, or once the cache expired) lists exactly the warm
//     list, and every Part it issued resolves to its file;
//   - with no release set yet (the owner's Forget cleared it), a read lists
//     a prefix of the warm list: Auto, which every later list starts with.
func TestPlexMediaIDsKeepTheirFileAcrossRefillsAndRestarts(t *testing.T) {
	x := newEtheLabWith(t, true, "offline-1", 3, true)
	block := func() {
		x.idx.release = make(chan struct{})
		ch := x.idx.release
		t.Cleanup(func() {
			select {
			case <-ch:
			default:
				close(ch)
			}
		})
	}
	unblock := func() {
		select {
		case <-x.idx.release:
		default:
			close(x.idx.release)
		}
	}
	// drain waits for every refill the reads scheduled.
	drain := func() {
		for {
			select {
			case done := <-x.observed.scheduled:
				waitResumeRefill(t, done)
			case done := <-x.observed.warmScheduled:
				waitResumeRefill(t, done)
			default:
				return
			}
		}
	}
	type row struct {
		media  int64
		part   string
		partID int64
		file   string
	}
	ik := playIdentityKey{ownerUser.ID, "client-1", x.title.Key}
	render := func(label string) []row {
		t.Helper()
		media := x.detail(t, label)
		issued := x.f.srv.playIDs.pinned(ik, false, fixedNow).variants
		if len(media) == 1 && len(issued) == 0 {
			// Auto alone: a single version issues no positional list.
			part := media[0]["Part"].([]any)[0].(map[string]any)
			return []row{{media: int64(media[0]["id"].(float64)), part: part["key"].(string), partID: int64(part["id"].(float64))}}
		}
		if len(issued) != len(media) {
			t.Fatalf("%s: issued %d rows for %d Media", label, len(issued), len(media))
		}
		out := make([]row, len(media))
		for i, m := range media {
			part := m["Part"].([]any)[0].(map[string]any)
			out[i] = row{media: int64(m["id"].(float64)), part: part["key"].(string), partID: int64(part["id"].(float64)), file: issued[i].Release.ID}
			if i == 0 {
				continue
			}
			// The server resolves the Part back to the same file.
			key, release, ok := x.f.srv.partTitle(int64(part["id"].(float64)))
			if !ok || key != x.title.Key || strings.TrimPrefix(release, releaseChoicePrefix) != issued[i].Release.ID {
				t.Fatalf("%s: Part %v of row %d resolves to %q, the row lists %s", label, part["id"], i, release, issued[i].Release.ID)
			}
		}
		return out
	}
	files := map[int64]string{}
	parts := map[string]string{}
	check := func(label string, rows []row) {
		t.Helper()
		for i, r := range rows[1:] {
			if f, ok := files[r.media]; ok && f != r.file {
				t.Fatalf("%s: Media %d (position %d) names %s, earlier %s", label, r.media, i+1, r.file, f)
			}
			if f, ok := parts[r.part]; ok && f != r.file {
				t.Fatalf("%s: Part %s (position %d) names %s, earlier %s", label, r.part, i+1, r.file, f)
			}
			files[r.media], parts[r.part] = r.file, r.file
		}
	}
	same := func(label string, got, want []row) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows, want %d\n got %+v\nwant %+v", label, len(got), len(want), got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: position %d is %+v, want %+v", label, i, got[i], want[i])
			}
		}
	}
	prefix := func(label string, cold, warm []row) {
		t.Helper()
		if len(cold) > len(warm) {
			t.Fatalf("%s: the cold list is longer than the warm one\ncold %+v\nwarm %+v", label, cold, warm)
		}
		for i := 1; i < len(cold); i++ {
			if cold[i] != warm[i] {
				t.Fatalf("%s: position %d is %+v cold, %+v warm", label, i, cold[i], warm[i])
			}
		}
	}
	// The seed play searched and stored the title's release set; the
	// restart in newEtheLab emptied the search cache. Blocked: a read that
	// knows the stored set and no search.
	block()
	stored := render("after a restart, search blocked")
	check("after a restart, search blocked", stored)
	if len(stored) < 2 {
		t.Fatalf("a restart lost the stored rows: %+v", stored)
	}
	unblock()
	drain()
	warm := render("after the search refill")
	check("after the search refill", warm)
	same("the refill (same releases)", warm, stored)
	x.restart(t)
	block()
	again := render("after a second restart, search blocked")
	check("after a second restart, search blocked", again)
	same("a second restart", again, warm)
	// A Part issued warm, sent with no issued list (a new client), still
	// opens its file after the restart.
	for i, r := range warm[1:] {
		if key, release, ok := x.f.srv.partTitle(r.partID); !ok || key != x.title.Key || strings.TrimPrefix(release, releaseChoicePrefix) != r.file {
			t.Fatalf("Part %s of position %d resolves to %q after a restart, it named %s", r.part, i+1, release, r.file)
		}
	}
	// No release set at all (the owner forgot the title's search): a
	// blocked read is cold, and lists a prefix of the warm list.
	if err := x.rs.Forget(context.Background(), &x.title); err != nil {
		t.Fatal(err)
	}
	cold := render("no release set, search blocked")
	check("no release set, search blocked", cold)
	prefix("a cold read", cold, warm)
	unblock()
	drain()
	after := render("the set rebuilt by the search")
	check("the set rebuilt by the search", after)
	prefix("a cold read", cold, after)
}
