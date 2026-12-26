package mediabrowser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type earlierSearchHandles struct {
	listedOnlyHandles
	stale string
}

func (h *earlierSearchHandles) ResolveStaleParent(_ context.Context, scope frontend.VersionScope, id string) (frontend.RatingKey, error) {
	if scope.Viewer.ID == 1 && scope.Device.ID == "tv" && sameVersionHandle(id, h.stale) {
		return h.item, nil
	}
	return 0, frontend.ErrNotFound
}

func TestVersionHandleItemRoutes(t *testing.T) {
	const movie frontend.RatingKey = 5
	title := frontend.Title{Key: movie, Type: frontend.TypeMovie, Title: "The picked film"}
	handles := &earlierSearchHandles{
		listedOnlyHandles: listedOnlyHandles{
			item: movie, handle: "e7781e35-adfc-4044-b173-36d470013e9c", release: "slot-2",
		},
		stale: "4e0f0a56-014b-4883-89b7-e9465f03462e",
	}
	var planned []frontend.PlanRequest
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			if token == "viewer" {
				return &frontend.Viewer{ID: 1}, nil
			}
			return nil, frontend.ErrUnauthorized
		}},
		Capabilities:   frontendtest.Capabilities{},
		VersionHandles: handles,
		Experience: frontendtest.Experience{
			ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
				if req.Viewer.ID != 1 || req.Key != movie {
					return frontend.ItemDetail{}, frontend.ErrNotFound
				}
				return frontend.ItemDetail{Title: title}, nil
			},
			SimilarFunc: func(_ context.Context, viewer *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, _ frontend.ItemQuery) (frontend.SearchPage, error) {
				if viewer.ID != 1 || key != movie {
					return frontend.SearchPage{}, frontend.ErrNotFound
				}
				related := frontend.Title{Key: 6, Type: frontend.TypeMovie, Title: "Related film"}
				return frontend.SearchPage{Page: frontend.Page{Items: []frontend.Title{related}, Total: 1}}, nil
			},
			UserDataFunc: func(_ context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
				if len(keys) != 1 || keys[0] != movie {
					return nil, frontend.ErrNotFound
				}
				return map[frontend.RatingKey]frontend.WatchStatus{movie: {ViewCount: 1}}, nil
			},
		},
		Sessions: tileSessions{offer: true, base: frontendtest.Sessions{
			PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
				planned = append(planned, req)
				return frontend.PlayPlan{Decision: frontend.Decision{Kind: "direct-play"}}, nil
			},
		}},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	call := func(method, path, device, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", `MediaBrowser Token="viewer", DeviceId="`+device+`", Client="Jellyfin Web"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	inst.(*instance).listed.remember(frontend.VersionScope{Viewer: &frontend.Viewer{ID: 1}, Device: frontend.Device{ID: "tv"}}, handles.handle, movie)

	canonical := ids.RatingKeyGUID(movie)
	listed := strings.ReplaceAll(handles.handle, "-", "")
	for _, test := range []struct {
		name, path, want string
	}{
		{"detail", "/Items/%s", title.Title},
		{"similar", "/Items/%s/Similar", "Related film"},
		{"trickplay", "/Videos/%s/Trickplay/320/0.jpg", "\xff\xd8\xff\xd9"},
		{"user data", "/UserItems/%s/UserData", `"Played":true`},
		{"item lookup", "/Items?Ids=%s", title.Title},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, id := range []string{canonical, listed, handles.stale} {
				w := call(http.MethodGet, fmt.Sprintf(test.path, id), "tv", "")
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), test.want) {
					t.Errorf("%s: got %d %q, want 200 and %q", id, w.Code, w.Body.String(), test.want)
				}
			}
		})
	}
	for _, id := range []string{listed, handles.stale, "unknown-item"} {
		w := call(http.MethodGet, "/Items/"+id+"/Similar", "other-device", "")
		if w.Code != http.StatusNotFound {
			t.Errorf("unrecognized handle %s: got %d, want 404", id, w.Code)
		}
	}

	planned = nil
	w := call(http.MethodPost, "/Items/"+listed+"/PlaybackInfo?MediaSourceId="+handles.handle, "tv", `{"IsPlayback":false}`)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "ErrorCode") || len(planned) != 1 {
		t.Fatalf("listed PlaybackInfo: got %d %s, plans %d", w.Code, w.Body.String(), len(planned))
	}
	if plan := planned[0]; plan.Item != movie || !sameVersionHandle(plan.Version, handles.handle) || plan.ResolvedRelease != handles.release || !plan.Intent.ExactVersion {
		t.Fatalf("listed PlaybackInfo lost its exact version: %+v", plan)
	}
	w = call(http.MethodPost, "/Items/"+handles.stale+"/PlaybackInfo", "tv", `{"IsPlayback":false}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ErrorCode":"NoCompatibleStream"`) || len(planned) != 1 {
		t.Fatalf("stale PlaybackInfo: got %d %s, plans %d", w.Code, w.Body.String(), len(planned))
	}
	w = call(http.MethodPost, "/Items/"+listed+"/PlaybackInfo?MediaSourceId="+handles.stale, "tv", `{"IsPlayback":false}`)
	if w.Code != http.StatusNotFound || len(planned) != 1 {
		t.Fatalf("mismatched source: got %d %s, plans %d", w.Code, w.Body.String(), len(planned))
	}
}
