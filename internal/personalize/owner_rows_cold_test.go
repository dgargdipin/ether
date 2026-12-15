package personalize

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// gatedCollections serves fixed owner rows, but each fetch blocks until the
// test opens the gate (a cold catalogue index or a slow collection build).
type gatedCollections struct {
	mu    sync.Mutex
	rows  []core.CollectionRow
	gate  chan struct{}
	calls int
}

func (g *gatedCollections) LayoutRow(ctx context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	g.mu.Lock()
	g.calls++
	gate := g.gate
	rows := g.rows
	g.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for i := range rows {
		if rows[i].CollectionID == id {
			r := rows[i]
			return &r, nil
		}
	}
	return nil, core.ErrNotFound
}

func (g *gatedCollections) setGate(c chan struct{}) {
	g.mu.Lock()
	g.gate = c
	g.mu.Unlock()
}

func hasHub(hubs []core.Hub, id string) bool {
	for _, h := range hubs {
		if h.ID == id {
			return true
		}
	}
	return false
}

// ownerSectionHarness places owner collection 6 on the Movies page.
func ownerSectionHarness(t *testing.T) (*harness, *gatedCollections, func(time.Time) []core.Hub) {
	t.Helper()
	cols := &gatedCollections{}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		var picks []core.Title
		for j := 0; j < 6; j++ {
			picks = append(picks, cat.titles[movieKey(8, j)])
		}
		cols.rows = []core.CollectionRow{{CollectionID: "6",
			Hub: core.Hub{ID: "collection.6", Title: "Marvel Cinematic Universe", Type: core.TypeMovie, Items: picks}}}
		o.Collections = cols
	})
	ctx := context.Background()
	_ = ctx
	mustSavePage(t, h.e, rpage(libPage(1), prow(KindCollectionPrefix+"6", core.PlacementPinned, 1)))
	u := core.User{ID: 1, IsOwner: true}
	h.rebuild(u)
	movies := func(at time.Time) []core.Hub {
		t.Helper()
		hc := hubContext(at, core.DeviceDesktop)
		hc.SectionID = 1
		hubs, err := h.e.SectionHubsFor(ctx, &u, core.TypeMovie, hc, 12)
		if err != nil {
			t.Fatal(err)
		}
		return hubs
	}
	return h, cols, movies
}

// warmMovies loads Movies until the owner rows are stored (the viewer
// navigating away and back).
func warmMovies(t *testing.T, movies func(time.Time) []core.Hub, at time.Time) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !hasHub(movies(at), "collection.6") {
		if time.Now().After(deadline) {
			t.Fatal("owner collection never appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Issue #270: an owner collection placed on the Movies page must be on the
// first Movies load after a restart, and on the first load of a new hour,
// daypart or day, not only after the viewer navigates away and back.
func TestOwnerCollectionOnFirstSectionLoad(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		_, cols, movies := ownerSectionHarness(t)
		// The first fetch takes a moment; the first load waits for it.
		gate := make(chan struct{})
		cols.setGate(gate)
		time.AfterFunc(50*time.Millisecond, func() { close(gate) })
		if hubs := movies(testNow); !hasHub(hubs, "collection.6") {
			t.Fatalf("first Movies load after a restart lacks the owner collection: %v", hubIDs(hubs))
		}
	})
	t.Run("new daypart", func(t *testing.T) {
		h, cols, movies := ownerSectionHarness(t)
		warmMovies(t, movies, testNow)
		// The stored rows still apply while a refresh is stuck behind a
		// slow source.
		blocked := make(chan struct{})
		t.Cleanup(func() { close(blocked) })
		cols.setGate(blocked)
		later := testNow.Add(3 * time.Hour)
		if core.DaypartAt(later) == core.DaypartAt(testNow) || later.Day() != testNow.Day() {
			t.Fatal("test needs a new daypart on the same day")
		}
		h.clock.Set(later)
		if hubs := movies(later); !hasHub(hubs, "collection.6") {
			t.Fatalf("first Movies load of a new daypart lacks the owner collection: %v", hubIDs(hubs))
		}
	})
	t.Run("new day", func(t *testing.T) {
		h, cols, movies := ownerSectionHarness(t)
		warmMovies(t, movies, testNow)
		blocked := make(chan struct{})
		t.Cleanup(func() { close(blocked) })
		cols.setGate(blocked)
		// The previous day's rows stand in while today's fetch runs.
		tomorrow := testNow.Add(24 * time.Hour)
		h.clock.Set(tomorrow)
		if hubs := movies(tomorrow); !hasHub(hubs, "collection.6") {
			t.Fatalf("first Movies load of a new day lacks the owner collection: %v", hubIDs(hubs))
		}
	})
}

func hubIDs(hubs []core.Hub) []string {
	out := make([]string, 0, len(hubs))
	for _, h := range hubs {
		out = append(out, h.ID)
	}
	return out
}

func TestOwnerInvalidationDiscardsInFlightRows(t *testing.T) {
	h, cols, movies := ownerSectionHarness(t)
	gate := make(chan struct{})
	cols.setGate(gate)
	_ = movies(testNow)
	h.e.mu.Lock()
	var old *ownerEntry
	for _, ent := range h.e.owner {
		old = ent
	}
	h.e.mu.Unlock()
	if old == nil {
		close(gate)
		t.Fatal("no owner fetch")
	}
	deadline := time.Now().Add(time.Second)
	for {
		cols.mu.Lock()
		started := cols.calls > 0
		cols.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("owner fetch did not start")
		}
		time.Sleep(time.Millisecond)
	}
	h.e.clearOwnerRows()
	cols.mu.Lock()
	cols.rows, cols.gate = nil, nil
	cols.mu.Unlock()
	close(gate)
	<-old.done
	if hubs := movies(testNow); hasHub(hubs, "collection.6") {
		t.Fatalf("invalidated collection returned: %v", hubIDs(hubs))
	}
}

// Issue #1304: reordering placed plugin/collection rows in a draft preview must
// reuse the cached rows in their new order instead of blanking them to
// "No titles right now" while a slow source is blocked.
func TestOwnerRowsSurvivePageReorder(t *testing.T) {
	cols := &gatedCollections{}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		var first, second, third []core.Title
		for j := 0; j < 4; j++ {
			first = append(first, cat.titles[movieKey(6, j)])
			second = append(second, cat.titles[movieKey(7, j)])
			third = append(third, cat.titles[movieKey(8, j)])
		}
		cols.rows = []core.CollectionRow{
			{CollectionID: "plugin:streaming/netflix", Hub: core.Hub{ID: "plugin:streaming/netflix", Title: "Latest Netflix Movies", Type: core.TypeMovie, Items: first}},
			{CollectionID: "plugin:streaming/prime", Hub: core.Hub{ID: "plugin:streaming/prime", Title: "Latest Amazon Prime Movies", Type: core.TypeMovie, Items: second}},
			{CollectionID: "6", Hub: core.Hub{ID: "collection.6", Title: "Staff Picks", Type: core.TypeMovie, Items: third}},
		}
		o.Collections = cols
	})
	ctx := t.Context()
	netflix := prow("plugin:streaming/netflix", core.PlacementPinned, 1)
	prime := prow("plugin:streaming/prime", core.PlacementPinned, 2)
	page := rpage(libPage(1), netflix, prime)
	page.ListOrder = true
	page = mustSavePage(t, h.e, page)

	initial, err := h.e.PreviewPage(ctx, nil, page.Key, core.PagePreviewRequest{At: testNow})
	if err != nil {
		t.Fatal(err)
	}
	rowItems := func(rows []core.HomeRow, rowID string) int {
		for _, r := range rows {
			if r.RowID == rowID && !r.Ghost {
				return len(r.Items)
			}
		}
		return 0
	}
	if rowItems(initial.Rows, netflix.ID) == 0 || rowItems(initial.Rows, prime.ID) == 0 {
		t.Fatalf("initial preview missing row items: %+v", initial.Rows)
	}

	cols.mu.Lock()
	callsBefore := cols.calls
	cols.mu.Unlock()
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })
	cols.setGate(blocked)

	reordered := clonePage(page)
	reordered.Rows = []core.Row{prime, netflix}
	reordered.Rows[0].Placement.Position = 1
	reordered.Rows[1].Placement.Position = 2

	after, err := h.e.PreviewPage(ctx, nil, page.Key, core.PagePreviewRequest{Page: &reordered, At: testNow})
	if err != nil {
		t.Fatal(err)
	}
	if rowItems(after.Rows, prime.ID) == 0 || rowItems(after.Rows, netflix.ID) == 0 {
		t.Fatalf("reordered preview blanked row items: %+v", after.Rows)
	}
	var gotOrder []string
	for _, r := range after.Rows {
		if r.RowID == prime.ID || r.RowID == netflix.ID {
			gotOrder = append(gotOrder, r.RowID)
		}
	}
	if len(gotOrder) != 2 || gotOrder[0] != prime.ID || gotOrder[1] != netflix.ID {
		t.Fatalf("reordered row order = %v, want [%s %s]", gotOrder, prime.ID, netflix.ID)
	}
	cols.mu.Lock()
	callsAfterReorder := cols.calls
	cols.mu.Unlock()
	if callsAfterReorder != callsBefore {
		t.Fatalf("pure reorder triggered %d extra collection fetches", callsAfterReorder-callsBefore)
	}

	// Adding an uncached row while a slow fetch is blocked must also keep
	// already-cached rows populated instead of blanking them.
	withAdded := clonePage(reordered)
	added := prow(KindCollectionPrefix+"6", core.PlacementPinned, 3)
	withAdded.Rows = append(withAdded.Rows, added)
	partial, err := h.e.PreviewPage(ctx, nil, page.Key, core.PagePreviewRequest{Page: &withAdded, At: testNow})
	if err != nil {
		t.Fatal(err)
	}
	if rowItems(partial.Rows, prime.ID) == 0 || rowItems(partial.Rows, netflix.ID) == 0 {
		t.Fatalf("adding a slow row blanked existing rows: %+v", partial.Rows)
	}
}
