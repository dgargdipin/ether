package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// Run with ETHER_SEARCH_HISTORY=1 and TMPDIR set to a scratch directory.
// The smaller default replay covers regular test runs. This fixture models
// a large imported history and logs statement call sites for diagnosis.
func TestPlezyHistoryProbe(t *testing.T) {
	if os.Getenv("ETHER_SEARCH_HISTORY") != "1" {
		t.Skip("set ETHER_SEARCH_HISTORY=1 for the large SQLite fixture")
	}
	ctx := context.Background()
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	restricted, err := local.CreateViewer(ctx, "family", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, "UPDATE auth_users SET max_content_rating='TV-14', allowed_libraries='[2]' WHERE id=?", restricted); err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.safety.Put(ctx, restricted, safety.Policy{BlockedGenres: []string{"Horror"}}); err != nil {
		t.Fatal(err)
	}
	a.catalog.FreezeCacheMinute()
	a.catalog.SetTMDB(searchDown{})

	const showCount = 1642
	// 12,000 movies/series; 3 seasons of 48 episodes per series.
	aired := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	seed := []struct {
		sql  string
		args []any
	}{
		{`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,detail,detail_at,content_rating,enforcement_rating,content_rating_rank,child_count,leaf_count,status)
SELECT ?+i,'show',i,CASE i WHEN 1 THEN 'Loudermilk' ELSE 'Archive Show '||i END,CASE i WHEN 1 THEN 'Loudermilk' ELSE 'Archive Show '||i END,?,1,1,?,'TV-14','TV-14',?,3,144,'Ended' FROM n`, []any{showCount, core.ShowKey(0), aired, time.Now().Unix(), int(contentrating.LevelOf("TV-14"))}},
		{`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,detail,detail_at,content_rating,enforcement_rating)
SELECT ?+i,'movie',i,'Archive Movie '||i,'Archive Movie '||i,?,1,1,?,'PG','PG' FROM n`, []any{12000 - showCount, core.MovieKey(0), aired, time.Now().Unix()}},
		{`WITH season(s) AS (VALUES(1),(2),(3))
INSERT INTO catalog_titles(key,type,show_key,show_tmdb,show_title,title,sort_title,season,released_ts,browsable,child_count,leaf_count)
SELECT ?+t.tmdb_id*10000+s,'season',t.key,t.tmdb_id,t.title,'Season '||s,'Season '||s,s,t.released_ts+(s-1)*31536000,0,48,48 FROM catalog_titles t CROSS JOIN season WHERE t.type='show'`, []any{core.SeasonKey(0, 0)}},
		{`WITH RECURSIVE ep(e) AS (VALUES(1) UNION ALL SELECT e+1 FROM ep WHERE e<48)
INSERT INTO catalog_titles(key,type,show_key,show_tmdb,show_title,title,sort_title,season,episode,released_ts,browsable)
SELECT ?+t.show_tmdb*10000000+t.season*10000+e,'episode',t.show_key,t.show_tmdb,t.show_title,'Archive Episode '||e,'Archive Episode '||e,t.season,e,t.released_ts+e*604800,0 FROM catalog_titles t CROSS JOIN ep WHERE t.type='season'`, []any{core.EpisodeKey(0, 0, 0)}},
		{`INSERT INTO catalog_genres(key,genre) SELECT key,'Horror' FROM catalog_titles WHERE type='show' AND tmdb_id<>1`, nil},
		{`INSERT INTO state_watch(user_id,rating_key,view_count,counted,last_viewed_at,updated_at)
SELECT v.id,t.key,1,1,t.released_ts+604800,t.released_ts+604800 FROM catalog_titles t CROSS JOIN auth_users v WHERE t.type='episode' AND t.season<=2 AND t.episode<=12 AND v.id IN (?,?)`, []any{owner.ID, restricted}},
		{`INSERT INTO state_history(user_id,rating_key,viewed_at,completed) SELECT user_id,rating_key,last_viewed_at,1 FROM state_watch`, nil},
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, step := range seed {
		if _, err := tx.ExecContext(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	mounted, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, "jellyfin")
	h := a.frontends.control.listeners.observe("jellyfin", "/jellyfin", mounted.Handler(), nil)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	store.CaptureCallSites(true)
	store.SetCallSiteDepth(18)
	defer store.CaptureCallSites(false)
	defer store.SetCallSiteDepth(1)
	const path = "/jellyfin/Items?SearchTerm=loudermilk&IncludeItemTypes=Series,Episode&Limit=100&Recursive=true&Fields=RecursiveItemCount,ChildCount,OriginalTitle,SortName,Overview,DateCreated&EnableImageTypes=Primary,Backdrop,Logo&ImageTypeLimit=3&EnableTotalRecordCount=false"
	view, _ := ids.GUID(ids.View, int64(core.LibraryShows))
	for _, tc := range []struct {
		name string
		id   int64
		path string
	}{
		{"exact-owner", owner.ID, path}, {"exact-restricted", restricted, path},
		{"scoped-owner", owner.ID, path + "&ParentId=" + view}, {"scoped-restricted", restricted, path + "&ParentId=" + view},
		{"dense-owner", owner.ID, path}, {"dense-restricted", restricted, path},
	} {
		if tc.name == "dense-owner" {
			// One series name matches, and an episode in each of the unrelated series matches.
			if _, err := a.db.ExecContext(ctx, "UPDATE catalog_titles SET title='Remember Loudermilk' WHERE type='episode' AND season=1 AND episode=1 AND show_tmdb<>1"); err != nil {
				t.Fatal(err)
			}
		}
		dev := core.Device{ID: tc.name}
		token, err := grants.Issue(ctx, tc.id, nil, "jellyfin", dev)
		if err != nil {
			t.Fatal(err)
		}
		measured, stats := store.WithQueryStats(ctx)
		r := httptest.NewRequest(http.MethodGet, tc.path, nil).WithContext(measured)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Authorization", `MediaBrowser Client="Plezy", DeviceId="`+dev.ID+`", Token="`+token+`"`)
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, r)
		var body struct{ Items []json.RawMessage }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
			t.Errorf("%s: HTTP %d, decode error %v", tc.name, w.Code, err)
		}
		t.Logf("RESULT %s status=%d queries=%d writes=%d rows=%d items=%d time=%s db=%s", tc.name, w.Code, stats.Queries(), stats.Writes(), stats.Rows(), len(body.Items), time.Since(start), stats.DBTime())
		if tc.name == "exact-owner" || tc.name == "scoped-owner" {
			if len(body.Items) != 1 {
				t.Errorf("%s: expected one result, got %d", tc.name, len(body.Items))
			}
			if stats.Queries() > 100 || stats.Rows() > 1000 {
				t.Errorf("%s: exceeded search budget with %d statements and %d rows", tc.name, stats.Queries(), stats.Rows())
			}
		}
		var episodeAirRows int64
		for _, st := range stats.Statements() {
			if strings.Contains(st.SQL, "'episode_air'") {
				episodeAirRows += st.Rows
			}
			if strings.HasPrefix(tc.name, "scoped-") &&
				(strings.Contains(st.SQL, "'episode_air'") || strings.Contains(st.SQL, "type='episode' AND show_key=? GROUP BY season")) {
				t.Errorf("%s: hydrated episodes outside the matching page: %s", tc.name, st.Site)
			}
			b, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("STAT %s %s", tc.name, b)
		}
		if tc.name == "dense-restricted" && episodeAirRows > 3000 {
			t.Errorf("%s: read %d air dates across the bounded ranking windows", tc.name, episodeAirRows)
		}
	}
}
