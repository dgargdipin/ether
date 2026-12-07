package personalize

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plex count is a card window, not permission to remove otherwise full shelves.
func TestShelfIdentitySurvivesSmallCardWindows(t *testing.T) {
	for _, spec := range []struct {
		kind, id string
		minimum  int
	}{
		{KindTopRated, "toprated", 5}, {KindShowcase, "showcase.comedy", 6},
	} {
		t.Run(spec.id, func(t *testing.T) {
			cat := newFakeCatalog(testNow)
			var keys []core.RatingKey
			for i := 1; i <= 12; i++ {
				keys = append(keys, movieKey(0, i))
			}
			row := testRow(spec.kind, spec.id, items(cat, keys...))
			row.minItems = spec.minimum
			row.coldHome = true
			for _, count := range []int{12, 4, 1, 5, 6, 12} {
				t.Run(fmt.Sprint(count), func(t *testing.T) {
					rows := run(emptyModel(row), func(a *assembly) { a.limit = count; a.minRow = 12 })
					if len(rows) != 1 || rows[0].HubID != "home."+spec.id || len(rows[0].Items) != count {
						t.Fatalf("count=%d: rows=%v; want same shelf with %d cards", count, kindsOf(rows), count)
					}
				})
			}
			// A genuine shortage still suppresses the row at the normal window.
			row.items = row.items[:3]
			rows := run(emptyModel(row), func(a *assembly) { a.limit = 12; a.minRow = 12 })
			if len(rows) != 1 || !rows[0].Hidden || rows[0].EmptyReason != "minimum-size" || rows[0].EmptyCount != 3 || rows[0].MinimumCount != 12 {
				t.Fatalf("expected a hidden shelf with its actual and minimum counts: %+v", rows)
			}
		})
	}
}

func TestOwnerCollectionRowExemptFromEngineMinRowItemsFloor(t *testing.T) {
	cat := newFakeCatalog(testNow)
	var keys []core.RatingKey
	for i := 1; i <= 5; i++ {
		keys = append(keys, movieKey(0, i))
	}
	cands := items(cat, keys...)
	hub := core.Hub{
		ID:       "collection.my-list",
		Title:    "My List",
		Style:    "shelf",
		Promoted: true,
	}
	ownerRow := &candRow{
		kind:      KindCollectionPrefix + "my-list",
		id:        hub.ID,
		title:     hub.Title,
		source:    core.RowSourceOwner,
		items:     cands,
		minItems:  3,
		keepOrder: true,
		scale:     1,
		hub:       &hub,
	}
	rows := run(emptyModel(), func(a *assembly) {
		a.owner = []*candRow{ownerRow}
		a.limit = 12
		a.minRow = 12
	})
	if len(rows) != 1 || rows[0].HubID != "collection.my-list" || len(rows[0].Items) != 5 {
		t.Fatalf("owner collection row dropped under minRow=12: %+v", rows)
	}
}

func TestPresentedShelfSurvivesWiderCountExpansion(t *testing.T) {
	cat := newFakeCatalog(testNow)
	var keys []core.RatingKey
	for g := 0; g < 2; g++ {
		for i := 1; i <= 12; i++ {
			keys = append(keys, movieKey(g, i))
		}
	}
	// At count=8, both rows get 8 items. At count=50, trending takes up to 16
	// items, leaving showcase with only its 8 previously presented items (<12).
	topKeys := keys[:16]
	showcaseKeys := keys[5:16] // 11 items total; 8 unique when trending only took 8
	top := testRow(KindTrending, "trending", items(cat, topKeys...))
	showcase := testRow(KindShowcase, "showcase.crime", items(cat, showcaseKeys...))
	showcase.minItems = 6
	showcase.coldOnly = true

	e := &Engine{opts: Options{Now: func() time.Time { return testNow }}}
	makeA := func(limit int, generic bool) *assembly {
		m := emptyModel(top, showcase)
		m.generic = generic
		return &assembly{
			model:   m,
			user:    core.User{ID: 1},
			hc:      hubContext(testNow, core.DeviceWeb),
			limit:   limit,
			maxRows: 20,
			minRow:  12,
			day:     dayOf(testNow, time.UTC),
		}
	}
	first := e.assemblePage(makeA(8, true), memoKey{user: 1, limit: 8, model: 1}, false)
	if len(first) != 2 {
		t.Fatalf("initial count=8 rows=%v; want 2", kindsOf(first))
	}
	// Subsequent /hubs/items fetch at count=50 after personal cold-start model finishes.
	second := e.assemblePage(makeA(50, false), memoKey{user: 1, limit: 50, model: 2}, false)
	var found bool
	for _, r := range second {
		if r.HubID == "home.showcase.crime" && len(r.Items) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("home.showcase.crime disappeared on count=50 expansion: %v", kindsOf(second))
	}
}

func TestLibraryRecommendationDraftInvalidatesRememberedRows(t *testing.T) {
	h := newHarness(t, func(opts *Options) { opts.Ready = make(chan struct{}) })
	e := h.e
	viewer := &core.User{ID: 11, IsOwner: true}
	var headlineKeys, discoveryKeys []core.RatingKey
	for i := 1; i <= 10; i++ {
		headlineKeys = append(headlineKeys, movieKey(0, i))
	}
	for g := 1; g <= 3; g++ {
		for i := 1; i <= 24; i++ {
			discoveryKeys = append(discoveryKeys, movieKey(g, i))
		}
	}
	top10 := testRow(KindTop10, "top10", items(h.cat, headlineKeys...))
	top10.minItems, top10.maxItems = 5, 10
	discovery := testRow(KindHiddenGems, "hiddengems", items(h.cat, append(headlineKeys, discoveryKeys...)...))
	for i := range headlineKeys {
		discovery.items[i].base += 10
	}
	trending := testRow(KindTrending, "trending", items(h.cat, discoveryKeys[:8]...))
	install := func(rev uint64, rows ...*candRow) {
		t.Helper()
		model := emptyModel(rows...)
		model.version = rev
		model.builtAt = testNow
		model.taste = &Taste{Confidence: 1}
		e.mu.Lock()
		e.models[viewer.ID] = model
		e.mu.Unlock()
	}
	hc := hubContext(testNow, core.DeviceWeb)
	hc.SectionID = 1
	ctx := t.Context()
	install(1, discovery)
	old, err := e.SectionHubsFor(ctx, viewer, core.TypeMovie, hc, 12)
	if err != nil || len(old) != 1 || old[0].ID != "movie.hiddengems" {
		t.Fatalf("initial library = %v, %v", hubIDsOf(old), err)
	}
	for _, key := range headlineKeys {
		if !slices.ContainsFunc(old[0].Items, func(title core.Title) bool { return title.Key == key }) {
			t.Fatalf("initial library didn't reserve Top 10 candidate %v", key)
		}
	}
	install(2, discovery, top10, trending)
	if got := e.RecommendationRevision(viewer.ID); got != 2 {
		t.Fatalf("installed revision = %d", got)
	}
	want := []string{"movie.trending", "movie.top10", "movie.hiddengems"}
	for _, count := range []int{12, 1, 14, 50, 12} {
		got, err := e.SectionHubsFor(ctx, viewer, core.TypeMovie, hc, count)
		if err != nil || !slices.Equal(hubIDsOf(got), want) {
			t.Fatalf("count %d library = %v, %v, want %v", count, hubIDsOf(got), err, want)
		}
		if len(got[0].Items) > count || len(got[1].Items) != min(10, count) || len(got[2].Items) > count {
			t.Fatalf("count %d yielded %d, %d, %d cards", count, len(got[0].Items), len(got[1].Items), len(got[2].Items))
		}
		if count == 50 && len(got[2].Items) != 50 {
			t.Fatalf("wide request returned %d cards for %s, want 50", len(got[2].Items), got[2].ID)
		}
	}
	preview, err := e.PreviewPage(ctx, viewer, core.LibraryPage(1, "recommended"), core.PagePreviewRequest{Device: core.DeviceWeb, At: testNow})
	if err != nil {
		t.Fatal(err)
	}
	previewIDs := pageVisibleIDs(preview.Rows)
	wantPreview := append(slices.Clone(want), "movie.recentlyadded.1")
	if !slices.Equal(previewIDs, wantPreview) {
		t.Fatalf("preview rows = %v, want %v", previewIDs, wantPreview)
	}
}
