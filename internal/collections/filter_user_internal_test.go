package collections

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A member missing from the index has no known content rating; a viewer
// with a rating limit must not see it (unknown ratings exceed every limit).
func TestFilterForUserHidesUnknownMembersFromRestrictedViewers(t *testing.T) {
	s := &Service{log: slog.Default(), now: time.Now}
	known, unknown := core.MovieKey(1), core.MovieKey(2)
	snap := &snapshot{entries: map[core.RatingKey]*entry{known: {key: known, crating: "PG"}}}
	keys := []core.RatingKey{known, unknown}
	kid := &core.User{ID: 2, MaxContentRating: "PG-13"}
	if got := s.filterForUser(context.Background(), keys, personalRules{}, kid, snap); len(got) != 1 || got[0] != known {
		t.Fatalf("restricted viewer sees %v, want only %v", got, known)
	}
	if got := s.filterForUser(context.Background(), keys, personalRules{}, &core.User{ID: 3}, snap); len(got) != 2 {
		t.Fatalf("unrestricted viewer sees %v", got)
	}
}

func TestPluginCollectionArtworkRequiresExactGrant(t *testing.T) {
	first, second := core.PluginKey(1), core.PluginKey(2)
	kind := core.PluginMediaType("community.books", "book")
	s := &Service{
		now: time.Now,
		librarySections: func(context.Context) map[int]core.MediaType {
			return map[int]core.MediaType{19: kind, 20: kind}
		},
		pluginMemberAccess: func(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			if len(keys) != 2 {
				t.Fatalf("expected a batched grant check, got %v", keys)
			}
			return map[core.RatingKey]bool{first: true}, nil
		},
	}
	snap := &snapshot{entries: map[core.RatingKey]*entry{
		first:  {key: first, libraryID: 19, contentKind: kind},
		second: {key: second, libraryID: 19, contentKind: kind},
	}}
	viewer := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{20}}
	got := s.filterForUser(t.Context(), []core.RatingKey{first, second}, personalRules{}, viewer, snap)
	if len(got) != 1 || got[0] != first {
		t.Fatalf("poster candidates = %v, want %v", got, first)
	}
}

func TestCollectionPersonRuleWithIDRejectsNamesake(t *testing.T) {
	item := entry{cast: []int64{101}, castNamesLC: []string{"same name"}}
	if item.hasPerson(ref{ID: 102, Name: "Same Name", Role: "cast"}) || !item.hasPerson(ref{ID: 101, Name: "Same Name", Role: "cast"}) {
		t.Fatal("TMDB person ID must determine a match")
	}
}

func TestLegacyBooksSectionKeepsItsKind(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	books := core.PluginMediaType("community.books", "book")
	music := core.PluginMediaType("community.music", "album")
	sections := map[int]core.MediaType{30: books, 2067753: music}
	service := func() *Service {
		return &Service{db: db, librarySections: func(context.Context) map[int]core.MediaType { return sections }}
	}
	key := core.RatingKey(6723677530000042)
	for range 2 {
		if base, kind := service().collectionSection(ctx, key); base != core.SmartKey(42) || kind != books {
			t.Fatalf("legacy Books key resolved as %v, %v (Books slot %d)", base, kind, core.LegacyPluginSectionSlot(books))
		}
	}
	// The retained kind IDs describe deleted kinds as well as current ones.
	delete(sections, 30)
	if _, kind := service().collectionSection(ctx, key); kind != "unavailable" {
		t.Fatalf("removed library still resolved: %v", kind)
	}

}

func TestLegacyPluginSectionRejectsCollisionAfterRemoval(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first := core.PluginMediaType("community.books", "k1211")
	second := core.PluginMediaType("community.books", "k1599")
	slot := core.LegacyPluginSectionSlot(first)
	if slot != core.LegacyPluginSectionSlot(second) {
		t.Fatal("fixture must collide")
	}
	sections := map[int]core.MediaType{31: second, 30: first}
	history := map[int]core.MediaType{30: first, 31: second}
	c := legacyCollisionCatalog{history: history}
	s := &Service{db: db, plugins: c, librarySections: func(context.Context) map[int]core.MediaType { return sections }}
	for _, test := range []struct {
		name string
		slot int64
	}{
		{"occupied", slot}, {"displaced", (slot + 1) % core.LegacyPluginSectionSlots},
	} {
		key := core.SmartKey(703_000_000_000_000 + test.slot*10_000_000 + 42)
		if base, kind := s.collectionSection(ctx, key); base != core.SmartKey(42) || kind != "unavailable" {
			t.Fatalf("%s key resolved as %v, %q", test.name, base, kind)
		}
	}
	delete(sections, 30)
	key := core.SmartKey(703_000_000_000_000 + slot*10_000_000 + 42)
	if _, kind := s.collectionSection(ctx, key); kind != "unavailable" {
		t.Fatalf("removed owner rebound to %q", kind)
	}
}

type legacyCollisionCatalog struct {
	PluginCatalog
	history map[int]core.MediaType
}

func (c legacyCollisionCatalog) LegacyKindSections(context.Context) (map[int]core.MediaType, error) {
	return c.history, nil
}
