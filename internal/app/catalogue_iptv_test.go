package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/store"
)

func seedLiveTVSource(t *testing.T, db *sql.DB, src livetv.Source) {
	t.Helper()
	raw, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO livetv_sources(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, src.ID, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func newIPTVLibraryTestApp(t *testing.T, catCfg config.Catalog) (*App, *librariesConsole) {
	t.Helper()
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, catCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	var a *App
	tv, err := livetv.New(livetv.Options{
		DB:         db,
		Now:        func() time.Time { return now },
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
		VODSourceChanged: func(providerID string, refreshIfStale bool) {
			if a != nil {
				a.onIPTVVODSourceChanged(providerID, refreshIfStale)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })
	a = &App{
		log:         slog.New(slog.DiscardHandler),
		cfg:         cfg,
		db:          db,
		catalog:     cat,
		collections: cols,
		libraries:   libs,
		livetv:      tv,
	}
	a.wireCatalogueSources()
	t.Cleanup(a.Close)
	return a, &librariesConsole{app: a}
}

func callLibraryAPI(t *testing.T, h http.Handler, method, path string, body any, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, rec.Code, wantStatus, rec.Body.String())
	}
	return rec
}

func TestIPTVLibrarySourceDiscoveryAndValidation(t *testing.T) {
	a, c := newIPTVLibraryTestApp(t, config.Catalog{})
	h := c.handler()

	seedLiveTVSource(t, a.db, livetv.Source{
		ID:   "xtream-vod",
		Name: "North Star IPTV",
		VOD:  true,
		Auth: &livetv.SourceAuth{Type: "xtream", Server: "http://provider.invalid", Username: "u", Password: "p"},
	})
	seedLiveTVSource(t, a.db, livetv.Source{
		ID:   "xtream-live-only",
		Name: "Live Only Xtream",
		VOD:  false,
		Auth: &livetv.SourceAuth{Type: "xtream", Server: "http://provider.invalid", Username: "u", Password: "p"},
	})
	seedLiveTVSource(t, a.db, livetv.Source{
		ID:       "xtream-disabled",
		Name:     "Disabled Xtream",
		VOD:      true,
		Disabled: true,
		Auth:     &livetv.SourceAuth{Type: "xtream", Server: "http://provider.invalid", Username: "u", Password: "p"},
	})
	seedLiveTVSource(t, a.db, livetv.Source{
		ID:          "m3u-plain",
		Name:        "Plain M3U",
		VOD:         true,
		PlaylistURL: "http://provider.invalid/list.m3u",
	})
	// Mark xtream-vod as fresh so library creation validation does not dial provider.invalid.
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if _, err := a.db.Exec(
		`INSERT INTO xtream_vod_refresh(provider,refreshed,next,failures,error) VALUES('xtream-vod',?,?,0,'') ON CONFLICT(provider) DO UPDATE SET refreshed=excluded.refreshed,next=excluded.next,failures=0,error=''`,
		now.Unix(), now.Add(time.Hour).Unix(),
	); err != nil {
		t.Fatal(err)
	}

	var pickerResp struct {
		Sources []catalogueSource `json:"sources"`
	}
	rec := callLibraryAPI(t, h, http.MethodGet, "/catalogue-sources?picker=true", nil, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &pickerResp); err != nil {
		t.Fatal(err)
	}
	var iptvIDs []string
	for _, src := range pickerResp.Sources {
		if src.Group == "iptv" {
			iptvIDs = append(iptvIDs, src.ID)
			if src.ID == "iptv:xtream-vod" {
				if src.Name != "North Star IPTV" || src.IntegrationID != "xtream-vod" || !src.Enabled {
					t.Fatalf("unexpected iptv source metadata: %+v", src)
				}
				if !slices.Equal(src.MediaTypes, []string{"movie", "show"}) {
					t.Fatalf("mediaTypes = %v, want [movie show]", src.MediaTypes)
				}
			}
		}
	}
	if !slices.Equal(iptvIDs, []string{"iptv:xtream-vod"}) {
		t.Fatalf("picker IPTV sources = %v, want [iptv:xtream-vod]", iptvIDs)
	}

	var allResp struct {
		Sources []catalogueSource `json:"sources"`
	}
	rec = callLibraryAPI(t, h, http.MethodGet, "/catalogue-sources?includeDisabled=true", nil, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &allResp); err != nil {
		t.Fatal(err)
	}
	iptvIDs = nil
	for _, src := range allResp.Sources {
		if src.Group == "iptv" {
			iptvIDs = append(iptvIDs, src.ID)
		}
	}
	slices.Sort(iptvIDs)
	if !slices.Equal(iptvIDs, []string{"iptv:xtream-disabled", "iptv:xtream-vod"}) {
		t.Fatalf("includeDisabled IPTV sources = %v, want [iptv:xtream-disabled iptv:xtream-vod]", iptvIDs)
	}

	// Valid creations: movies and TV shows.
	callLibraryAPI(t, h, http.MethodPost, "/", map[string]any{
		"name":      "IPTV Movies",
		"mediaType": "movie",
		"sources":   []string{"iptv:xtream-vod"},
	}, http.StatusCreated)
	callLibraryAPI(t, h, http.MethodPost, "/", map[string]any{
		"name":      "IPTV Shows",
		"mediaType": "show",
		"sources":   []string{"iptv:xtream-vod"},
	}, http.StatusCreated)

	// Invalid creations: home-video, VOD-off, disabled, missing.
	for _, tc := range []map[string]any{
		{"name": "Bad Home Video", "mediaType": "home-video", "sources": []string{"iptv:xtream-vod"}},
		{"name": "Bad Live Only", "mediaType": "movie", "sources": []string{"iptv:xtream-live-only"}},
		{"name": "Bad Disabled", "mediaType": "movie", "sources": []string{"iptv:xtream-disabled"}},
		{"name": "Bad Missing", "mediaType": "movie", "sources": []string{"iptv:missing"}},
	} {
		callLibraryAPI(t, h, http.MethodPost, "/", tc, http.StatusBadRequest)
	}
}

func TestIPTVLibraryMatchingCountsBrowseAndLifecycle(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)

	a, c := newIPTVLibraryTestApp(t, config.Catalog{ReleaseMode: config.ModeDigital})
	h := c.handler()

	seedLiveTVSource(t, a.db, livetv.Source{
		ID:   "xtream-vod",
		Name: "North Star IPTV",
		VOD:  true,
		Auth: &livetv.SourceAuth{Type: "xtream", Server: srv.URL, Username: "u", Password: "p"},
	})

	// Seed catalog titles:
	// - 101, 102: matched non-adult movies (102 marked non-browsable to verify bypass)
	// - 103, 104: non-adult TMDB movies flagged adult by the IPTV provider (must never appear)
	// - 199: TMDB adult movie (must never appear)
	// - 201, 202: shows (only 201 in provider VOD)
	for _, title := range []core.Title{
		{Key: core.MovieKey(101), Type: core.TypeMovie, IDs: core.IDs{TMDB: 101}, Title: "Matched Movie 1", Year: 2020, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(102), Type: core.TypeMovie, IDs: core.IDs{TMDB: 102}, Title: "Matched Movie 2", Year: 2025, Released: time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(103), Type: core.TypeMovie, IDs: core.IDs{TMDB: 103}, Title: "Provider Adult Column Movie", Year: 2020, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(104), Type: core.TypeMovie, IDs: core.IDs{TMDB: 104}, Title: "Provider Adult JSON Movie", Year: 2020, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(199), Type: core.TypeMovie, IDs: core.IDs{TMDB: 199}, Title: "Adult Movie", Adult: true, Year: 2020, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.ShowKey(201), Type: core.TypeShow, IDs: core.IDs{TMDB: 201}, Title: "Matched Show 1", Year: 2021, Released: time.Date(2021, 5, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.ShowKey(202), Type: core.TypeShow, IDs: core.IDs{TMDB: 202}, Title: "Unlisted Show", Year: 2022, Released: time.Date(2022, 5, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	// Mark movie 102 non-browsable to verify IPTV library still exposes provider-matched VOD.
	if _, err := a.db.Exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, int64(core.MovieKey(102))); err != nil {
		t.Fatal(err)
	}

	// Seed xtream_vod:
	// - 2 variants of movie 101 + 1 variant of movie 102 => 3 matched entries, 2 distinct titles
	// - 5 unmatched movie entries: tmdb=0, unknown tmdb=9999, TMDB adult=199, provider is_adult=1 (103), provider JSON is_adult="1" (104)
	// - 1 matched show (201) + 1 unmatched show (tmdb=0)
	vodRows := []struct {
		kind, id, title string
		tmdb            int64
		isAdult         int
		data            string
	}{
		{"movie", "m1", "Matched Movie 1 [4K]", 101, 0, "{}"},
		{"movie", "m2", "Matched Movie 1 [1080p]", 101, 0, "{}"},
		{"movie", "m3", "Matched Movie 2", 102, 0, "{}"},
		{"movie", "m4", "No TMDB Film", 0, 0, "{}"},
		{"movie", "m5", "Unknown TMDB Film", 9999, 0, "{}"},
		{"movie", "m6", "Adult Film", 199, 0, "{}"},
		{"movie", "m7", "Provider Adult Col Film", 103, 1, "{}"},
		{"movie", "m8", "Provider Adult JSON Film", 104, 0, `{"is_adult":"1"}`},
		{"series", "s1", "Matched Show 1", 201, 0, "{}"},
		{"series", "s2", "Unmatched Series", 0, 0, "{}"},
	}
	for _, r := range vodRows {
		if _, err := a.db.Exec(
			`INSERT INTO xtream_vod(provider,kind,id,tmdb,title,year,revision,data,is_adult) VALUES('xtream-vod',?,?,?,?,2020,'1',?,?)`,
			r.kind, r.id, r.tmdb, r.title, r.data, r.isAdult,
		); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if _, err := a.db.Exec(
		`INSERT INTO xtream_vod_refresh(provider,refreshed,next,failures,error) VALUES('xtream-vod',?,?,0,'')`,
		now.Unix(), now.Add(time.Hour).Unix(),
	); err != nil {
		t.Fatal(err)
	}

	movieRec := callLibraryAPI(t, h, http.MethodPost, "/", map[string]any{
		"name":      "North Star Movies",
		"mediaType": "movie",
		"sources":   []string{"iptv:xtream-vod"},
	}, http.StatusCreated)
	var movieDTO libraryDTO
	if err := json.Unmarshal(movieRec.Body.Bytes(), &movieDTO); err != nil {
		t.Fatal(err)
	}

	showRec := callLibraryAPI(t, h, http.MethodPost, "/", map[string]any{
		"name":      "North Star Shows",
		"mediaType": "show",
		"sources":   []string{"iptv:xtream-vod"},
	}, http.StatusCreated)
	var showDTO libraryDTO
	if err := json.Unmarshal(showRec.Body.Bytes(), &showDTO); err != nil {
		t.Fatal(err)
	}

	// Verify per-kind counts from /catalogue-sources: matched + unmatched == listed.
	var reg struct {
		Sources []catalogueSource `json:"sources"`
	}
	rec := callLibraryAPI(t, h, http.MethodGet, "/catalogue-sources", nil, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	var iptvSrc *catalogueSource
	for i := range reg.Sources {
		if reg.Sources[i].ID == "iptv:xtream-vod" {
			iptvSrc = &reg.Sources[i]
			break
		}
	}
	if iptvSrc == nil {
		t.Fatal("iptv:xtream-vod missing from /catalogue-sources")
	}
	if iptvSrc.Health != "ok" || iptvSrc.ItemCount == nil || *iptvSrc.ItemCount != 3 || iptvSrc.Listed != 10 || iptvSrc.Unmatched != 6 {
		t.Fatalf("unexpected totals: %+v", iptvSrc)
	}
	wantMovie := catalogueKindCounts{Titles: 2, Matched: 3, Unmatched: 5, Listed: 8}
	wantShow := catalogueKindCounts{Titles: 1, Matched: 1, Unmatched: 1, Listed: 2}
	if iptvSrc.KindCounts["movie"] != wantMovie {
		t.Fatalf("movie kindCounts = %+v, want %+v", iptvSrc.KindCounts["movie"], wantMovie)
	}
	if iptvSrc.KindCounts["show"] != wantShow {
		t.Fatalf("show kindCounts = %+v, want %+v", iptvSrc.KindCounts["show"], wantShow)
	}
	for kind, counts := range iptvSrc.KindCounts {
		if counts.Matched+counts.Unmatched != counts.Listed {
			t.Fatalf("%s counts inconsistent: matched(%d) + unmatched(%d) != listed(%d)", kind, counts.Matched, counts.Unmatched, counts.Listed)
		}
	}

	// Verify provider-flagged adult entries are also blocked from VOD playback search.
	for _, blockedTMDB := range []int64{103, 104} {
		rels, err := a.livetv.VODSearch(ctx, core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: blockedTMDB}})
		if err != nil {
			t.Fatal(err)
		}
		if len(rels) != 0 {
			t.Fatalf("VODSearch returned %d releases for provider-adult TMDB %d, want 0", len(rels), blockedTMDB)
		}
	}

	// Verify protocol availability matches any standard catalogue library.
	for _, appInfo := range movieDTO.Presentations.Apps {
		if !appInfo.Available {
			t.Fatalf("protocol %s unavailable for IPTV movie library: %+v", appInfo.App, appInfo)
		}
	}

	// Browse movies library: returns exactly TMDB 101 & 102 (including non-browsable 102, excluding TMDB adult 199 and provider adult 103/104).
	movieLib, err := a.libraries.Get(ctx, movieDTO.ID)
	if err != nil {
		t.Fatal(err)
	}
	moviePage, err := a.catalog.Browse(ctx, core.BrowseQuery{Filter: libraryScopeFilter(movieLib, core.Filter{}), Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var movieTMDBs []int64
	for _, item := range moviePage.Items {
		movieTMDBs = append(movieTMDBs, item.IDs.TMDB)
	}
	slices.Sort(movieTMDBs)
	if !slices.Equal(movieTMDBs, []int64{101, 102}) {
		t.Fatalf("movie library titles = %v, want [101 102]", movieTMDBs)
	}

	// Browse shows library: returns exactly TMDB 201.
	showLib, err := a.libraries.Get(ctx, showDTO.ID)
	if err != nil {
		t.Fatal(err)
	}
	showPage, err := a.catalog.Browse(ctx, core.BrowseQuery{Filter: libraryScopeFilter(showLib, core.Filter{}), Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var showTMDBs []int64
	for _, item := range showPage.Items {
		showTMDBs = append(showTMDBs, item.IDs.TMDB)
	}
	if !slices.Equal(showTMDBs, []int64{201}) {
		t.Fatalf("show library titles = %v, want [201]", showTMDBs)
	}

	// Disabling VOD on the provider clears membership, surfaces inline status error for attached libraries, and rejects manual sync.
	seedLiveTVSource(t, a.db, livetv.Source{
		ID:   "xtream-vod",
		Name: "North Star IPTV",
		VOD:  false,
		Auth: &livetv.SourceAuth{Type: "xtream", Server: srv.URL, Username: "u", Password: "p"},
	})
	if err := a.syncIPTVCatalogue(ctx, "iptv:xtream-vod", "xtream-vod"); err == nil {
		t.Fatal("expected error syncing VOD-disabled provider")
	}

	moviePage, err = a.catalog.Browse(ctx, core.BrowseQuery{Filter: libraryScopeFilter(movieLib, core.Filter{}), Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(moviePage.Items) != 0 {
		t.Fatalf("expected 0 items after turning VOD off, got %d", len(moviePage.Items))
	}

	rec = callLibraryAPI(t, h, http.MethodGet, "/catalogue-sources", nil, http.StatusOK)
	reg.Sources = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	iptvSrc = nil
	for i := range reg.Sources {
		if reg.Sources[i].ID == "iptv:xtream-vod" {
			iptvSrc = &reg.Sources[i]
			break
		}
	}
	if iptvSrc == nil || iptvSrc.Health != "error" || iptvSrc.LastError != "Turn on Use for movies & shows for this IPTV provider" {
		t.Fatalf("expected inline VOD-off error for attached source, got %+v", iptvSrc)
	}
	callLibraryAPI(t, h, http.MethodPost, "/catalogue-sources/iptv:xtream-vod/sync", nil, http.StatusBadRequest)

	// Re-enabling VOD allows manual sync to return 202 {"running": true}.
	seedLiveTVSource(t, a.db, livetv.Source{
		ID:   "xtream-vod",
		Name: "North Star IPTV",
		VOD:  true,
		Auth: &livetv.SourceAuth{Type: "xtream", Server: srv.URL, Username: "u", Password: "p"},
	})
	callLibraryAPI(t, h, http.MethodPost, "/catalogue-sources/iptv:xtream-vod/sync", nil, http.StatusAccepted)
}

func TestIPTVLibraryIncrementalAndScopedSync(t *testing.T) {
	ctx := context.Background()
	a, _ := newIPTVLibraryTestApp(t, config.Catalog{})

	for _, title := range []core.Title{
		{Key: core.MovieKey(101), Type: core.TypeMovie, IDs: core.IDs{TMDB: 101}, Title: "Movie 101", Year: 2020, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(102), Type: core.TypeMovie, IDs: core.IDs{TMDB: 102}, Title: "Movie 102", Year: 2021, Released: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(103), Type: core.TypeMovie, IDs: core.IDs{TMDB: 103}, Title: "Movie 103", Year: 2022, Released: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"prov-a", "prov-b"} {
		seedLiveTVSource(t, a.db, livetv.Source{
			ID:   id,
			Name: id,
			VOD:  true,
			Auth: &livetv.SourceAuth{Type: "xtream", Server: "http://provider.invalid", Username: "u", Password: "p"},
		})
		if _, err := a.db.Exec(
			`INSERT INTO xtream_vod_refresh(provider,refreshed,next,failures,error) VALUES(?,?,?,0,'')`,
			id, now.Unix(), now.Add(time.Hour).Unix(),
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.db.Exec(`INSERT INTO xtream_vod(provider,kind,id,tmdb,title,year,revision,data,is_adult) VALUES('prov-a','movie','a1',101,'Movie 101',2020,'1','{}',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO xtream_vod(provider,kind,id,tmdb,title,year,revision,data,is_adult) VALUES('prov-a','movie','a2',102,'Movie 102',2021,'1','{}',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO xtream_vod(provider,kind,id,tmdb,title,year,revision,data,is_adult) VALUES('prov-b','movie','b1',103,'Movie 103',2022,'1','{}',0)`); err != nil {
		t.Fatal(err)
	}

	if err := a.syncIPTVCatalogue(ctx, "iptv:prov-a", "prov-a"); err != nil {
		t.Fatal(err)
	}
	if err := a.syncIPTVCatalogue(ctx, "iptv:prov-b", "prov-b"); err != nil {
		t.Fatal(err)
	}

	// Verify incremental diff does zero writes when unchanged and only diffs changed keys.
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, del, err := syncCatalogueMemberKeys(ctx, tx, "iptv:prov-a", []core.RatingKey{core.MovieKey(101), core.MovieKey(102)})
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if ins != 0 || del != 0 {
		_ = tx.Rollback()
		t.Fatalf("unchanged syncCatalogueMemberKeys = (%d, %d), want (0, 0)", ins, del)
	}
	ins, del, err = syncCatalogueMemberKeys(ctx, tx, "iptv:prov-a", []core.RatingKey{core.MovieKey(102), core.MovieKey(103)})
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if ins != 1 || del != 1 {
		_ = tx.Rollback()
		t.Fatalf("changed syncCatalogueMemberKeys = (%d, %d), want (1, 1)", ins, del)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Mark prov-b with a sentinel refreshed timestamp, then trigger a scoped change on prov-a.
	const sentinel int64 = 12345
	if _, err := a.db.Exec(`UPDATE libraries_catalogue_state SET refreshed=? WHERE source_id='iptv:prov-b'`, sentinel); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO xtream_vod(provider,kind,id,tmdb,title,year,revision,data,is_adult) VALUES('prov-a','movie','a3',103,'Movie 103',2022,'1','{}',0)`); err != nil {
		t.Fatal(err)
	}
	a.onIPTVVODSourceChanged("prov-a", false)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var count int
		_ = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id='iptv:prov-a'`).Scan(&count)
		if count == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for prov-a scoped sync; member count = %d, want 3", count)
		}
		time.Sleep(20 * time.Millisecond)
	}

	var provBRefreshed int64
	if err := a.db.QueryRowContext(ctx, `SELECT refreshed FROM libraries_catalogue_state WHERE source_id='iptv:prov-b'`).Scan(&provBRefreshed); err != nil {
		t.Fatal(err)
	}
	if provBRefreshed != sentinel {
		t.Fatalf("prov-b refreshed changed to %d (want %d); scoped sync should not touch other providers", provBRefreshed, sentinel)
	}
}

func TestIPTVLibraryAutoRefreshesStaleIndexOnCreateAndVODEnable(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "get_vod_categories":
			fmt.Fprint(w, `[{"category_id":"1","category_name":"Movies"}]`)
		case "get_vod_streams":
			fmt.Fprint(w, `[{"stream_id":1,"name":"Fresh Movie","tmdb_id":"301","container_extension":"mp4"},{"stream_id":2,"name":"Provider Adult Movie","tmdb_id":"302","is_adult":"1","container_extension":"mp4"}]`)
		case "get_series":
			fmt.Fprint(w, `[{"series_id":"10","name":"Fresh Show","tmdb":"401"}]`)
		default:
			fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","max_connections":"1"}}`)
		}
	}))
	t.Cleanup(srv.Close)

	a, c := newIPTVLibraryTestApp(t, config.Catalog{})
	h := c.handler()

	for _, title := range []core.Title{
		{Key: core.MovieKey(301), Type: core.TypeMovie, IDs: core.IDs{TMDB: 301}, Title: "Fresh Movie", Year: 2024, Released: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(302), Type: core.TypeMovie, IDs: core.IDs{TMDB: 302}, Title: "Provider Adult Movie", Year: 2024, Released: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.ShowKey(401), Type: core.TypeShow, IDs: core.IDs{TMDB: 401}, Title: "Fresh Show", Year: 2024, Released: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}

	// Case A: Creating a library when the provider's VOD index is empty starts RefreshVOD automatically.
	seedLiveTVSource(t, a.db, livetv.Source{
		ID:   "xtream-empty",
		Name: "Empty Index IPTV",
		VOD:  true,
		Auth: &livetv.SourceAuth{Type: "xtream", Server: srv.URL, Username: "u", Password: "p"},
	})
	rec := callLibraryAPI(t, h, http.MethodPost, "/", map[string]any{
		"name":      "Auto Populated Movies",
		"mediaType": "movie",
		"sources":   []string{"iptv:xtream-empty"},
	}, http.StatusCreated)
	var libDTO libraryDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &libDTO); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.Get(ctx, libDTO.ID)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		page, err := a.catalog.Browse(ctx, core.BrowseQuery{Filter: libraryScopeFilter(lib, core.Filter{}), Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) > 0 {
			if len(page.Items) != 1 || page.Items[0].IDs.TMDB != 301 {
				t.Fatalf("auto-populated library items = %+v, want only TMDB 301 (excluding provider is_adult 302)", page.Items)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for empty-index IPTV library to auto-populate via RefreshVOD")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Confirm the provider is_adult entry was indexed with is_adult=1 and excluded from VODSearch.
	var isAdult int
	if err := a.db.QueryRowContext(ctx, `SELECT is_adult FROM xtream_vod WHERE provider='xtream-empty' AND kind='movie' AND id='2'`).Scan(&isAdult); err != nil {
		t.Fatal(err)
	}
	if isAdult != 1 {
		t.Fatalf("xtream_vod is_adult = %d, want 1", isAdult)
	}
	rels, err := a.livetv.VODSearch(ctx, core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 302}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 0 {
		t.Fatalf("VODSearch returned %d releases for provider is_adult movie 302, want 0", len(rels))
	}

	// Case B: Turning "Use for movies & shows" on via ImportSource starts RefreshVOD when empty/stale.
	off := false
	if _, err := a.livetv.ImportSource(ctx, livetv.Source{
		ID:     "xtream-toggle",
		Name:   "Toggle IPTV",
		VOD:    false,
		LiveTV: &off,
		Auth:   &livetv.SourceAuth{Type: "xtream", Server: srv.URL, Username: "u", Password: "p"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.livetv.ImportSource(ctx, livetv.Source{
		ID:     "xtream-toggle",
		Name:   "Toggle IPTV",
		VOD:    true,
		LiveTV: &off,
		Auth:   &livetv.SourceAuth{Type: "xtream", Server: srv.URL, Username: "u", Password: "p"},
	}); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for {
		rows, err := a.db.QueryContext(ctx, `SELECT key FROM libraries_catalogue_members WHERE source_id='iptv:xtream-toggle'`)
		if err != nil {
			t.Fatal(err)
		}
		var keys []core.RatingKey
		for rows.Next() {
			var k core.RatingKey
			if err := rows.Scan(&k); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		_ = rows.Close()
		if len(keys) >= 2 {
			slices.Sort(keys)
			want := []core.RatingKey{core.MovieKey(301), core.ShowKey(401)}
			slices.Sort(want)
			if !slices.Equal(keys, want) {
				t.Fatalf("toggled IPTV members = %v, want %v", keys, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for VOD-enabled provider to auto-refresh; keys = %v", keys)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
