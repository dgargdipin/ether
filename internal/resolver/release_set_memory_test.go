package resolver

import (
	"encoding/json"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// setClock is read by the service's background work.
type setClock struct{ passed atomic.Int64 }

func (c *setClock) now() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(c.passed.Load()))
}
func (c *setClock) advance(d time.Duration) { c.passed.Add(int64(d)) }

func storeReleaseSets(t *testing.T, titles, each int) (*Service, *fakeIndexer, *setClock) {
	t.Helper()
	db := store.OpenTest(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for title := range titles {
		for n := range each {
			// Not in name order: the stored order is what a menu keeps.
			id := fmt.Sprintf("indexer:%d-%d", title, (n*7)%each)
			name := fmt.Sprintf("Some.Movie.2024.1080p.WEB-DL.H.264-GRP%d", n)
			data, _ := json.Marshal(core.Release{ID: id, GUID: id, Name: name, Protocol: core.ProtocolUsenet, NZBURL: "https://indexer.example/nzb",
				Size: 8 << 30, PubDate: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), Info: releaseparse.Parse(name)})
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json) VALUES(?,?,1,?,?)`,
				int64(core.MovieKey(int64(title+1))), id, n, string(data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	indexer, clock := &fakeIndexer{}, &setClock{}
	cfg := testCfg()
	cfg.Resolver.SearchCacheTTL = config.Duration(defaultSearchCacheTTL)
	svc := New(indexer, fakeHealth{}, db, cfg, Options{Now: clock.now})
	t.Cleanup(func() { _ = svc.Close() })
	return svc, indexer, clock
}

func listTitles(svc *Service, from, to int) {
	for title := from; title < to; title++ {
		svc.ReleaseSetPublished(&core.Title{Key: core.MovieKey(int64(title + 1))})
		if idle := svc.ReleaseSetReadsIdle(); idle != nil && title%100 == 99 {
			<-idle
		}
	}
	if idle := svc.ReleaseSetReadsIdle(); idle != nil {
		<-idle
	}
}

func heldReleases(svc *Service) (sets, releases int) {
	svc.relSets.mu.Lock()
	defer svc.relSets.mu.Unlock()
	for _, set := range svc.relSets.sets {
		releases += set.held()
	}
	return len(svc.relSets.sets), releases
}

func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

func memberIDs(t *testing.T, svc *Service, title int) []string {
	t.Helper()
	members, _, known := svc.releaseSetFor(t.Context(), core.MovieKey(int64(title+1)))
	if !known {
		t.Fatalf("title %d lost its releases", title)
	}
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.rel.ID
	}
	return ids
}

// Listing a title reads its releases into memory. A large library must not
// add up there, an evicted title keeps its releases and their order, and it
// comes back from the database without a search.
func TestListedReleaseSetsStayBounded(t *testing.T) {
	const titles, each = 5000, 60
	// A small server: the count of titles alone would allow far more.
	previous := debug.SetMemoryLimit(1 << 30)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	svc, indexer, clock := storeReleaseSets(t, titles, each)
	before := liveHeap()
	listTitles(svc, 0, 1)
	first := memberIDs(t, svc, 0)
	clock.advance(time.Second)
	listTitles(svc, 1, titles)
	if sets, releases := heldReleases(svc); releases > heldReleaseLimit() || sets > maxReleaseSetTitles {
		t.Fatalf("%d sets with %d releases stay in memory, limits %d and %d", sets, releases, maxReleaseSetTitles, heldReleaseLimit())
	}
	if grown := liveHeap() - before; grown > int64(heldReleaseLimit())*heldReleaseBytes*3/2 {
		t.Fatalf("listing %d titles added %d MiB to the live heap", titles, grown>>20)
	}
	svc.relSets.mu.Lock()
	held := svc.relSets.sets[core.MovieKey(1)] != nil
	svc.relSets.mu.Unlock()
	if held {
		t.Fatal("the least recently listed title was kept")
	}
	if again := memberIDs(t, svc, 0); len(again) != each || !slices.Equal(first, again) {
		t.Fatalf("the title came back with other releases: %v, want %v", again, first)
	}

	// Nothing uses the server: memory goes back.
	clock.advance(releaseSetIdle)
	svc.dropIdleReleaseSets()
	if sets, releases := heldReleases(svc); sets != 0 || releases != 0 {
		t.Fatalf("%d sets with %d releases stay on an idle server", sets, releases)
	}
	if again := memberIDs(t, svc, 0); !slices.Equal(first, again) {
		t.Fatalf("the title came back with other releases after idling: %v", again)
	}
	if n := indexer.searches.Load(); n != 0 {
		t.Fatalf("listing and evicting caused %d indexer searches", n)
	}
}

// A searched release carries what the database does not store, such as a
// plugin's reference. The open version menu needs it to play the row, so it
// outlives titles that were only listed.
func TestSearchedReleaseSetOutlivesListedOnes(t *testing.T) {
	svc, _, clock := storeReleaseSets(t, 1200, 200)
	picked := core.MovieKey(9001)
	svc.unionReleaseSet(picked, []core.Release{{ID: "plugin:1", Name: "Some.Movie.2024.1080p.WEB-DL.H.264-A", NZBRef: "ref"}})
	if err := svc.flushBookkeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	ref := func() string {
		members, _, _ := svc.releaseSetFor(t.Context(), picked)
		if len(members) != 1 || members[0].full == nil {
			return ""
		}
		return members[0].full.NZBRef
	}
	clock.advance(time.Second)
	listTitles(svc, 0, 1200)
	if ref() != "ref" {
		t.Fatal("listing other titles dropped the searched release")
	}
	clock.advance(releaseSetIdle)
	svc.dropIdleReleaseSets()
	if ref() != "ref" {
		t.Fatal("the searched release went before its answer expired")
	}
	clock.advance(svc.searchTTL())
	svc.dropIdleReleaseSets()
	if sets, _ := heldReleases(svc); sets != 0 {
		t.Fatalf("%d sets stay after the answer expired", sets)
	}
}

// Search answers hold complete release lists. They are bounded by those, the
// oldest answer goes first, and the title just searched keeps its own.
func TestSearchAnswersStayBoundedByReleases(t *testing.T) {
	previous := debug.SetMemoryLimit(1 << 30)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	clock := &setClock{}
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Now: clock.now})
	t.Cleanup(func() { _ = svc.Close() })
	request := func(title int) core.SearchRequest { return core.SearchRequest{Title: "Some Movie", Year: title} }
	const titles, each = 300, 500
	for title := range titles {
		releases := make([]core.Release, each)
		for n := range releases {
			releases[n] = core.Release{ID: fmt.Sprintf("indexer:%d-%d", title, n)}
		}
		clock.advance(time.Second)
		svc.storeSearchCache(request(title), releases)
		if got, ok := svc.peekSearchCache(searchCacheKey(request(title))); !ok || len(got) != each {
			t.Fatalf("title %d lost the answer it just got", title)
		}
	}
	held := 0
	svc.mu.RLock()
	for _, e := range svc.searchCache {
		held += len(e.results)
	}
	svc.mu.RUnlock()
	if held > heldReleaseLimit() {
		t.Fatalf("search answers hold %d releases, limit %d", held, heldReleaseLimit())
	}
	if _, ok := svc.peekSearchCache(searchCacheKey(request(0))); ok {
		t.Fatal("the oldest answer was kept")
	}
	if _, ok := svc.peekSearchCache(searchCacheKey(request(titles - 2))); !ok {
		t.Fatal("a recent answer was dropped")
	}
}

// A version menu ranks a title's releases into a pool of its own for every
// device and profile. The pools are bounded by the releases they repeat, and a
// title read again after its pool went shows the same order.
func TestRankedPoolsStayBounded(t *testing.T) {
	previous := debug.SetMemoryLimit(1 << 30)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	const titles, each = 60, 300
	svc, indexer, clock := storeReleaseSets(t, titles, each)
	read := func(title int) []string {
		t.Helper()
		req := core.ResolveRequest{Title: &core.Title{Key: core.MovieKey(int64(title + 1)), Type: core.TypeMovie, Title: "Some Movie", Year: 2024, Runtime: 2 * time.Hour},
			Client: core.ClientCaps{Protocol: "plex", ClientID: "device"}, User: &core.User{ID: 1}}
		profile := decideProfile(svc.qualityCfg(), req.Client, req.User, titleTarget(req.Title, svc.membershipFor(t.Context(), req.Title))).profile
		var order []string
		for _, c := range svc.positionalMenuPool(t.Context(), req, profile, nil, nil, false).ordered() {
			order = append(order, c.rel.ID)
		}
		return order
	}
	first := read(0)
	if len(first) == 0 {
		t.Fatal("the menu ranks no release")
	}
	for title := 1; title < titles; title++ {
		read(title)
	}
	held := func() (pools int, cost int64) {
		svc.descriptorPools.mu.Lock()
		defer svc.descriptorPools.mu.Unlock()
		if svc.descriptorPools.pools == nil {
			return 0, 0
		}
		return svc.descriptorPools.pools.Len(), svc.descriptorPools.pools.Cost()
	}
	if pools, cost := held(); pools == 0 || pools == titles || cost > int64(heldReleaseLimit()/2) {
		t.Fatalf("%d of %d pools stay with %d releases, limit %d", pools, titles, cost, heldReleaseLimit()/2)
	}
	if again := read(0); !slices.Equal(first, again) {
		t.Fatalf("the menu changed its order: %v, want %v", again, first)
	}
	clock.advance(releaseSetIdle)
	svc.dropIdleReleaseSets()
	if pools, _ := held(); pools != 0 {
		t.Fatalf("%d pools stay on an idle server", pools)
	}
	if again := read(0); !slices.Equal(first, again) {
		t.Fatal("the menu changed its order after idling")
	}
	if n := indexer.searches.Load(); n != 0 {
		t.Fatalf("reading menus caused %d indexer searches", n)
	}
}
