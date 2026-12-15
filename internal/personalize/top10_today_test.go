package personalize

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTop10TodayStudioAndViewerPageShareChart(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var studio *collections.Service
	h := newHarness(t, func(opts *Options) {
		studio, err = collections.New(db, opts.Catalog, quietLogger(), collections.WithNow(func() time.Time { return testNow }))
		if err != nil {
			t.Fatal(err)
		}
		opts.Collections = studio
	})
	if err := h.e.InitializeEtherCollections(ctx); err != nil {
		t.Fatal(err)
	}
	<-h.e.request(genericID).done
	spec, err := studio.GetSpec(ctx, etherRowCollectionID(KindTop10Today))
	if err != nil {
		t.Fatal(err)
	}
	spec.ContentScope = []string{"movie"}
	spec.Sort, spec.SortDesc, spec.Limit = "rating", true, 5
	if _, err := studio.UpdateSpec(ctx, spec.ID, *spec); err != nil {
		t.Fatal(err)
	}
	preview, err := studio.Preview(ctx, *spec, 60)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]core.RatingKey, 0, 5)
	for _, title := range preview.Items {
		if title.Type != core.TypeMovie {
			t.Fatalf("movie studio preview contains %s", title.Type)
		}
		want = append(want, title.Key)
	}
	if len(want) != 5 {
		t.Fatalf("studio preview = %v, want five movies", want)
	}
	viewer := &core.User{ID: 27}
	h.finish(viewer.ID, want[0], testNow.AddDate(0, 0, -2))
	if err := h.e.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	page := libPage(core.LibraryMovies)
	mustSavePage(t, h.e, rpage(page, prow(KindTop10Today, core.PlacementPinned, 1)))
	hc := hubContext(testNow, core.DeviceTV)
	for _, user := range []*core.User{{}, viewer} {
		rows := h.e.home(ctx, user, hc, core.TypeMovie, 12, true).Rows
		var got []core.RatingKey
		for _, row := range rows {
			if row.Kind == KindTop10Today && !row.Hidden {
				for _, title := range row.Items {
					got = append(got, title.Key)
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("viewer %d got %v, studio showed %v", user.ID, got, want)
		}
	}
}

func TestTop10TodayPresentBeforeSharedModelLands(t *testing.T) {
	ready := make(chan struct{})
	var closeOnce sync.Once
	release := func() { closeOnce.Do(func() { close(ready) }) }
	t.Cleanup(release)

	h := newHarness(t, func(opts *Options) { opts.Ready = ready })
	ctx := t.Context()
	hc := hubContext(testNow, core.DeviceTV)

	// Viewer 1 builds while the background generic startup model is still held.
	// Pre-seed a watched title from the trending list so we also verify the
	// fallback chart stays server-wide (does not exclude viewer history).
	watched := h.cat.lists["trending_day:movie"][0]
	viewer1 := core.User{ID: 41, Username: "early"}
	h.finish(viewer1.ID, watched, testNow.AddDate(0, 0, -1))
	h.rebuild(viewer1)

	if h.e.hasSharedChart() {
		t.Fatal("shared generic model installed while Ready gate was held")
	}

	preview, err := h.e.PreviewHome(ctx, &viewer1, hc, "", 12)
	if err != nil {
		t.Fatal(err)
	}
	top := rowByKind(visibleEngineRows(preview.Rows), KindTop10Today)
	if top == nil {
		t.Fatalf("PreviewHome missing %s before shared model landed: %v", KindTop10Today, kindsOf(preview.Rows))
	}
	if !strings.Contains(top.Title, "Test Server") || len(top.Items) != 10 {
		t.Fatalf("PreviewHome top 10 today = %q, %d items", top.Title, len(top.Items))
	}
	if !slices.ContainsFunc(top.Items, func(title core.Title) bool { return title.Key == watched }) {
		t.Fatalf("fallback Top 10 Today excluded viewer's watched title %v", watched)
	}

	hubs, err := h.e.HomeHubsFor(ctx, &viewer1, hc, 12)
	if err != nil {
		t.Fatal(err)
	}
	foundHub := false
	for _, hub := range hubs {
		if hub.ID == "home.top10.today" && len(hub.Items) == 10 {
			foundHub = true
			break
		}
	}
	if !foundHub {
		t.Fatalf("HomeHubsFor missing home.top10.today before shared model landed: %v", hubIDsOf(hubs))
	}

	previewRevision := h.e.PageListingRevision(viewer1.ID, hc.Now)
	// Publish the shared chart between preview and the next listing.
	release()
	if err := waitGenericReady(h.e, ctx); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	shared := h.e.models[genericID]
	m1 := h.e.models[viewer1.ID]
	h.e.mu.Unlock()
	if got := h.e.PageListingRevision(viewer1.ID, hc.Now); got != previewRevision {
		t.Fatalf("chart publication changed the selected page revision: %s -> %s", previewRevision, got)
	}
	_, nextChart := h.e.pageModelFor(&viewer1, hc.Now.Add(time.Minute), "")
	if nextChart != shared {
		t.Fatal("the next minute did not select the shared chart")
	}
	merged, chartVer := withSharedChart(m1, shared)
	if chartVer != shared.version || len(rowsOfKind(merged, KindTop10Today)) != 1 {
		t.Fatalf("withSharedChart version = %d (want %d), chart rows = %d", chartVer, shared.version, len(rowsOfKind(merged, KindTop10Today)))
	}

	viewer2 := core.User{ID: 42, Username: "warm"}
	m2 := h.rebuild(viewer2)
	if got := len(rowsOfKind(m2, KindTop10Today)); got != 0 {
		t.Fatalf("viewer built after shared model stored %d duplicate %s rows", got, KindTop10Today)
	}
	preview2, err := h.e.PreviewHome(ctx, &viewer2, hc, "", 12)
	if err != nil {
		t.Fatal(err)
	}
	if top2 := rowByKind(visibleEngineRows(preview2.Rows), KindTop10Today); top2 == nil || len(top2.Items) != 10 {
		t.Fatalf("warm PreviewHome top 10 today = %v, want 10 items", top2)
	}
}
