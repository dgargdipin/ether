package resolver

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Bad marks, verifications, availability and reputation written on one node
// are seen by the other node's caches.
func TestResolverCachesFollowOtherNode(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	a := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	b := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer a.Close()
	defer b.Close()
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))

	// B verified a release and cached availability; then A marks it bad
	// and flips availability.
	b.mu.Lock()
	b.verified["rel-1"] = verificationEntry{scope: b.rememberVerificationScopeLocked("rel-1", 0), at: time.Now()}
	b.mu.Unlock()
	b.setAvailability(ctx, 42, true, time.Hour)
	if err := a.MarkBad(ctx, "rel-1", "missing articles"); err != nil {
		t.Fatal(err)
	}
	a.setAvailability(ctx, 42, false, time.Hour)
	a.recordReputation(ctx, "idx", true)
	a.recordReputation(ctx, "idx", true)
	a.recordReputation(ctx, "idx", false)

	waitUntil(t, "B sees bad mark", func() bool { return b.isBad("rel-1") })
	b.mu.RLock()
	_, stillVerified := b.verified["rel-1"]
	b.mu.RUnlock()
	if stillVerified {
		t.Fatal("B kept the bad release's health verification")
	}
	waitUntil(t, "B re-reads availability", func() bool {
		e, ok := b.getAvailability(ctx, 42)
		return ok && !e.available
	})
	waitUntil(t, "B reloads reputation", func() bool {
		b.mu.RLock()
		defer b.mu.RUnlock()
		r := b.reps["idx"]
		return r.successes == 2 && r.failures == 1
	})
	// A bus resync drops everything and reloads what is persisted.
	hub.Resync("b")
	waitUntil(t, "resync reload", func() bool { return b.isBad("rel-1") })
}

func TestFreshDiscoveryRevokesOtherNodesUnavailableAnswer(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	idx := &fakeIndexer{}
	a := New(idx, fakeHealth{}, db, testCfg(), Options{})
	b := New(idx, fakeHealth{}, db, testCfg(), Options{})
	defer a.Close()
	defer b.Close()
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))
	req := core.ResolveRequest{Title: matrixTitle(), Client: plainCaps()}
	if _, err := a.Resolve(ctx, req); err == nil {
		t.Fatal("empty initial search unexpectedly resolved")
	}
	waitUntil(t, "B caches the negative verdict", func() bool {
		known, available := b.Available(ctx, req.Title.Key)
		return known && !available
	})
	idx.mu.Lock()
	idx.releases = movieReleases()
	idx.mu.Unlock()
	search, err := a.SearchReleases(ctx, req.Title, SearchOptions{Fresh: true})
	if err != nil || search.Winner == "" {
		t.Fatalf("fresh discovery: %+v %v", search, err)
	}
	waitUntil(t, "B revokes the stale failure", func() bool {
		known, _ := b.Available(ctx, req.Title.Key)
		return !known
	})
	if res, err := b.Resolve(ctx, req); err != nil || res == nil {
		t.Fatalf("peer playback retry: %+v %v", res, err)
	}
}

// An owner block and unblock made on one node reach the other node's
// in-memory blocklist, keeping the owner flag.
func TestOwnerBlockAndUnblockFollowOtherNode(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	a := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	b := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer a.Close()
	defer b.Close()
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))

	if _, err := a.Block(ctx, BlockRequest{ReleaseID: "rel-9"}, "owner says no"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "B sees the owner block", func() bool {
		b.mu.RLock()
		defer b.mu.RUnlock()
		m, ok := b.bad["rel-9"]
		return ok && m.manual
	})
	if _, err := a.Unblock(ctx, "rel-9"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "B drops the unblocked release", func() bool { return !b.isBad("rel-9") })
}

// Owner pins made, updated and removed on one node reach the other node's
// in-memory pins.
func TestPinsFollowOtherNode(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	a := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	b := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer a.Close()
	defer b.Close()
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))
	key := matrixTitle().Key
	rel := core.Release{ID: "rel-pin", Name: "The.Signal.1999.1080p.BluRay.x264-GRP", Indexer: "idx"}

	if _, err := a.Pin(ctx, key, "The Signal (1999)", rel, "keep"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "B sees the pin", func() bool { p, ok := b.PinFor(key); return ok && p.Release.ID == "rel-pin" && p.Note == "keep" })
	a.notePin(ctx, key, "rel-pin", PinUnhealthy, "health: missing")
	waitUntil(t, "B sees the pin status", func() bool { p, _ := b.PinFor(key); return p.LastStatus == PinUnhealthy })
	if _, err := a.Unpin(ctx, key); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "B drops the pin", func() bool { _, ok := b.PinFor(key); return !ok })

	// A resync reloads the stored pins, dropping ones removed meanwhile.
	if _, err := a.Pin(ctx, key, "", rel, ""); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "B sees the new pin", func() bool { _, ok := b.PinFor(key); return ok })
	b.SetBus(nil) // misses the unpin
	if _, err := a.Unpin(ctx, key); err != nil {
		t.Fatal(err)
	}
	b.SetBus(hub.Node("b"))
	hub.Resync("b")
	waitUntil(t, "resync drops the stale pin", func() bool { _, ok := b.PinFor(key); return !ok })
}

// The release index beside the owner pins follows every pin change: two
// titles sharing a release, a repin, an unpin, a restart and a peer's
// change, single or by resync.
func TestPinReleaseIndexFollowsPinChanges(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	a := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	b := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer a.Close()
	defer b.Close()
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))
	shared := core.Release{ID: "rel-shared", Name: "The.Signal.1999.1080p.BluRay.x264-GRP", Indexer: "idx"}
	other := core.Release{ID: "rel-other", Name: "The.Signal.1999.2160p.WEB-DL.x265-GRP", Indexer: "idx"}
	k1, k2 := core.MovieKey(11), core.MovieKey(12)
	// indexed returns the titles indexed for each release, after checking
	// the index holds exactly the pins.
	indexed := func(s *Service) map[string][]core.RatingKey {
		s.con.mu.Lock()
		defer s.con.mu.Unlock()
		out := map[string][]core.RatingKey{}
		n := 0
		for id, keys := range s.con.pinsByRelease {
			for _, k := range keys {
				if p, ok := s.con.pins[k]; !ok || p.Release.ID != id || slices.Contains(out[id], k) {
					t.Fatalf("index lists %s for %s, pin %+v", k, id, p)
				}
				out[id] = append(out[id], k)
				n++
			}
			slices.Sort(out[id])
		}
		if n != len(s.con.pins) {
			t.Fatalf("index holds %d titles for %d pins", n, len(s.con.pins))
		}
		return out
	}
	is := func(s *Service, want map[string][]core.RatingKey) bool { return reflect.DeepEqual(indexed(s), want) }
	found := func(s *Service, id string, keys ...core.RatingKey) bool {
		rel, key, ok := s.LookupReleaseMeta(id)
		if len(keys) == 0 {
			return !ok
		}
		return ok && rel.ID == id && slices.Contains(keys, key)
	}
	pin := func(key core.RatingKey, rel core.Release) {
		t.Helper()
		if _, err := a.Pin(ctx, key, "", rel, ""); err != nil {
			t.Fatal(err)
		}
	}

	pin(k1, shared)
	pin(k2, shared)
	want := map[string][]core.RatingKey{shared.ID: {k1, k2}}
	if !is(a, want) || !found(a, shared.ID, k1, k2) {
		t.Fatalf("two pins of one release: %v", indexed(a))
	}
	waitUntil(t, "B indexes both pins", func() bool { return is(b, want) && found(b, shared.ID, k1, k2) })

	pin(k1, other) // repin
	want = map[string][]core.RatingKey{shared.ID: {k2}, other.ID: {k1}}
	if !is(a, want) || !found(a, shared.ID, k2) || !found(a, other.ID, k1) {
		t.Fatalf("repin: %v", indexed(a))
	}
	waitUntil(t, "B follows the repin", func() bool { return is(b, want) && found(b, shared.ID, k2) })

	if _, err := a.Unpin(ctx, k2); err != nil {
		t.Fatal(err)
	}
	want = map[string][]core.RatingKey{other.ID: {k1}}
	if !is(a, want) || !found(a, shared.ID) || !found(a, other.ID, k1) {
		t.Fatalf("unpin: %v", indexed(a))
	}
	waitUntil(t, "B drops the unpinned title", func() bool { return is(b, want) && found(b, shared.ID) })

	restarted := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer restarted.Close()
	if !is(restarted, want) || !found(restarted, other.ID, k1) || !found(restarted, shared.ID) {
		t.Fatalf("restart: %v", indexed(restarted))
	}

	b.SetBus(nil) // misses the next changes
	pin(k2, shared)
	pin(k1, shared)
	b.SetBus(hub.Node("b"))
	hub.Resync("b")
	want = map[string][]core.RatingKey{shared.ID: {k1, k2}}
	waitUntil(t, "resync rebuilds the index", func() bool { return is(b, want) && found(b, other.ID) && found(b, shared.ID, k1, k2) })
}

// A lookup that misses the recent results reads the pin index, so its cost
// does not grow with the number of unrelated pins.
func BenchmarkLookupReleaseMetaWithUnrelatedPins(b *testing.B) {
	for _, n := range []int{10, 10_000, 100_000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := New(&fakeIndexer{}, nil, nil, testCfg(), Options{})
			defer s.Close()
			s.con.mu.Lock()
			for i := range n {
				s.con.setPinLocked(Pin{TitleKey: core.MovieKey(int64(1000 + i)), Release: core.Release{ID: "unrelated-" + strconv.Itoa(i)}})
			}
			s.con.setPinLocked(Pin{TitleKey: core.MovieKey(1), Release: core.Release{ID: "wanted"}})
			s.con.mu.Unlock()
			for b.Loop() {
				if _, key, ok := s.LookupReleaseMeta("wanted"); !ok || key != core.MovieKey(1) {
					b.Fatal("pinned release not found")
				}
			}
		})
	}
}
