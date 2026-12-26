package personalize

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plextimeline"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/state"
)

func hubIDsOf(hubs []core.Hub) []string {
	var out []string
	for _, h := range hubs {
		out = append(out, h.ID)
	}
	return out
}

func TestEngineServesGenericUntilBuilt(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Workers = 1 })
	ctx := context.Background()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitGenericReady(h.e, wait); err != nil {
		t.Fatal(err)
	}
	sciFiFan(h, 1)

	u := &core.User{ID: 1, Username: "alice"}
	hubs, err := h.e.HomeHubsFor(ctx, u, hubContext(testNow, core.DeviceTV), 12)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range hubIDsOf(hubs) {
		if id == "home.top10" {
			t.Fatal("personal row before the viewer's model exists")
		}
	}
	// The request queued the viewer's build; once done, Home is personal.
	h.e.mu.Lock()
	f := h.e.flights[1]
	h.e.mu.Unlock()
	if f != nil {
		<-f.done
	}
	hubs, _ = h.e.HomeHubsFor(ctx, u, hubContext(testNow, core.DeviceTV), 12)
	found := false
	for _, id := range hubIDsOf(hubs) {
		if id == "home.top10" {
			found = true
		}
	}
	if !found {
		t.Fatalf("personal Home after build = %v", hubIDsOf(hubs))
	}
}

func TestEngineHubsServedFromCache(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	// Publish the shared fallback before measuring cache-only Home reads.
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitGenericReady(h.e, waitCtx); err != nil {
		t.Fatal(err)
	}
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	h.rebuild(u)
	before := h.cat.callCount("similar") + h.cat.callCount("list") + h.cat.callCount("browse")
	for i := 0; i < 20; i++ {
		if _, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12); err != nil {
			t.Fatal(err)
		}
	}
	after := h.cat.callCount("similar") + h.cat.callCount("list") + h.cat.callCount("browse")
	if after != before {
		t.Fatalf("serving Home hit the catalogue sources %d times", after-before)
	}

	// A stale model is still served immediately while a rebuild runs.
	h.clock.Set(testNow.Add(4 * time.Hour))
	h.e.mu.Lock()
	old := h.e.models[1]
	h.e.mu.Unlock()
	if _, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow.Add(4*time.Hour), core.DeviceTV), 12); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	f := h.e.flights[1]
	h.e.mu.Unlock()
	if f != nil {
		<-f.done
	}
	h.e.mu.Lock()
	fresh := h.e.models[1]
	h.e.mu.Unlock()
	if fresh == old || !fresh.builtAt.After(old.builtAt) {
		t.Fatal("stale model was not rebuilt in the background")
	}
}

func TestPageRefreshesSharedModelOnlyWhenNeeded(t *testing.T) {
	ready := make(chan struct{})
	h := newHarness(t, func(o *Options) { o.Ready = ready })
	ctx := t.Context()
	if err := homepublish.LibraryChanged(ctx, h.db); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1}
	personal := &userModel{user: *viewer, builtAt: testNow, libraryRevision: 1}
	shared := &userModel{generic: true, builtAt: testNow}
	h.e.mu.Lock()
	h.e.models[viewer.ID], h.e.models[genericID] = personal, shared
	h.e.mu.Unlock()

	hc := hubContext(testNow, core.DeviceTV)
	hc.SectionID = 1
	got, _ := h.e.modelForPage(ctx, viewer, hc, "", false)
	if got != personal || h.e.BackgroundBusy() != 0 {
		t.Fatalf("page using the personal model queued work: selected personal = %t, busy = %d", got == personal, h.e.BackgroundBusy())
	}

	h.e.modelForPage(ctx, viewer, hc, "", true)
	h.e.mu.Lock()
	queued := h.e.flights[genericID] != nil
	h.e.mu.Unlock()
	if !queued {
		t.Fatal("page using the shared chart did not queue a refresh for its old library revision")
	}
}

// TestUnguardedHomeSampleCountsStartupBuild shows the cache measurement
// counting catalogue work that was only paused, then shows the same Home
// calls stay at zero once that startup build has been waited out.
func TestHomeBuildStartsOnUse(t *testing.T) {
	hold := make(chan struct{})
	reached := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	defer release()
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		cat.holdSources = hold
		cat.sourcesHeld = reached
	})
	h.e.mu.Lock()
	startupFlight := h.e.flights[genericID]
	h.e.mu.Unlock()
	if startupFlight != nil {
		t.Fatal("startup queued a generic model")
	}
	if _, err := h.e.HomeHubsFor(t.Context(), nil, hubContext(testNow, core.DeviceTV), 12); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("first-use generic build did not reach a catalogue source")
	}
	paused := catalogueSources(h.cat)
	if paused != 0 {
		t.Fatalf("first-use source calls were counted while held: %d", paused)
	}
	release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := waitGenericReady(h.e, ctx); err != nil {
		t.Fatal(err)
	}
	if got := catalogueSources(h.cat); got <= paused {
		t.Fatalf("paused first-use build added no catalogue calls (%d -> %d); an unguarded sample would not have been contaminated", paused, got)
	}
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	h.rebuild(u)
	before := catalogueSources(h.cat)
	for i := 0; i < 20; i++ {
		if _, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12); err != nil {
			t.Fatal(err)
		}
	}
	if after := catalogueSources(h.cat); after != before {
		t.Fatalf("Home after publication hit the catalogue sources %d times", after-before)
	}
}

func catalogueSources(c *fakeCatalog) int {
	return c.callCount("similar") + c.callCount("list") + c.callCount("browse")
}

// waitGenericReady explicitly requests the shared artifact for this fixture.
func waitGenericReady(e *Engine, ctx context.Context) error {
	e.readPublishedModel(ctx, genericID)
	e.mu.Lock()
	ready := e.models[genericID] != nil
	e.mu.Unlock()
	if ready {
		return nil
	}
	f := e.ensureModel(genericID)
	select {
	case <-f.done:
	case <-ctx.Done():
		return fmt.Errorf("generic model build did not finish: %w", ctx.Err())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.models[genericID] == nil {
		return errors.New("generic model build finished without a model")
	}
	return nil
}

func TestEngineRebuildsAfterStateChanges(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.RebuildDebounce = 20 * time.Millisecond })
	ctx := context.Background()
	u := core.User{ID: 1}
	m1 := h.rebuild(u)
	if m1.taste.Confidence != 0 {
		t.Fatal("new viewer has taste")
	}
	sciFiFan(h, 1) // completions → stopped events → debounced rebuild
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.e.mu.Lock()
		m := h.e.models[1]
		h.e.mu.Unlock()
		if m != m1 && m.taste.Confidence > 0.3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("model not rebuilt after watch-state changes")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Timeline ticks while playing do not trigger rebuilds.
	h.e.mu.Lock()
	pending := len(h.e.debounce)
	h.e.mu.Unlock()
	h.e.handleEvent(ctx, state.Event{Kind: state.EventProgress, UserID: 1, Key: movieKey(1, 1), Fraction: 0.3, State: "playing", At: testNow})
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if len(h.e.debounce) != pending {
		t.Fatal("a playing tick scheduled a rebuild")
	}
}

func TestPreviewMatchesHubs(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	h.rebuild(u)
	for _, hc := range []core.HubContext{hubContext(testNow, core.DeviceTV), hubContext(testNow.Add(-12*time.Hour), core.DeviceMobile)} {
		p, err := h.e.PreviewHome(ctx, &u, hc, "", 12)
		if err != nil {
			t.Fatal(err)
		}
		hubs, _ := h.e.HomeHubsFor(ctx, &u, hc, 12)
		var fromPreview []core.Hub
		for _, r := range p.Rows {
			if r.Hidden || r.HubID == "home.playlists" {
				continue
			}
			fromPreview = append(fromPreview, r.Hub)
		}
		if len(fromPreview) != len(hubs) {
			t.Fatalf("preview rows %v vs hubs %v", hubIDsOf(fromPreview), hubIDsOf(hubs))
		}
		for i := range hubs {
			if hubs[i].ID != fromPreview[i].ID {
				t.Fatalf("row %d: preview %s vs hubs %s", i, fromPreview[i].ID, hubs[i].ID)
			}
			if hubs[i].ID == "home.continue" {
				continue
			}
			if len(hubs[i].Items) != len(fromPreview[i].Items) {
				t.Fatalf("row %s item counts differ", hubs[i].ID)
			}
			for j := range hubs[i].Items {
				if hubs[i].Items[j].Key != fromPreview[i].Items[j].Key {
					t.Fatalf("row %s item %d differs", hubs[i].ID, j)
				}
			}
		}
		if p.Context.Device != hc.Device {
			t.Fatalf("preview context = %+v", p.Context)
		}
		for _, r := range p.Rows {
			if r.Reason == "" || r.Source == "" || r.Kind == "" {
				t.Fatalf("row without explanation: %+v", r)
			}
			if r.Source == core.RowSourceEngine && len(r.Items) > 0 && len(r.ItemReasons) == 0 {
				t.Fatalf("row %s has no item reasons", r.HubID)
			}
		}
	}
	sec := hubContext(testNow, core.DeviceTV)
	sec.SectionID = 2
	p, _ := h.e.PreviewHome(ctx, &u, sec, "library:2", 12)
	if len(p.Rows) < 3 || rowByKind(p.Rows, KindTrending) == nil {
		t.Fatalf("section preview missing suggestions: %v", kindsOf(p.Rows))
	}
	hubs, _ := h.e.SectionHubsFor(ctx, &u, core.TypeShow, sec, 12)
	var previewRecommendations []string
	for _, row := range p.Rows {
		if !row.Hidden && row.Kind != KindContinue && row.Kind != KindRecentlyAdded {
			previewRecommendations = append(previewRecommendations, row.HubID)
		}
	}
	if got := hubIDsOf(hubs); !slices.Equal(got, previewRecommendations) {
		t.Fatalf("section hubs %v vs preview %v", got, previewRecommendations)
	}
	for _, hb := range hubs {
		for _, it := range hb.Items {
			if it.Type == core.TypeMovie {
				t.Fatalf("movie %s in TV section row %s", it.Title, hb.ID)
			}
		}
	}
}

func TestColdTasteOverrideBuildsBeforeFirstHome(t *testing.T) {
	h := newHarness(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	overrides := []core.TasteOverride{{Kind: "genre", Value: "Science Fiction", Weight: -1}}

	taste, err := h.e.SetTasteOverrides(ctx, &u, overrides)
	if err != nil || len(taste.Overrides) != 1 || taste.Overrides[0] != overrides[0] {
		t.Fatalf("corrected taste: %+v, %v", taste, err)
	}
	model := h.e.modelFor(ctx, &u, false)
	if model == nil || model.generic || model.user.ID != u.ID {
		t.Fatalf("first Home used the wrong model: %+v", model)
	}
	corrections := model.taste.Profile(nil).Overrides
	if len(corrections) != 1 || corrections[0] != overrides[0] {
		t.Fatalf("first Home used the wrong corrections: %+v", corrections)
	}
}

func TestOverridesAndLayoutPersist(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	h.rebuild(u)
	_, err := h.e.SetTasteOverrides(ctx, &u, []core.TasteOverride{{Kind: "mood", Value: "x", Weight: 3}})
	var ve *ValidationError
	if !errors.As(err, &ve) || len(ve.Problems) != 2 {
		t.Fatalf("invalid overrides: %v", err)
	}
	p, err := h.e.SetTasteOverrides(ctx, &u, []core.TasteOverride{{Kind: "genre", Value: "Science Fiction", Weight: -1}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Genres[0].Name != "Science Fiction" || p.Genres[0].Weight != -1 || len(p.Overrides) != 1 {
		t.Fatalf("profile after override = %+v", p.Genres)
	}
	hubs, _ := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
	for _, hb := range hubs {
		if hb.ID == "home.top10" {
			for _, it := range hb.Items {
				if overlap(normGenres(it.Genres), []string{"Science Fiction"}) {
					t.Fatalf("override ignored: %s in Top 10", it.Title)
				}
			}
		}
	}

	saved, err := h.e.SavePage(ctx, rpage(core.PageHome, prow(KindTrending, core.PlacementPinned, 1)))
	if err != nil || len(saved.Rows) != 1 || saved.UpdatedAt.IsZero() || saved.Revision != 1 {
		t.Fatalf("save page = %+v %v", saved, err)
	}
	// A fresh engine over the same database loads it.
	e2, err := New(Options{DB: h.db, Catalog: h.cat, Logger: quietLogger(), Now: h.clock.Now, Location: time.UTC, RefreshEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	got, ok := e2.Page(ctx, core.PageHome)
	if !ok || len(got.Rows) != 1 || got.Rows[0].Source.Kind != KindTrending || got.Rows[0].Placement.Mode != core.PlacementAuto {
		t.Fatalf("persisted page = %+v", got)
	}
	os, _ := e2.store.overrides(ctx, 1)
	if len(os) != 1 {
		t.Fatalf("persisted overrides = %+v", os)
	}
	avail := h.e.SourceInfos()
	if len(avail) < len(kinds) || avail[0].Kind != KindContinue {
		t.Fatalf("row sources = %+v", avail[:3])
	}
}

func TestInsightsAndActivity(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.users.users = []core.User{{ID: 1, Username: "alice"}, {ID: 2, Username: "bob"}}
	u := core.User{ID: 1}
	film := h.cat.titles[movieKey(6, 2)]
	h.e.RecordImpressions(&u, hubContext(testNow.Add(-time.Hour), core.DeviceTV), []core.Hub{{ID: "home.hiddengems", Title: "Hidden Gems for You", Items: []core.Title{film}}, {ID: "home.trending", Title: "Trending", Items: []core.Title{h.cat.titles[movieKey(1, 1)]}}})
	h.finish(1, film.Key, testNow.Add(-50*time.Minute))
	h.finish(2, movieKey(2, 2), testNow.AddDate(0, 0, -3))
	h.e.syncEvents(ctx)
	h.clock.Set(testNow.Add(2 * time.Hour))

	ins, err := h.e.RowInsights(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	byKind := map[string]core.RowInsight{}
	for _, r := range ins {
		byKind[r.HubID] = r
	}
	g := byKind[KindHiddenGems]
	if g.Impressions7d != 1 || g.Plays7d != 1 || !g.LowSample || g.PlayRate != 1 || g.Title != "Hidden Gems for You" {
		t.Fatalf("hidden gems insight = %+v", g)
	}
	if tr := byKind[KindTrending]; tr.Impressions7d != 1 || tr.Plays7d != 0 {
		t.Fatalf("trending insight = %+v", tr)
	}
	if ins[0].HubID != KindHiddenGems {
		t.Fatalf("insights order = %+v", ins)
	}

	days, err := h.e.Activity(ctx, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 30 || days[29].Date != "2026-10-14" {
		t.Fatalf("activity days = %d, last %s", len(days), days[len(days)-1].Date)
	}
	if days[29].Plays != 1 || days[29].UniqueViewers != 1 || days[29].Hours < 1.1 {
		t.Fatalf("today = %+v", days[29])
	}
	if days[26].Plays != 1 {
		t.Fatalf("three days ago = %+v", days[26])
	}

	if err := h.e.refreshViewerStats(ctx, true); err != nil {
		t.Fatal(err)
	}
	stats, err := h.e.ViewerStats(ctx, []int64{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if stats[1].Plays30d != 1 || stats[1].HoursWatched30d < 1.1 || stats[1].LastActive.IsZero() || stats[3].Plays30d != 0 {
		t.Fatalf("viewer stats = %+v", stats)
	}
	recent, err := h.e.RecentActivity(ctx, 1, 10)
	if err != nil || len(recent) != 1 || !recent[0].Completed || recent[0].Progress != 1 || recent[0].Title.Key != film.Key {
		t.Fatalf("recent = %+v %v", recent, err)
	}
	partial := movieKey(3, 2)
	if _, err := (timeline.Writer{State: h.st, Store: &timeline.Store{}, Now: time.Now}).StoreTimeline(ctx, 1, partial, 20*time.Minute, time.Hour, "playing", "partial", nil); err != nil {
		t.Fatal(err)
	}
	recent, err = h.e.RecentActivity(ctx, 1, 1)
	if err != nil || len(recent) != 1 || recent[0].Title.Key != partial || recent[0].Completed || recent[0].Progress != .333 {
		t.Fatalf("partial viewing must lead bounded activity: %+v %v", recent, err)
	}
	history, err := h.st.History(ctx, 1, time.Time{}, 10)
	if err != nil || len(history) != 2 || history[0].Key != film.Key || history[1].Key != film.Key {
		t.Fatalf("owner activity must not change Plex viewing history: %+v %v", history, err)
	}
	h.clock.Set(testNow.Add(3 * time.Hour))
	if _, err := (timeline.Writer{State: h.st, Store: &timeline.Store{}, Now: time.Now}).StoreTimeline(ctx, 1, film.Key, 30*time.Minute, time.Hour, "playing", "rewatch", nil); err != nil {
		t.Fatal(err)
	}
	recent, err = h.e.RecentActivity(ctx, 1, 10)
	if err != nil || len(recent) != 2 || recent[0].Title.Key != film.Key || recent[0].Completed || recent[0].Progress != .5 || recent[1].Title.Key != partial {
		t.Fatalf("a partial rewatch must appear once as in progress: %+v %v", recent, err)
	}
}

func TestRecommendationExposureConversion(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	viewer := core.User{ID: 1}
	other := core.User{ID: 2}
	first := h.cat.titles[movieKey(6, 2)]
	second := h.cat.titles[movieKey(6, 3)]
	since := testNow.Add(-time.Hour)
	hub := []core.Hub{{ID: "home.showcase.thriller", Title: "Acclaimed Thrillers", Items: []core.Title{first, second}}}
	for _, at := range []time.Time{since, since.Add(time.Minute)} {
		h.e.RecordImpressions(&viewer, hubContext(at, core.DeviceTV), hub)
	}
	h.e.RecordNeutralImpression(&viewer, core.NeutralImpression{
		Surface: "silo", RowID: hub[0].ID, Kind: KindShowcase, Title: hub[0].Title, Placement: "home", Rank: 3,
		Situation: core.HomeSituation{Now: since}, Items: []core.RatingKey{first.Key},
	})
	h.e.RecordNeutralImpression(&viewer, core.NeutralImpression{
		Surface: "stremio", RowID: hub[0].ID, Kind: KindShowcase, Title: hub[0].Title, Rank: 0,
		Situation: core.HomeSituation{Now: since}, Items: []core.RatingKey{first.Key},
	})
	h.e.RecordImpressions(&other, hubContext(since, core.DeviceTV), []core.Hub{
		{ID: "home.showcase.comedy", Title: "Acclaimed Comedies", Items: []core.Title{first}},
	})
	h.e.Flush(ctx)

	// The most recent home row is an exposure candidate for the playback app
	// only. Two starts from the same Plex exposure can convert it only once.
	play := func(title core.Title, app core.Protocol, at time.Time) {
		ev := state.Event{Kind: state.EventProgress, UserID: viewer.ID, Key: title.Key,
			Duration: time.Hour, State: "playing", At: at, Origin: state.Origin{Surface: app}}
		h.e.trackProgress(ctx, ev)
		ev.At, ev.Completed, ev.Fraction, ev.State = at.Add(10*time.Minute), true, 1, "stopped"
		h.e.trackProgress(ctx, ev)
	}
	play(first, "plex", testNow)
	play(second, "plex", testNow.Add(time.Minute))
	play(first, "silo", testNow.Add(2*time.Minute))
	play(first, "jellyfin", testNow.Add(3*time.Minute))
	for range 2 {
		h.e.ObserveDeliveredPlay("stremio-play", viewer.ID, first.Key, "stremio", testNow.Add(4*time.Minute))
	}
	h.e.ObserveDeliveredPlay("xtream-play", viewer.ID, first.Key, "xtream", testNow.Add(5*time.Minute))
	h.e.syncEvents(ctx)
	h.clock.Set(testNow.Add(12 * time.Hour))

	report, err := h.e.RecommendationReport(ctx, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Rows) != 1 || report.Impressions != 4 || report.Plays != 3 || report.Measured != 2 ||
		report.Completed != 2 || report.WatchedMS != (2*time.Hour).Milliseconds() ||
		report.AttributedStarts != 4 || report.Starts != 6 {
		t.Fatalf("report = %+v", report)
	}
	if row := report.Rows[0]; row.Title != "Acclaimed by Genre" || !row.LowSample ||
		row.Viewers != 2 || row.RankRate <= 0 || row.RankRate >= 3.0/4 {
		t.Fatalf("row = %+v", row)
	}
	detail, err := h.e.RecommendationDetail(ctx, 7, KindShowcase, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Apps) != 3 || len(detail.Viewers) != 1 || len(detail.Positions) != 2 ||
		detail.Positions[1].Key != "4" || detail.Positions[1].Plays != 1 ||
		len(detail.Top) != 2 || detail.Top[0].Plays != 3 || len(detail.Unplayed) != 0 {
		t.Fatalf("detail = %+v", detail)
	}
}

func TestScoreTitles(t *testing.T) {
	h := newHarness(t, nil)
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	titles := []core.Title{h.cat.titles[movieKey(0, 12)], h.cat.titles[movieKey(4, 12)]}
	cold, err := h.e.ScoreTitles(t.Context(), &u, titles)
	if err != nil || len(cold) != 0 {
		t.Fatalf("cold scores = %v, error = %v", cold, err)
	}
	h.rebuild(u)
	scores, err := h.e.ScoreTitles(context.Background(), &u, titles)
	if err != nil {
		t.Fatal(err)
	}
	if scores[titles[0].Key] <= scores[titles[1].Key] {
		t.Fatalf("a sci-fi fan should score sci-fi higher: %v", scores)
	}
}
