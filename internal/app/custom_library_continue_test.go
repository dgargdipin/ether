package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/personalize"
)

func TestCustomLibraryHistoryOnClientSurfaces(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})

	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := local.CreateViewer(ctx, "history-viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.ActiveUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	present := core.Presentations{
		Plex:         &core.PlexPresentation{Base: "show"},
		MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "tvshows"},
		Vela:         &core.VelaPresentation{Type: "shows"},
		Silo:         &core.SiloPresentation{Type: "tvshows"},
	}
	allowed, err := a.libraries.Create(ctx, "Animation shows", core.TypeShow, libraryRules(core.Filter{Type: core.TypeShow, Genres: []string{"Animation"}}), "hide", present)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.libraries.Create(ctx, "Drama shows", core.TypeShow, libraryRules(core.Filter{Type: core.TypeShow, Genres: []string{"Drama"}}), "hide", present); err != nil {
		t.Fatal(err)
	}
	viewer.AllowedLibraries = []core.LibraryID{allowed.ID}
	if err := a.users.UpdateUser(ctx, *viewer); err != nil {
		t.Fatal(err)
	}

	type series struct {
		show, first, second core.RatingKey
	}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	seed := func(n int64, genre string, resume bool) series {
		t.Helper()
		keys := series{core.ShowKey(n), core.EpisodeKey(n, 1, 1), core.EpisodeKey(n, 1, 2)}
		for _, title := range []core.Title{
			{Key: keys.show, Type: core.TypeShow, IDs: core.IDs{TMDB: n}, Title: fmt.Sprintf("Show %d", n), Genres: []string{genre}, Released: released},
			{Key: keys.first, Type: core.TypeEpisode, ShowKey: keys.show, Season: 1, Episode: 1, Title: fmt.Sprintf("First %d", n), Released: released},
			{Key: keys.second, Type: core.TypeEpisode, ShowKey: keys.show, Season: 1, Episode: 2, Title: fmt.Sprintf("Second %d", n), Released: released},
		} {
			if err := a.catalog.UpsertTitle(ctx, title, title.Type == core.TypeShow); err != nil {
				t.Fatal(err)
			}
			if _, err := a.db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?`, time.Now().Unix(), title.Key); err != nil {
				t.Fatal(err)
			}
		}
		if resume {
			err = a.state.Progress(ctx, viewer.ID, keys.first, 10*time.Minute, time.Hour, "paused")
		} else {
			err = a.state.Scrobble(ctx, viewer.ID, keys.first)
		}
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}
	resume := seed(77241, "Animation", true)
	next := seed(77242, "Animation", false)
	otherResume := seed(77243, "Drama", true)
	otherNext := seed(77244, "Drama", false)
	flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for pending := a.state.PendingWatchWrites(); pending > 0; pending = a.state.PendingWatchWrites() {
		select {
		case <-flushCtx.Done():
			t.Fatalf("watch writes did not drain: %d pending", pending)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := a.state.Flush(flushCtx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []core.RatingKey{next.first, otherNext.first} {
		status, err := a.state.Get(ctx, viewer.ID, key)
		if err != nil || status.ViewCount != 1 {
			t.Fatalf("scrobble for %s after watch queue drained: view count %d, err %v", key, status.ViewCount, err)
		}
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE state_watch SET last_viewed_at=? WHERE user_id=? AND rating_key IN (?,?)`,
		time.Now().Add(-45*24*time.Hour).UnixNano(), viewer.ID, resume.first, otherResume.first); err != nil {
		t.Fatal(err)
	}
	denied := map[core.RatingKey]bool{
		otherResume.show: true, otherResume.first: true, otherResume.second: true,
		otherNext.show: true, otherNext.first: true, otherNext.second: true,
	}
	assertOnly := func(t *testing.T, items []core.Title, want core.RatingKey) {
		t.Helper()
		if len(items) != 1 || items[0].Key != want {
			t.Fatalf("got %+v, want only %s", items, want)
		}
	}
	for _, hidden := range []bool{false, true} {
		t.Run(fmt.Sprintf("builtins-hidden=%t", hidden), func(t *testing.T) {
			for _, id := range []core.LibraryID{core.LibraryMovies, core.LibraryShows} {
				if err := a.libraries.SetHidden(ctx, id, hidden); err != nil {
					t.Fatal(err)
				}
			}
			for _, protocol := range []core.Protocol{"plex", "jellyfin", "emby", "vela", "silo", designerProtocol} {
				t.Run(string(protocol), func(t *testing.T) {
					exp, err := a.newSurfaceExperience(protocol)
					if err != nil {
						t.Fatal(err)
					}
					device := core.Device{ID: "custom-library-history", Product: "TV"}
					for _, rowCase := range []struct {
						purpose frontend.RowPurpose
						want    []core.RatingKey
					}{
						{frontend.RowContinue, []core.RatingKey{next.second, resume.first}},
						{frontend.RowNextUp, []core.RatingKey{next.second}},
						{"", nil},
					} {
						rows, err := exp.Rows(ctx, frontend.RowRequest{Viewer: viewer, Device: device, Placement: frontend.PlacementHome, Purpose: rowCase.purpose, Limit: 12})
						if err != nil {
							t.Fatal(err)
						}
						var keys []core.RatingKey
						for _, row := range rows {
							for _, item := range row.Entries {
								if item.Title == nil {
									continue
								}
								if denied[item.Title.Key] {
									t.Fatalf("Home row %s exposed %s", row.ID, item.Title.Key)
								}
								keys = append(keys, item.Title.Key)
							}
						}
						if rowCase.want != nil && !slices.Equal(keys, rowCase.want) {
							t.Fatalf("Home row %s got %v, want %v", rowCase.purpose, keys, rowCase.want)
						}
					}
					resumed, err := exp.(frontend.LibraryActivity).Resume(ctx, viewer, device, "", nil, 0, 12, false)
					if err != nil {
						t.Fatal(err)
					}
					assertOnly(t, resumed.Items, resume.first)
					personal := exp.(*surfaceExperience).DiscoveryFeatures().Personal.(*personalize.Discovery)
					rediscover, err := personal.Rediscover(ctx, viewer, 12)
					if err != nil {
						t.Fatal(err)
					}
					assertOnly(t, rediscover.Items, resume.show)
					review, err := personal.YearInReview(ctx, viewer, time.Now().Year(), 12)
					if err != nil {
						t.Fatal(err)
					}
					assertOnly(t, review.Items, next.show)

					if protocol == "jellyfin" || protocol == "emby" {
						assertCustomLibraryNextUp(t, a, protocol, allowed.ID, next.second)
					}
				})
			}
		})
	}
}

func assertCustomLibraryNextUp(t *testing.T, a *App, protocol core.Protocol, lib core.LibraryID, want core.RatingKey) {
	t.Helper()
	ctx := context.Background()
	inst, err := a.frontends.registry.Mount(ctx, protocol)
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, protocol)
	call := func(method, path, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Authorization", `MediaBrowser Client="TV", DeviceId="custom-library-history-http", Token="`+token+`"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	login := call(http.MethodPost, "/Users/AuthenticateByName", `{"Username":"history-viewer","Pw":"password-1234"}`, "")
	var auth struct{ AccessToken string }
	if err := json.Unmarshal(login.Body.Bytes(), &auth); login.Code != http.StatusOK || err != nil || auth.AccessToken == "" {
		t.Fatalf("login %d: %s", login.Code, login.Body)
	}
	view, err := ids.GUID(ids.View, int64(lib))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/Shows/NextUp", "/Shows/NextUp?ParentId=" + view} {
		w := call(http.MethodGet, path, "", auth.AccessToken)
		var data struct {
			Items []struct {
				ID string `json:"Id"`
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &data); w.Code != http.StatusOK || err != nil || len(data.Items) != 1 || data.Items[0].ID != ids.RatingKeyGUID(want) {
			t.Fatalf("%s: HTTP %d, got %s, want only %s", path, w.Code, w.Body, want)
		}
	}
}
