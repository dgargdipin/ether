package plex

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	watchstate "github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryIdentityProjectionAndDelete(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	state := watchstate.New(db, watchstate.Options{Now: func() time.Time { return fixedNow }})
	f.srv.setState(state)
	ctx := watchstate.WithHistoryTitle(watchstate.WithOrigin(context.Background(), watchstate.Origin{DeviceID: 9}), &fightClub)
	if err := state.Scrobble(ctx, ownerUser.ID, fightClub.Key); err != nil {
		t.Fatal(err)
	}
	rows, err := state.History(ctx, ownerUser.ID, time.Time{}, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	path := "/status/sessions/history/" + strconv.FormatInt(rows[0].ID, 10)
	for _, test := range []struct {
		path     string
		status   int
		contains bool
	}{
		{"/status/sessions/history/all", 200, false},
		{"/status/sessions/history/all?type=1", 200, true},
		{"/status/sessions/history/all?type=1&deviceID=9", 200, true},
		{"/status/sessions/history/all?type=1&deviceID=8", 200, false},
		{"/status/sessions/history/all?type=1&sort=invalid", 400, false},
		{"/status/sessions/history/all?offset=2147483648", 400, false},
		{path, 200, true},
	} {
		r := f.get(t, test.path, "Accept", "application/json")
		if r.Code != test.status || strings.Contains(r.Body.String(), fightClub.Title) != test.contains {
			t.Fatalf("%s: %d %s", test.path, r.Code, r.Body.String())
		}
	}
	single := f.get(t, path, "Accept", "application/json")
	for _, field := range []string{`"key":`, `"ratingKey":`, `"thumb":`} {
		if strings.Contains(single.Body.String(), field) {
			t.Fatalf("single links: %s", single.Body.String())
		}
	}
	if rec := f.request(t, http.MethodDelete, path, map[string]string{"X-Plex-Token": friendToken}); rec.Code != 404 {
		t.Fatalf("cross-user deletion %d", rec.Code)
	}
	delete(f.catalog.titles, fightClub.Key)
	rec := f.get(t, "/status/sessions/history/all?type=1", "Accept", "application/json")
	if !strings.Contains(rec.Body.String(), fightClub.Title) || strings.Contains(rec.Body.String(), `"ratingKey":`) {
		t.Fatalf("deleted item projection %s", rec.Body.String())
	}
	if rec := f.request(t, http.MethodDelete, path, nil); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, path); rec.Code != 404 {
		t.Fatalf("deleted read: %d", rec.Code)
	}
	_ = core.TypeMovie
}

func TestHistoryTopRoutesAndLifetime(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	state := watchstate.New(db, watchstate.Options{Now: func() time.Time { return fixedNow }})
	f.srv.setState(state)
	ctx := watchstate.WithHistoryTitle(context.Background(), &fightClub)
	if err := state.Scrobble(ctx, ownerUser.ID, fightClub.Key); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path    string
		code    int
		present bool
	}{
		{"/library/all/top", 400, false}, {"/library/all/top?type=abc", 400, false}, {"/library/all/top?type=8", 200, false},
		{"/library/all/top?type=1", 200, true}, {"/library/all/top?type=1&librarySectionID=2", 200, false}, {"/library/all/top?type=1&accountID=99999", 200, false},
		{"/library/metadata/" + fightClub.Key.String() + "/users/top", 200, true},
		{"/library/metadata/" + bbS1.Key.String() + "/users/top", 500, false},
		{"/history?accountID=abc", 200, false},
	} {
		rec := f.get(t, tc.path, "Accept", "application/json")
		if rec.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if tc.present && !strings.Contains(rec.Body.String(), `"globalViewCount":1`) {
			t.Fatalf("%s missing count: %s", tc.path, rec.Body.String())
		}
		if tc.path == "/library/all/top?type=1" && !strings.Contains(rec.Body.String(), `"User":[{"id":1}]`) {
			t.Fatalf("missing users array: %s", rec.Body.String())
		}
	}
	rows, _ := state.History(ctx, ownerUser.ID, time.Time{}, 10)
	if err := state.DeleteHistory(ctx, ownerUser.ID, rows[0].ID); err != nil {
		t.Fatal(err)
	}
	rec := f.get(t, "/library/all/top?type=1", "Accept", "application/json")
	if strings.Contains(rec.Body.String(), fightClub.Title) {
		t.Fatalf("deleted top persisted: %s", rec.Body.String())
	}
	rec = f.get(t, "/library/metadata/"+fightClub.Key.String()+"/users/top", "Accept", "application/json")
	if !strings.Contains(rec.Body.String(), `"globalViewCount":1`) {
		t.Fatalf("lifetime lost: %s", rec.Body.String())
	}
}

type historyTopLocalMovies struct {
	frontend.Experience
	reads [][]core.RatingKey
}

func (e *historyTopLocalMovies) ReadLocalMovieTitles(_ context.Context, _ *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	e.reads = append(e.reads, slices.Clone(keys))
	return nil, nil
}

type rankedHistoryCatalog struct {
	*fakeCatalog
	reads [][]frontend.RatingKey
}

func (c *rankedHistoryCatalog) RankedHistoryTitles(_ context.Context, keys []frontend.RatingKey) []frontend.Title {
	c.reads = append(c.reads, slices.Clone(keys))
	var titles []frontend.Title
	for _, key := range keys {
		if title, ok := c.titles[key]; ok {
			titles = append(titles, title)
		}
	}
	return titles
}

func TestHistoryTopBatchesLocalAdmissionInRankOrder(t *testing.T) {
	f := newFixture(func(d *testServerDeps) { setDepsPolicy(d, keywordPolicy{blocked: "blocked"}) })
	defer f.srv.Close()
	cat := &rankedHistoryCatalog{fakeCatalog: f.catalog}
	f.srv.setCatalog(cat)
	db := store.OpenTest(t)
	state := watchstate.New(db, watchstate.Options{Now: func() time.Time { return fixedNow }})
	f.srv.setState(state)
	exp := &historyTopLocalMovies{Experience: f.srv.exp()}
	f.srv.bindHost(frontend.Host{Experience: exp})

	hidden := core.Title{Key: core.MovieKey(901), Type: core.TypeMovie, Title: "Hidden", Keywords: []string{"blocked"}}
	f.catalog.titles[hidden.Key] = hidden
	for _, key := range []core.RatingKey{fightClub.Key, hidden.Key, alien.Key, hidden.Key} {
		if err := state.Scrobble(t.Context(), friendUser.ID, key); err != nil {
			t.Fatal(err)
		}
	}

	path := "/library/all/top?type=1&librarySectionID=1&viewedAt=" + strconv.FormatInt(fixedNow.Unix(), 10)
	rec := f.get(t, path, "X-Plex-Token", friendToken, "Accept", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("top returned %d: %s", rec.Code, rec.Body)
	}
	items, _ := decodeJSON(t, rec)["Metadata"].([]any)
	wantVisible := []core.RatingKey{alien.Key, fightClub.Key}
	if len(items) != len(wantVisible) {
		t.Fatalf("top returned %d titles: %s", len(items), rec.Body)
	}
	for i, key := range wantVisible {
		item := items[i].(map[string]any)
		if item["ratingKey"] != key.String() || item["globalViewCount"] != float64(1) {
			t.Fatalf("top row %d = %v, want key %s with one view", i, item, key)
		}
	}
	wantChecked := []core.RatingKey{hidden.Key, alien.Key, fightClub.Key}
	if len(cat.reads) != 1 || !slices.Equal(cat.reads[0], wantChecked) {
		t.Fatalf("catalogue reads = %v, want one ranked batch %v", cat.reads, wantChecked)
	}
	if len(exp.reads) != 1 || !slices.Equal(exp.reads[0], wantChecked) {
		t.Fatalf("local admission reads = %v, want one ranked batch %v", exp.reads, wantChecked)
	}
}
