package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type pinnedPluginShelfExperience struct {
	*retainedPluginShelfTestExperience
	views []frontend.View
}

func (e *pinnedPluginShelfExperience) PublishedViews(context.Context) ([]frontend.View, error) {
	return e.views, nil
}

type slowPinnedNativeRows struct {
	presentLayout
	builds atomic.Int32
}

func (r *slowPinnedNativeRows) HomeHubsFor(ctx context.Context, viewer *frontend.User, _ frontend.HubContext, count int) ([]frontend.Hub, error) {
	return r.HomeHubs(ctx, viewer, count)
}

func (r *slowPinnedNativeRows) SectionHubsFor(ctx context.Context, viewer *frontend.User, media frontend.MediaType, hc frontend.HubContext, count int) ([]frontend.Hub, error) {
	if hc.SectionID != 1 {
		return nil, nil
	}
	r.builds.Add(1)
	time.Sleep(200 * time.Millisecond)
	return r.SectionHubs(ctx, viewer, media, count)
}

func TestPinnedPromotedHomeCollectsShelvesWhileNativeRowsLoad(t *testing.T) {
	for _, owner := range []bool{true, false} {
		name := "restricted"
		if owner {
			name = "owner"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", ContentRating: "PG", Year: 2025}
				recommender := &slowPinnedNativeRows{presentLayout: presentLayout{
					fakeRecommender: &fakeRecommender{section: map[frontend.MediaType][]frontend.Hub{
						frontend.TypeMovie: {{ID: "movie.featured", Title: "Featured Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
					}},
					stamp:   "pinned-overlap",
					order:   []string{"movie.featured"},
					present: map[string]frontend.RowPresentation{},
				}}
				base := testServerDeps{Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}}, Recommender: recommender}
				views := []frontend.View{{ID: "1", LibraryID: 1, Name: "Movies", Type: frontend.TypeMovie, Native: plexBaseMovie}}
				rowIDs := make([]string, 0, 4)
				for id := 9; id <= 12; id++ {
					views = append(views, frontend.View{
						ID: strconv.Itoa(id), LibraryID: frontend.LibraryID(id), Name: fmt.Sprintf("Clips %d", id),
						Type: frontend.TypeMovie, Virtual: true, KindKey: "clips", PluginID: "studio", Native: plexBaseMovie,
					})
					rowID := fmt.Sprintf("plugin:%d:shelf:featured", id)
					rowIDs = append(rowIDs, rowID)
					recommender.order = append(recommender.order, rowID)
					recommender.present[rowID] = frontend.RowPresentation{Library: frontend.LibraryID(id), ExplicitLibrary: true}
				}
				viewer := &ownerUser
				const path = "/hubs/promoted?contentDirectoryID=1,9,10,11,12&pinnedContentDirectoryID=1,9,10,11,12&count=12&includeMeta=1&excludeFields=summary"
				if !owner {
					viewer = &frontend.User{ID: ownerUser.ID + 1, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{1, 9, 10, 11}}
				}
				var reads [4]atomic.Int32
				var retainedReads atomic.Int32
				base.Experience = &pinnedPluginShelfExperience{
					views: views,
					retainedPluginShelfTestExperience: &retainedPluginShelfTestExperience{
						revisionedPluginShelfExperience: &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
							kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
							read: func(_ context.Context, v *frontend.Viewer, _ frontend.Device, view, tab string) ([]frontend.Row, error) {
								id, err := strconv.Atoi(view)
								if err != nil || id < 9 || id > 12 || v.ID != viewer.ID || tab != "" {
									t.Errorf("unexpected shelf read for viewer %d, library %q, tab %q", v.ID, view, tab)
									return nil, frontend.ErrForbidden
								}
								reads[id-9].Add(1)
								time.Sleep(450 * time.Millisecond)
								return []frontend.Row{{ID: rowIDs[id-9], Title: fmt.Sprintf("Featured %d", id), Items: []frontend.Title{{
									Key: frontend.PluginKey(int64(id * 100)), Type: frontend.TypeMovie, Title: fmt.Sprintf("Clip %d", id),
									ContentRating: "PG", KindLevel: "clip", LibraryID: frontend.LibraryID(id),
								}}}}, nil
							},
						}},
						retained: func(context.Context, *frontend.Viewer, frontend.Device, string, string) (frontend.PluginShelfRows, error) {
							retainedReads.Add(1)
							return frontend.PluginShelfRows{}, nil
						},
					},
				}
				srv := newTestServer(base)
				defer srv.Close()
				serve := func() *httptest.ResponseRecorder {
					ctx := withRequest(t.Context(), &Request{User: viewer, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS", Device: "Apple TV"})
					rr := httptest.NewRecorder()
					srv.handlePromotedHubs(rr, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
					return rr
				}
				started := time.Now()
				first := serve()
				if elapsed := time.Since(started); elapsed != 450*time.Millisecond {
					t.Fatalf("native and shelf builds took %v, want 450ms overlapped", elapsed)
				}
				body := first.Body.String()
				if first.Code != http.StatusOK || first.Header().Get("X-Ether-Home-Partial") != "" ||
					first.Header().Get("Cache-Control") == "no-store" || !strings.Contains(body, movie.Title) {
					t.Fatalf("first Home: status=%d headers=%v body=%s", first.Code, first.Header(), body)
				}
				want := 3
				if owner {
					want = 4
				}
				for i, rowID := range rowIDs {
					if strings.Contains(body, rowID) != (i < want) {
						t.Fatalf("first Home has unexpected membership for %s: %s", rowID, body)
					}
				}
				second := serve()
				if second.Code != http.StatusOK || second.Header().Get("X-Ether-Home-Partial") != "" ||
					second.Header().Get("Cache-Control") == "no-store" || second.Body.String() != body {
					t.Fatalf("reopened Home: status=%d headers=%v body=%s", second.Code, second.Header(), second.Body.String())
				}
				synctest.Wait()
				if n := recommender.builds.Load(); n != 1 {
					t.Errorf("native Home built %d times, want 1", n)
				}
				if n := retainedReads.Load(); n != 1 {
					t.Errorf("retained shelf lookups = %d, want 1 while the ordinary shelves finish", n)
				}
				for i, rowID := range rowIDs {
					if count := reads[i].Load(); (i < want && count != 1) || (i >= want && count != 0) {
						t.Errorf("ordinary shelf reads for %s = %d", rowID, count)
					}
				}
			})
		})
	}
}

func TestPinnedPromotedHomeWaitsForColdPluginShelves(t *testing.T) {
	const rowID = "plugin:9:facet:genre:documentary"
	restricted := &frontend.User{ID: ownerUser.ID + 1, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{1, 9}}
	denied := &frontend.User{ID: ownerUser.ID + 2, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{1}}
	for _, tc := range []struct {
		name    string
		viewer  *frontend.User
		slow    bool
		android bool
	}{
		{name: "owner", viewer: &ownerUser},
		{name: "restricted", viewer: restricted},
		{name: "plugin library denied", viewer: denied},
		{name: "Apple TV blocked source", viewer: restricted, slow: true},
		{name: "Android TV ready source", viewer: restricted, android: true},
		{name: "Android TV blocked source", viewer: restricted, slow: true, android: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", ContentRating: "PG", Year: 2025}
				items := kindClipItems()
				for i := range items {
					items[i].ContentRating = "PG"
				}
				base := testServerDeps{
					Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}},
					Recommender: presentLayout{
						fakeRecommender: &fakeRecommender{section: map[frontend.MediaType][]frontend.Hub{
							frontend.TypeMovie: {{ID: "movie.featured", Title: "Featured Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
						}},
						stamp: "pinned-home",
						order: []string{"movie.featured", rowID},
						present: map[string]frontend.RowPresentation{
							rowID: {Library: 9, ExplicitLibrary: true},
						},
					},
				}
				var reads atomic.Int32
				release := make(chan struct{})
				base.Experience = &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
					kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
					read: func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
						if view != "9" {
							return nil, nil
						}
						reads.Add(1)
						if tc.slow {
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-release:
							}
						} else {
							time.Sleep(time.Millisecond)
						}
						visible := items
						if !viewer.IsOwner {
							visible = items[:1]
						}
						return []frontend.Row{{ID: rowID, Title: "Documentaries", Items: visible}}, nil
					},
				}}
				srv := newTestServer(base)
				defer srv.Close()
				serve := func() *httptest.ResponseRecorder {
					budget := 15 * time.Second
					pr := &Request{User: tc.viewer, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"}
					path := "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"
					if tc.android {
						pr.Product, pr.Platform, pr.Version = "Plex for Android (TV)", "Android", "2026.24.1"
						path = "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1&count=20&excludeContinueWatching=1&excludeFields=file,tagline&includeDetails=1&includeMeta=1&includeOnDeck=1"
					}
					ctx, cancel := context.WithTimeout(t.Context(), budget)
					defer cancel()
					ctx = withRequest(ctx, pr)
					rr := httptest.NewRecorder()
					srv.handlePromotedHubs(rr, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
					return rr
				}
				assertComplete := func(rr *httptest.ResponseRecorder) {
					t.Helper()
					body := rr.Body.String()
					allowed := tc.viewer != denied
					if rr.Code != http.StatusOK || rr.Header().Get("X-Ether-Home-Partial") != "" ||
						!strings.Contains(body, movie.Title) || strings.Contains(body, rowID) != allowed ||
						strings.Contains(body, items[0].Title) != allowed || strings.Contains(body, items[1].Title) != tc.viewer.IsOwner {
						t.Fatalf("complete Home: status=%d headers=%v body=%s", rr.Code, rr.Header(), body)
					}
				}
				started := time.Now()
				first := serve()
				if waited := time.Since(started); tc.slow && waited != pluginShelfHomeWait {
					t.Errorf("a blocked plugin held Home for %s, want %s", waited, pluginShelfHomeWait)
				}
				if tc.slow {
					srv.pluginShelfLastGood.mu.Lock()
					completeSnapshots := len(srv.pluginShelfLastGood.entries)
					srv.pluginShelfLastGood.mu.Unlock()
					close(release)
					if completeSnapshots != 0 {
						t.Fatalf("blocked plugin published %d complete snapshots", completeSnapshots)
					}
					if first.Code != http.StatusOK || first.Header().Get("X-Ether-Home-Partial") != "1" || first.Header().Get("Cache-Control") != "no-store" ||
						!strings.Contains(first.Body.String(), movie.Title) || strings.Contains(first.Body.String(), rowID) {
						t.Fatalf("Home at cutoff: status=%d headers=%v body=%s", first.Code, first.Header(), first.Body.String())
					}
					synctest.Wait()
					assertComplete(serve())
				} else {
					assertComplete(first)
					assertComplete(serve())
				}
				wantReads := int32(1)
				if tc.viewer == denied {
					wantReads = 0
				}
				if got := reads.Load(); got != wantReads {
					t.Fatalf("plugin reads = %d, want %d", got, wantReads)
				}
			})
		})
	}
}
