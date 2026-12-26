package resolver

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionEpisodeIdentityPageUsesBoundedReleaseSetAndIdentityReads(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testCfg()
	cfg.Resolver.OneVersionPerResolution = false
	s := New(nil, nil, db, cfg, Options{EpisodeIdentity: c.EpisodeIdentity})
	defer s.Close()

	var titles []core.Title
	for i := range 24 {
		id := int64(4000 + i)
		show := core.ShowKey(id)
		name := fmt.Sprintf("Series %d", i)
		title := core.Title{Key: core.EpisodeKey(id, 1, 1), ShowKey: show, Type: core.TypeEpisode,
			Season: 1, Episode: 1, ShowTitle: name, Title: "Pilot"}
		for _, row := range []core.Title{
			{Key: show, Type: core.TypeShow, Title: name, Genres: []string{"Drama"}},
			title,
		} {
			if err := c.UpsertTitle(ctx, row, true); err != nil {
				t.Fatal(err)
			}
		}
		titles = append(titles, title)
		for _, n := range []int{3, 1, 2} {
			id := fmt.Sprintf("release-%d", n)
			insertIdentityPageRelease(t, s, title.Key, id, 1, n, core.Release{ID: id, Info: core.ReleaseInfo{Title: name}})
		}
	}

	readCtx, stats := store.WithQueryStats(ctx)
	page := s.WithVersionEpisodeIdentityPage(readCtx, nil, titles, true, func(*core.Title) bool { return true }, c)
	for i := range titles {
		title := &titles[i]
		wantSet := s.loadReleaseSet(ctx, title.Key)
		if wantSet == nil {
			t.Fatal("scalar release set read failed")
		}
		members, _, ok := s.releaseSetFor(page, title.Key)
		if !ok || !reflect.DeepEqual(members, wantSet.members) {
			t.Fatalf("%s release set = %+v, want %+v", title.Key, members, wantSet.members)
		}
		rels := make([]core.Release, len(members))
		for j, m := range members {
			rels[j] = m.rel
		}
		req := s.titleSearchRequest(title)
		got, want := s.localEpisodeIdentity(page, title, req, rels), s.localEpisodeIdentity(ctx, title, req, rels)
		if !reflect.DeepEqual(got, want) || !slices.Equal(got.Genres, []string{"Drama"}) {
			t.Fatalf("%s page identity = %+v, want %+v", title.Key, got, want)
		}
	}
	if got := stats.Queries(); got != 7 {
		t.Fatalf("24 cards used %d statements, want one release-set read plus six identity reads", got)
	}
}

func TestReleaseSetPagePreservesCapAndRejectsInvalidatedSnapshots(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(nil, nil, db, testCfg(), Options{})
	defer s.Close()
	capped, changed, other := core.EpisodeKey(4100, 1, 1), core.EpisodeKey(4101, 1, 1), core.EpisodeKey(4102, 1, 1)
	// Malformed descriptors still consume their SQL slots. A valid row
	// after those slots cannot appear in a page that a single read omits.
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE slots(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM slots WHERE n<?)
		INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json)
		SELECT ?, 'malformed-'||n, 1, n, '{' FROM slots`, maxReleaseSetMembers, capped); err != nil {
		t.Fatal(err)
	}
	insertIdentityPageRelease(t, s, capped, "outside-cap", 1, maxReleaseSetMembers+1, core.Release{ID: "outside-cap"})
	insertIdentityPageRelease(t, s, changed, "old", 1, 1, core.Release{ID: "old"})
	insertIdentityPageRelease(t, s, other, "stable", 1, 1, core.Release{ID: "stable"})

	readCtx, stats := store.WithQueryStats(ctx)
	page := s.withReleaseSetPage(readCtx, []core.RatingKey{capped, changed, other, other})
	cold := s.loadReleaseSet(ctx, capped)
	got, _, ok := s.releaseSetFor(page, capped)
	if cold == nil || ok || len(got) != 0 || !reflect.DeepEqual(got, cold.members) {
		t.Fatalf("capped set read crossed its pre-decode limit: %+v", got)
	}
	if got := stats.Queries(); got != 1 {
		t.Fatalf("three distinct keys used %d statements, want one", got)
	}

	// Publish after the page read. The later row must beat the request's
	// old stored snapshot, even while other cards still carry that snapshot.
	if key := s.addToReleaseSet(changed, []core.Release{{ID: "published"}}, s.loadReleaseSet(ctx, changed)); key != changed {
		t.Fatalf("could not publish release set for %s", changed)
	}
	members, _, ok := s.releaseSetFor(page, changed)
	if !ok || len(members) != 2 || members[1].rel.ID != "published" {
		t.Fatalf("page hid the concurrent publication: %+v", members)
	}

	page = s.withReleaseSetPage(readCtx, []core.RatingKey{other})
	if _, err := db.ExecContext(ctx, `DELETE FROM resolver_release_set WHERE rating_key=?`, other); err != nil {
		t.Fatal(err)
	}
	insertIdentityPageRelease(t, s, other, "new", 1, 1, core.Release{ID: "new"})
	s.applyRemote(ctx, nil, true)
	members, _, ok = s.releaseSetFor(page, other)
	if !ok || len(members) != 1 || members[0].rel.ID != "new" {
		t.Fatalf("cluster invalidation replayed a stale page set: %+v", members)
	}
}

func insertIdentityPageRelease(t *testing.T, s *Service, key core.RatingKey, member string, batch, seq int, release core.Release) {
	t.Helper()
	raw, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json) VALUES(?,?,?,?,?)`,
		key, member, batch, seq, string(raw)); err != nil {
		t.Fatal(err)
	}
}
