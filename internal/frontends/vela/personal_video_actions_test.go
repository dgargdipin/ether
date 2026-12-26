package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestPersonalVideoActionsUseLocalFavoritesAndHideWatchlist(t *testing.T) {
	local, movie := core.LocalKey(11), core.MovieKey(12)
	titles := map[core.RatingKey]core.Title{
		local: {Key: local, Title: "Family recording", Type: core.TypeMovie, KindLevel: "video", MBItemType: "Video"},
		movie: {Key: movie, Title: "Catalogue movie", Type: core.TypeMovie, KindLevel: "video", MBItemType: "Video"},
	}
	states := map[core.RatingKey]core.WatchStatus{}
	var watchlistKeys []core.RatingKey
	exp := frontendtest.Experience{
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			title, ok := titles[req.Key]
			if !ok {
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
			return frontend.ItemDetail{Title: title, UserData: states[req.Key]}, nil
		},
		UserDataFunc: func(context.Context, *core.Viewer, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
			return states, nil
		},
		SetFavoriteFunc: func(_ context.Context, _ *core.Viewer, k core.RatingKey, on bool) error {
			state := states[k]
			state.IsFavorite = on
			states[k] = state
			return nil
		},
		SetWatchlistFunc: func(_ context.Context, _ *core.Viewer, k core.RatingKey, on bool) error {
			watchlistKeys = append(watchlistKeys, k)
			state := states[k]
			state.InWatchlist = on
			states[k] = state
			return nil
		},
	}
	inst, err := (Frontend{DB: openVelaTestReplayDB(t), ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
		Identity: identityFake{}, Experience: exp, Sessions: frontendtest.Sessions{}, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	path := func(k core.RatingKey) string { return "/vela/v0/titles/" + ids.RatingKeyGUID(k) }
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, velaReq(method, path, body))
		if w.Code != status {
			t.Fatalf("%s %s got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	getActions := func(k core.RatingKey) *[]string {
		t.Helper()
		w := request(http.MethodGet, path(k), "", http.StatusOK)
		var detail struct {
			Title struct {
				Presentation core.KindTitlePresentation
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		return detail.Title.Presentation.ViewerActions
	}
	actions := getActions(local)
	if actions == nil || !slices.Contains(*actions, "favorite") || slices.Contains(*actions, "watchlist") {
		t.Fatalf("unexpected personal video actions: %v", actions)
	}
	if got := getActions(movie); got != nil {
		t.Fatalf("catalogue movie should retain default viewer actions: %v", got)
	}
	request(http.MethodPost, path(local)+"/watch", `{"idempotencyKey":"personal-list","favorite":true,"watchlisted":true}`, http.StatusNotFound)
	if states[local].IsFavorite || len(watchlistKeys) != 0 {
		t.Fatal("unsupported watchlist request reached a write")
	}
	request(http.MethodPost, path(local)+"/watch", `{"idempotencyKey":"personal-favorite","favorite":true}`, http.StatusOK)
	request(http.MethodPost, path(movie)+"/watch", `{"idempotencyKey":"catalogue-list","watchlisted":true}`, http.StatusOK)
	if !states[local].IsFavorite || !states[movie].InWatchlist || !slices.Equal(watchlistKeys, []core.RatingKey{movie}) {
		t.Fatalf("personal favorite or catalogue watchlist state is missing: %v, %v", states, watchlistKeys)
	}
	request(http.MethodPost, path(core.LocalKey(99))+"/watch", `{"idempotencyKey":"unavailable-favorite","favorite":true}`, http.StatusNotFound)
}
