package plex

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/episodeorder"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type orderedSource struct{}

func (orderedSource) EpisodeGroups(context.Context, int64) ([]tmdb.EpisodeGroupSummary, error) {
	return []tmdb.EpisodeGroupSummary{{ID: "dvd", Type: 3}}, nil
}
func (orderedSource) EpisodeGroup(context.Context, string) (*tmdb.EpisodeGroup, error) {
	return &tmdb.EpisodeGroup{Groups: []tmdb.EpisodeSubgroup{{Name: "Disc 1", Order: 0, Episodes: []tmdb.OrderedEpisode{{Episode: tmdb.Episode{SeasonNumber: 1, EpisodeNumber: 2}, Order: 0}, {Episode: tmdb.Episode{SeasonNumber: 1, EpisodeNumber: 1}, Order: 1}}}}}, nil
}
func newEpisodeOrderCatalogue(t *testing.T, extra ...core.Title) (*sql.DB, *catalog.Catalog) {
	t.Helper()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	show, season := breakingBad, bbS1
	show.Released, season.Released = bbE1.Released, bbE1.Released
	for _, title := range append([]core.Title{show, season, bbE1, bbE2}, extra...) {
		if err := cat.UpsertDetailedTitle(t.Context(), title); err != nil {
			t.Fatal(err)
		}
	}
	return db, cat
}

func TestAlternateOrderPlexTreeAndCanonicalPlayback(t *testing.T) {
	db, cat := newEpisodeOrderCatalogue(t)
	s := episodeorder.New(db, orderedSource{}, cat)
	f := newFixture(func(d *testServerDeps) { d.DB, d.Catalog, d.EpisodeOrder = db, cat, s })
	defer f.srv.Close()
	if e := s.Save(context.Background(), 0, breakingBad.Key, episodeorder.Preference{GroupID: "dvd", Specials: "last"}); e != nil {
		t.Fatal(e)
	}
	virtual := core.SeasonKey(breakingBad.Key.TMDB(), 9000)
	rec := f.get(t, "/library/metadata/"+breakingBad.Key.String()+"/children?excludeAllLeaves=1")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), virtual.String()) || strings.Contains(rec.Body.String(), `ratingKey="`+bbS1.Key.String()+`"`) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rec = f.get(t, "/library/metadata/"+virtual.String()+"/children")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `parentRatingKey="`+virtual.String()+`"`) {
		t.Fatal(rec.Code, body)
	}
	if strings.Index(body, `ratingKey="`+bbE2.Key.String()+`"`) > strings.Index(body, `ratingKey="`+bbE1.Key.String()+`"`) {
		t.Fatal("order not applied", body)
	}
	// The chosen episode keeps canonical s01e02 identity and part path.
	rec = f.get(t, "/library/metadata/"+bbE2.Key.String())
	if !strings.Contains(rec.Body.String(), `index="1"`) || !strings.Contains(rec.Body.String(), `ratingKey="`+bbE2.Key.String()+`"`) {
		t.Fatal(rec.Body.String())
	}
	pr := &Request{User: &ownerUser}
	keys, err := f.srv.continuousKeys(context.Background(), pr, "/library/metadata/"+bbE2.Key.String(), true)
	if err != nil || len(keys) != 2 || keys[0] != bbE2.Key || keys[1] != bbE1.Key {
		t.Fatal("continuous order", keys, err)
	}
	keys, err = f.srv.expandKey(context.Background(), pr, virtual)
	if err != nil || len(keys) != 2 || keys[0] != bbE2.Key {
		t.Fatal("virtual container expansion", keys, err)
	}
	rec = f.get(t, "/library/metadata/"+bbE2.Key.String()+"/parent")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `ratingKey="`+virtual.String()+`"`) {
		t.Fatal("parent", rec.Code, rec.Body.String())
	}
	canonical, _ := cat.Get(context.Background(), bbE2.Key)
	if canonical.Season != 1 || canonical.Episode != 2 {
		t.Fatal("canonical changed", canonical)
	}
	f.srv.testAuth().users["movie-only"] = core.User{ID: 88, AllowedLibraries: []core.LibraryID{1}}
	for _, path := range []string{"/library/metadata/" + virtual.String(), "/library/metadata/" + virtual.String() + "/children", "/library/metadata/" + breakingBad.Key.String() + "/allLeaves", "/library/metadata/" + bbE2.Key.String() + "/parent"} {
		rec = f.request(t, http.MethodGet, path, map[string]string{"X-Plex-Token": "movie-only"})
		if rec.Code != 404 {
			t.Fatalf("section leakage %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

// blockingCatalog stands in for a catalogue whose season loads go to TMDB:
// Children and Grandchildren of the blocked shows wait until released.
type blockingCatalog struct {
	*catalog.Catalog
	block   map[core.RatingKey]bool
	release chan struct{}
	loads   atomic.Int32
}

func (c *blockingCatalog) wait(k core.RatingKey) {
	if c.block[core.ShowKey(k.TMDB())] {
		c.loads.Add(1)
		<-c.release
	}
}
func (c *blockingCatalog) Children(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	c.wait(k)
	return c.Catalog.Children(ctx, k)
}
func (c *blockingCatalog) Grandchildren(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	c.wait(k)
	return c.Catalog.Grandchildren(ctx, k)
}

type twoDiscSource struct{}

func (twoDiscSource) EpisodeGroups(context.Context, int64) ([]tmdb.EpisodeGroupSummary, error) {
	return []tmdb.EpisodeGroupSummary{{ID: "dvd", Type: 3}}, nil
}
func (twoDiscSource) EpisodeGroup(context.Context, string) (*tmdb.EpisodeGroup, error) {
	disc := func(name string, order, episode int) tmdb.EpisodeSubgroup {
		return tmdb.EpisodeSubgroup{Name: name, Order: order, Episodes: []tmdb.OrderedEpisode{{Episode: tmdb.Episode{SeasonNumber: 1, EpisodeNumber: episode}}}}
	}
	return &tmdb.EpisodeGroup{Groups: []tmdb.EpisodeSubgroup{disc("Disc 1", 0, 2), disc("Disc 2", 1, 1)}}, nil
}

// recommendedRow serves a TV Recommended row of two shows and an episode
// with catalogue rows and saved orders in the same database.
func recommendedRow(t *testing.T, cat *blockingCatalog, db *sql.DB, token string, setup func(*episodeorder.Service)) []model.Metadata {
	t.Helper()
	s := episodeorder.New(db, twoDiscSource{}, cat)
	if setup != nil {
		setup(s)
	}
	f := newFixture(func(d *testServerDeps) { d.DB, d.Catalog, d.EpisodeOrder = db, cat, s })
	t.Cleanup(func() { f.srv.Close() })
	var items []core.Title
	for _, key := range []core.RatingKey{breakingBad.Key, unorderedShow.Key, bbE1.Key} {
		title, err := cat.Get(t.Context(), key)
		if err != nil {
			t.Fatalf("load Recommended fixture title %s: %v", key, err)
		}
		items = append(items, *title)
	}
	f.srv.setRecommender(&fakeRecommender{section: map[core.MediaType][]core.Hub{core.TypeShow: {{
		ID: "tv.recommended", Title: "Recommended", Type: core.TypeShow, Context: "hub.tv.recommended",
		Items: items,
	}}}})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- f.request(t, http.MethodGet, "/hubs/sections/2?count=20", map[string]string{"Accept": "application/json", "X-Plex-Token": token})
	}()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Recommended row blocked on per-tile season loads")
	}
	var body struct{ MediaContainer model.MediaContainer }
	if e := json.Unmarshal(rec.Body.Bytes(), &body); e != nil || rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	for _, h := range body.MediaContainer.Hub {
		if h.HubIdentifier == "tv.recommended" {
			return h.Metadata
		}
	}
	t.Fatalf("no Recommended row: %s", rec.Body.String())
	return nil
}

var unorderedShow = core.Title{
	Key: core.ShowKey(4242), Type: core.TypeShow, IDs: core.IDs{TMDB: 4242}, Title: "Harbour Lights",
	Released: time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC), LastAirDate: time.Date(2014, 1, 10, 0, 0, 0, 0, time.UTC),
	ChildCount: 3, LeafCount: 30,
}

func newRecommendedCatalogue(t *testing.T) (*sql.DB, *catalog.Catalog) {
	t.Helper()
	titles := []core.Title{unorderedShow}
	id := unorderedShow.IDs.TMDB
	episodesPerSeason := unorderedShow.LeafCount / unorderedShow.ChildCount
	for season := 1; season <= unorderedShow.ChildCount; season++ {
		released := unorderedShow.Released.AddDate(season-1, 0, 0)
		titles = append(titles, core.Title{
			Key: core.SeasonKey(id, season), Type: core.TypeSeason, ShowKey: unorderedShow.Key,
			Title: fmt.Sprintf("Season %d", season), Season: season, Released: released, ChildCount: episodesPerSeason,
		})
		for episode := 1; episode <= episodesPerSeason; episode++ {
			titles = append(titles, core.Title{
				Key: core.EpisodeKey(id, season, episode), Type: core.TypeEpisode, ShowKey: unorderedShow.Key,
				Title: fmt.Sprintf("Episode %d", episode), Season: season, Episode: episode,
				Released: released.AddDate(0, 0, episode-1),
			})
		}
	}
	return newEpisodeOrderCatalogue(t, titles...)
}

func tileOf(t *testing.T, row []model.Metadata, k core.RatingKey) model.Metadata {
	t.Helper()
	for _, m := range row {
		if m.RatingKey == k.String() {
			return m
		}
	}
	t.Fatalf("%s missing from row", k)
	return model.Metadata{}
}

func TestListRenderDoesNotLoadSeasonsOfUnorderedShows(t *testing.T) {
	db, catalog := newRecommendedCatalogue(t)
	cat := &blockingCatalog{Catalog: catalog, block: map[core.RatingKey]bool{breakingBad.Key: true, unorderedShow.Key: true}, release: make(chan struct{})}
	defer close(cat.release)
	row := recommendedRow(t, cat, db, ownerToken, nil)
	if n := cat.loads.Load(); n != 0 {
		t.Fatalf("list loaded seasons %d times", n)
	}
	for _, show := range []core.Title{breakingBad, unorderedShow} {
		if m := tileOf(t, row, show.Key); m.ChildCount == nil || *m.ChildCount != show.ChildCount {
			t.Fatalf("%s childCount = %v, want catalogue %d", show.Title, m.ChildCount, show.ChildCount)
		}
	}
	if m := tileOf(t, row, bbE1.Key); m.ParentRatingKey != bbS1.Key.String() || *m.Index != 1 {
		t.Fatalf("canonical episode tile: parent %s index %v", m.ParentRatingKey, *m.Index)
	}
}

func TestListRenderAppliesConfiguredEpisodeGroups(t *testing.T) {
	db, catalog := newRecommendedCatalogue(t)
	// Only the show without an order would block a direct season load.
	cat := &blockingCatalog{Catalog: catalog, block: map[core.RatingKey]bool{unorderedShow.Key: true}, release: make(chan struct{})}
	defer close(cat.release)
	save := func(s *episodeorder.Service) {
		ctx := context.Background()
		if e := s.Save(ctx, 0, breakingBad.Key, episodeorder.Preference{GroupID: "dvd", Specials: "last"}); e != nil {
			t.Fatal(e)
		}
		// The friend keeps the canonical order the owner's default replaces.
		if e := s.Save(ctx, friendUser.ID, breakingBad.Key, episodeorder.Preference{Specials: "last"}); e != nil {
			t.Fatal(e)
		}
	}
	row := recommendedRow(t, cat, db, ownerToken, save)
	grouped := tileOf(t, row, breakingBad.Key)
	if grouped.ChildCount == nil {
		t.Fatal("grouped show is missing childCount")
	}
	if *grouped.ChildCount != 2 {
		t.Fatalf("grouped show childCount = %d, want its 2 discs", *grouped.ChildCount)
	}
	if m := tileOf(t, row, unorderedShow.Key); m.ChildCount == nil || *m.ChildCount != 3 {
		t.Fatalf("unordered show childCount = %v", m.ChildCount)
	}
	disc2 := core.SeasonKey(breakingBad.Key.TMDB(), 9001)
	if m := tileOf(t, row, bbE1.Key); m.ParentRatingKey != disc2.String() || *m.ParentIndex != 2 || *m.Index != 1 || m.ParentTitle != "Disc 2" {
		t.Fatalf("grouped episode tile: parent %s %v index %v %q", m.ParentRatingKey, *m.ParentIndex, *m.Index, m.ParentTitle)
	}
	if n := cat.loads.Load(); n != 0 {
		t.Fatalf("unordered show loaded seasons %d times", n)
	}

	db, catalog = newRecommendedCatalogue(t)
	cat = &blockingCatalog{Catalog: catalog, block: map[core.RatingKey]bool{breakingBad.Key: true, unorderedShow.Key: true}, release: make(chan struct{})}
	defer close(cat.release)
	row = recommendedRow(t, cat, db, friendToken, save)
	if m := tileOf(t, row, breakingBad.Key); m.ChildCount == nil || *m.ChildCount != 1 {
		t.Fatalf("friend's canonical childCount = %v", m.ChildCount)
	}
	if m := tileOf(t, row, bbE1.Key); m.ParentRatingKey != bbS1.Key.String() {
		t.Fatalf("friend's episode moved to %s", m.ParentRatingKey)
	}
}
