package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

type creditTestExperience struct {
	frontendtest.Experience
	issue          func(context.Context, frontend.RowRequest, []frontend.Row) ([]frontend.Row, error)
	issueDelivered func(context.Context, frontend.RowRequest, []frontend.Row) ([]frontend.Row, error)
}

func (e creditTestExperience) IssueRowReceipts(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
	return e.issue(ctx, req, rows)
}

func (e creditTestExperience) IssueDeliveredRowReceipts(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
	if e.issueDelivered == nil {
		return nil, frontend.ErrNotAvailable
	}
	return e.issueDelivered(ctx, req, rows)
}

func TestPersonalDeliveryKeepsDeferredSQLOnItsRequest(t *testing.T) {
	type requestValue struct{}
	db := store.OpenTest(t)
	read := func(ctx context.Context) error {
		if ctx.Value(requestValue{}) != nil {
			t.Error("delivery inherited request-local values")
		}
		var one int
		return db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	}
	exp := creditTestExperience{
		Experience: frontendtest.Experience{ReportRowInteractionFunc: func(ctx context.Context, _ frontend.RowInteraction) error {
			return read(ctx)
		}},
		issue: func(ctx context.Context, _ frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
			if err := read(ctx); err != nil {
				return nil, err
			}
			for n := range rows {
				rows[n].Handle = rows[n].ID
			}
			return rows, nil
		},
	}
	life, cancel := context.WithCancel(t.Context())
	i := &instance{life: life, cancel: cancel, protocol: "emby", host: frontend.Host{Experience: exp}}
	t.Cleanup(func() { _ = i.Close(context.Background()) })

	request := func() (*http.Request, *store.QueryStats, *lifecycle.Activity) {
		work := &lifecycle.Activity{}
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), requestValue{}, true))
		ctx, stats := store.WithQueryStats(perftrace.WithBackgroundWork(ctx, work))
		r := httptest.NewRequest(http.MethodGet, "/Movies/Recommendations", nil).WithContext(ctx)
		r.Header.Set("X-Emby-Device-Id", "tv")
		cancel()
		return r, stats, work
	}
	viewer := &frontend.Viewer{ID: 1}
	titles := []frontend.Title{{Key: core.MovieKey(1), Type: frontend.TypeMovie}}
	first, firstStats, firstWork := request()
	second, secondStats, secondWork := request()
	for _, delivery := range []struct {
		request    *http.Request
		id, handle string
	}{
		{first, "one", ""},
		{first, "two", ""},
		{second, "three", ""},
		{second, "four", "existing-receipt"},
	} {
		i.notePersonalDelivery(delivery.request, viewer, personalShelf{
			placement: frontend.PlacementLibrary, viewID: "1",
			row: frontend.Row{ID: delivery.id, Handle: delivery.handle},
		}, titles)
	}

	for _, activity := range []*lifecycle.Activity{firstWork, secondWork} {
		if idle := activity.Idle(); idle != nil {
			select {
			case <-idle:
			case <-time.After(5 * time.Second):
				t.Fatal("delivery did not settle")
			}
		}
	}
	if firstStats.Queries() != 3 || secondStats.Queries() != 3 {
		t.Fatalf("request query counts = %d, %d; want 3 each", firstStats.Queries(), secondStats.Queries())
	}
}

func TestRecommendationsRecordDeliveredRowsWithoutReceiptWrites(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	generation := int64(1)
	impressions := map[int64][]core.NeutralImpression{}
	policy := experience.RowInteractionPolicy{Impression: func(viewer *core.User, imp core.NeutralImpression) {
		impressions[viewer.ID] = append(impressions[viewer.ID], imp)
	}}
	opts := experience.ReceiptOptions{
		DB: db, VelaTokenKey: make([]byte, 32), TTL: time.Minute, MaxPerDevice: 10,
		Now: func() time.Time { return now },
		Active: func(_ context.Context, id int64) (*core.User, error) {
			return &core.User{ID: id}, nil
		},
		Allowed: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject) bool {
			return true
		},
		Generation: func(context.Context, *core.User, core.Device, core.Protocol) (int64, error) {
			return generation, nil
		},
		AllowedAction: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject, kind frontend.RowInteractionKind) bool {
			return policy.AllowedAction(subject, kind)
		},
		Record: func(ctx context.Context, viewer *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject, kind frontend.RowInteractionKind) error {
			return policy.Record(ctx, viewer, subject, kind)
		},
	}
	receipts, err := experience.NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := experience.NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	var rows []frontend.Row
	for n := range 7 {
		rows = append(rows, frontend.Row{
			ID: fmt.Sprintf("shelf-%d", n), Kind: "picks", Title: "Movie Picks",
			Purpose: frontend.RowRecommendation, Rank: n,
			Items: []frontend.Title{
				{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, Title: "Delivered"},
				{Key: core.MovieKey(int64(n + 100)), Type: core.TypeMovie, Title: "Outside window"},
			},
		})
	}
	var batches []int
	base := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", LibraryID: frontend.LibraryMovies, Type: core.TypeMovie}}, nil
		},
		RowsFunc:                 func(context.Context, frontend.RowRequest) ([]frontend.Row, error) { return rows, nil },
		ReportRowInteractionFunc: peer.Report,
	}
	rowService, err := experience.NewRowsService(experience.RowServiceDeps{
		Source: base, Receipts: receipts,
		Active:     func(context.Context, *core.User) bool { return true },
		AllowRow:   func(context.Context, *core.User, frontend.Row) bool { return true },
		AllowEntry: func(context.Context, *core.User, frontend.RowEntry) bool { return true },
		Situation: func(context.Context, frontend.RowRequest) (core.HomeSituation, error) {
			return core.HomeSituation{}, nil
		},
		Visibility: experience.Visibility{
			GetTitle:   func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound },
			SectionFor: func(core.MediaType) (int, bool) { return 0, false },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	exp := creditTestExperience{
		Experience: base,
		issue: func(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
			return rowService.IssueRowReceipts(ctx, req, "jellyfin", rows)
		},
		issueDelivered: func(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
			batches = append(batches, len(rows))
			return rowService.IssueDeliveredRowReceipts(ctx, req, "jellyfin", rows)
		},
	}
	first, second := &frontend.Viewer{ID: 1}, &frontend.Viewer{ID: 2}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			if token == "second" {
				return second, nil
			}
			return first, nil
		}},
		Experience: exp,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	i := inst.(*instance)
	for n, token := range []string{"first", "second"} {
		work := &lifecycle.Activity{}
		request, stats := store.WithQueryStats(perftrace.WithBackgroundWork(ctx, work))
		stats.TrackAllStatements()
		r := httptest.NewRequest(http.MethodGet, "/Movies/Recommendations?categoryLimit=6&itemLimit=1", nil).WithContext(request)
		r.Header.Set("X-Emby-Token", token)
		r.Header.Set("X-Emby-Device-Id", "tv")
		r.Header.Set("X-Emby-Client", "Infuse")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		var categories []struct{ Items []json.RawMessage }
		if err := json.Unmarshal(w.Body.Bytes(), &categories); err != nil || w.Code != http.StatusOK || len(categories) != 6 {
			t.Fatalf("status=%d body=%s err=%v", w.Code, w.Body, err)
		}
		if idle := work.Idle(); idle != nil {
			select {
			case <-idle:
			case <-time.After(5 * time.Second):
				t.Fatal("recommendation delivery did not settle")
			}
		}
		viewerID := int64(n + 1)
		if len(batches) != n+1 || batches[n] != 6 || len(impressions[viewerID]) != 6 {
			t.Fatalf("viewer %d batches=%v impressions=%d", viewerID, batches, len(impressions[viewerID]))
		}
		for row, imp := range impressions[viewerID] {
			if len(categories[row].Items) != 1 || !slices.Equal(imp.Items, []core.RatingKey{core.MovieKey(int64(row + 1))}) || imp.ViewID != "1" || imp.Placement != "library" || imp.Surface != "jellyfin" || !imp.ObservedAt.Equal(now) {
				t.Fatalf("viewer %d category %d impression=%+v", viewerID, row, imp)
			}
		}
		if stats.Queries() == 0 || stats.Writes() != 0 {
			t.Fatalf("viewer %d queries=%d writes=%d statements=%+v", viewerID, stats.Queries(), stats.Writes(), stats.Statements())
		}
	}

	item := ids.RatingKeyGUID(core.MovieKey(1))
	handle := i.credits.receipt(first.ID, "tv", item)
	other := i.credits.receipt(second.ID, "tv", item)
	if handle == "" || other == "" || handle == other || i.credits.receipt(first.ID, "tv", ids.RatingKeyGUID(core.MovieKey(100))) != "" {
		t.Fatal("play credits were not scoped to the viewer and the delivered items")
	}
	report := frontend.RowInteraction{Viewer: first, Device: core.Device{ID: "tv"}, Protocol: "jellyfin", Handle: handle, Kind: frontend.RowImpression}
	if err := peer.Report(ctx, report); err != nil || len(impressions[first.ID]) != 6 {
		t.Fatalf("impression replay: %v, recorded %d", err, len(impressions[first.ID]))
	}
	report.Viewer = second
	if err := peer.Report(ctx, report); !errors.Is(err, frontend.ErrInteractionReceipt) {
		t.Fatalf("another viewer's impression: %v", err)
	}
	play := httptest.NewRequest(http.MethodPost, "/Sessions/Playing", nil).WithContext(ctx)
	play.Header.Set("X-Emby-Device-Id", "tv")
	i.creditPlay(play, first, item)
	i.creditPlay(play, first, item)
	report.Viewer, report.Kind = first, frontend.RowPlay
	if err := receipts.Report(ctx, report); err != nil {
		t.Fatalf("play replay on issuing node: %v", err)
	}
	generation++
	i.creditPlay(play, second, item)
	if i.credits.receipt(second.ID, "tv", item) != "" {
		t.Fatal("stale play credit was retained")
	}
	var exposures, plays int
	if err := db.QueryRowContext(ctx, `SELECT
		COUNT(CASE WHEN action='impression' THEN 1 END),
		COUNT(CASE WHEN action='play' THEN 1 END)
		FROM experience_receipt_token_claims`).Scan(&exposures, &plays); err != nil || exposures != 0 || plays != 1 {
		t.Fatalf("durable claims: impressions=%d plays=%d err=%v", exposures, plays, err)
	}
}

func TestHomePlaylistViewAdvertisesPlaylistCollectionType(t *testing.T) {
	for _, dialect := range []string{"jellyfin", "emby"} {
		t.Run(dialect, func(t *testing.T) {
			playlist := frontend.Playlist{Key: core.PlaylistKey(23), Title: "Favorites"}
			inst := mountDialect(t, dialect, frontendtest.Experience{RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
				return []frontend.Row{{
					ID: "home.playlists", Title: "Recent Playlists", Purpose: "playlist",
					Entries: []frontend.RowEntry{{Kind: frontend.RowEntryPlaylist, Playlist: &playlist}},
				}}, nil
			}})
			t.Cleanup(func() { _ = inst.Close(context.Background()) })
			read := func(path string, out any) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("X-Emby-Token", "grant")
				r.Header.Set("X-Emby-Device-Id", "playlist-test")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
				}
			}
			var views struct {
				Items []struct{ ID, Name, CollectionType string }
			}
			read("/UserViews", &views)
			if len(views.Items) != 1 || views.Items[0].Name != "Recent Playlists" || views.Items[0].CollectionType != "playlists" {
				t.Fatalf("views: %+v", views)
			}
			var latest []struct{ Type, Name string }
			read("/Items/Latest?ParentId="+views.Items[0].ID, &latest)
			if len(latest) != 1 || latest[0].Type != "Playlist" || latest[0].Name != playlist.Title {
				t.Fatalf("latest: %+v", latest)
			}
		})
	}
}

func TestPersonalHomeViewsAreStableRankedAndAttributed(t *testing.T) {
	played := map[frontend.RatingKey]bool{2: true}
	var interactionsMu sync.Mutex
	var interactions []frontend.RowInteraction
	snapshotInteractions := func() []frontend.RowInteraction {
		interactionsMu.Lock()
		defer interactionsMu.Unlock()
		return slices.Clone(interactions)
	}
	var hideSecond atomic.Bool
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}, {ID: "2", Name: "TV Shows", Type: "show"}}, nil
		},
		LibraryItemsFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.Page, error) {
			return frontend.Page{Items: []frontend.Title{{Key: 9, Type: "movie", Title: "Library order"}}, Total: 1}, nil
		},
		RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.Viewer == nil || req.Device.ID == "" || (req.Placement != frontend.PlacementHome && req.Placement != frontend.PlacementLibrary) {
				t.Fatalf("row request %+v", req)
			}
			first := frontend.Title{Key: 2, Type: "movie", Title: "Zebra"}
			second := frontend.Title{Key: 3, Type: "movie", Title: "Apple"}
			third := frontend.Title{Key: 4, Type: "show", Title: "Shown"}
			if req.Viewer.ID == 2 && hideSecond.Load() {
				second = frontend.Title{}
			}
			because := frontend.Row{ID: "home.because.dune", Title: "Because you watched Dune", Kind: "because-you-watched", Purpose: frontend.RowRecommendation, Handle: "because", Rank: 1, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &first}, {Kind: frontend.RowEntryTitle, Title: &second}}}
			trending := frontend.Row{ID: "home.trending", Title: "Trending", Kind: "trending", Purpose: frontend.RowRecommendation, Handle: "trend", Rank: 0, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &third}}}
			skipped := frontend.Row{ID: "home.continue", Title: "Continue Watching", Kind: "continue-watching", Purpose: frontend.RowContinue, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &second}}}
			if req.Placement == frontend.PlacementLibrary {
				switch req.ViewID {
				case "1":
					return []frontend.Row{because}, nil
				case "2":
					return []frontend.Row{trending}, nil
				default:
					return nil, frontend.ErrNotFound
				}
			}
			return []frontend.Row{trending, because, skipped}, nil
		},
		UserDataFunc: func(_ context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			out := map[frontend.RatingKey]frontend.WatchStatus{}
			for _, key := range keys {
				if played[key] {
					out[key] = frontend.WatchStatus{ViewCount: 1}
				}
			}
			return out, nil
		},
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != 3 {
				t.Fatalf("detail key %d", req.Key)
			}
			return frontend.ItemDetail{Title: frontend.Title{Key: 3, Type: "movie", Title: "Apple"}}, nil
		},
		ReportRowInteractionFunc: func(_ context.Context, interaction frontend.RowInteraction) error {
			interactionsMu.Lock()
			defer interactionsMu.Unlock()
			interactions = append(interactions, interaction)
			return nil
		},
	}
	viewer := func(id int64) frontend.Viewer { return frontend.Viewer{ID: id, Username: "ada"} }
	saved := map[string]json.RawMessage{}
	prefs := frontendtest.Preferences{
		GetFunc: func(_ context.Context, v *frontend.Viewer, client, key string) (json.RawMessage, error) {
			body, ok := saved[client+"\n"+key+"\n"+string(rune(v.ID))]
			if !ok {
				return nil, frontend.ErrPreferencesNotFound
			}
			return body, nil
		},
		PutFunc: func(_ context.Context, v *frontend.Viewer, client, key string, body json.RawMessage) error {
			saved[client+"\n"+key+"\n"+string(rune(v.ID))] = append(json.RawMessage(nil), body...)
			return nil
		},
	}
	mount := func(id int64, settings frontend.Settings) frontend.Instance {
		ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			v := viewer(id)
			return &v, nil
		}}
		inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, Preferences: prefs, Sessions: frontendtest.Sessions{}, Config: func() frontend.Settings { return settings }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		return inst
	}
	call := func(inst frontend.Instance, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", "living-room")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	owner := mount(1, nil)
	views := waitFor(t, func() *httptest.ResponseRecorder { return call(owner, http.MethodGet, "/UserViews", "") }, "Trending")
	var listed struct {
		Items            []map[string]any
		TotalRecordCount float64
	}
	if views.Code != 200 || json.Unmarshal(views.Body.Bytes(), &listed) != nil || len(listed.Items) != 4 || listed.TotalRecordCount != 4 {
		t.Fatal(views.Code, views.Body.String())
	}
	if listed.Items[0]["Name"] != "Trending" || listed.Items[1]["Name"] != "Because you watched Dune" || listed.Items[2]["Name"] != "Movies" {
		t.Fatal(listed.Items[0]["Name"], listed.Items[1]["Name"], listed.Items[2]["Name"])
	}
	if listed.Items[0]["CollectionType"] != "tvshows" || listed.Items[1]["CollectionType"] != "movies" || listed.Items[1]["Type"] != "CollectionFolder" {
		t.Fatal(listed.Items[0]["CollectionType"], listed.Items[1])
	}
	trendingID, _ := listed.Items[0]["Id"].(string)
	becauseID, _ := listed.Items[1]["Id"].(string)
	again := call(owner, http.MethodGet, "/UserViews", "")
	var listedAgain struct{ Items []map[string]any }
	if json.Unmarshal(again.Body.Bytes(), &listedAgain) != nil || listedAgain.Items[0]["Id"] != trendingID || listedAgain.Items[1]["Id"] != becauseID {
		t.Fatal("ids changed", again.Body.String())
	}
	wantBecause := personalViewNumber(1, "home.because.dune")
	gotBecause, err := ids.ParseGUID(ids.View, becauseID)
	if err != nil || gotBecause != wantBecause || !ids.PersonalView(gotBecause) {
		t.Fatal(gotBecause, wantBecause, err)
	}
	other := mount(7, nil)
	otherViews := waitFor(t, func() *httptest.ResponseRecorder { return call(other, http.MethodGet, "/UserViews", "") }, "Trending")
	var otherListed struct{ Items []map[string]any }
	if json.Unmarshal(otherViews.Body.Bytes(), &otherListed) != nil || otherListed.Items[0]["Id"] == trendingID {
		t.Fatal("viewer ids collided", otherViews.Body.String())
	}
	latest := call(owner, http.MethodGet, "/Items/Latest?ParentId="+becauseID+"&Limit=10", "")
	var latestItems []map[string]any
	if latest.Code != 200 || json.Unmarshal(latest.Body.Bytes(), &latestItems) != nil || len(latestItems) != 2 || latestItems[0]["Name"] != "Zebra" || latestItems[1]["Name"] != "Apple" {
		t.Fatal(latest.Code, latest.Body.String())
	}
	browse := call(owner, http.MethodGet, "/Items?ParentId="+becauseID+"&SortBy=SortName&SortOrder=Descending", "")
	var browsed struct{ Items []map[string]any }
	if browse.Code != 200 || json.Unmarshal(browse.Body.Bytes(), &browsed) != nil || len(browsed.Items) != 2 || browsed.Items[0]["Name"] != "Zebra" || browsed.Items[1]["Name"] != "Apple" {
		t.Fatal(browse.Code, browse.Body.String())
	}
	detail := call(owner, http.MethodGet, "/Items/"+browsed.Items[1]["Id"].(string), "")
	var item map[string]any
	if detail.Code != 200 || json.Unmarshal(detail.Body.Bytes(), &item) != nil || item["Name"] != "Apple" || item["Id"] != browsed.Items[1]["Id"] {
		t.Fatal(detail.Code, detail.Body.String())
	}
	folder := call(owner, http.MethodGet, "/Items/"+becauseID, "")
	var folderItem map[string]any
	if folder.Code != 200 || json.Unmarshal(folder.Body.Bytes(), &folderItem) != nil || folderItem["Name"] != "Because you watched Dune" || folderItem["ChildCount"] != float64(2) {
		t.Fatal(folder.Code, folder.Body.String())
	}
	owner.(*instance).flushBackground()
	sawImpression := false
	for _, interaction := range snapshotInteractions() {
		if interaction.Handle == "because" && interaction.Kind == frontend.RowImpression && interaction.Protocol == "jellyfin" {
			sawImpression = true
		}
	}
	playing := call(owner, http.MethodPost, "/Sessions/Playing", `{"PlaySessionId":"s","ItemId":"`+browsed.Items[1]["Id"].(string)+`"}`)
	if playing.Code != 204 {
		t.Fatal(playing.Code, playing.Body.String())
	}
	reported := snapshotInteractions()
	plays := func(events []frontend.RowInteraction) []frontend.RowInteraction {
		return slices.DeleteFunc(slices.Clone(events), func(event frontend.RowInteraction) bool {
			return event.Kind != frontend.RowPlay
		})
	}
	firstPlays := plays(reported)
	if !sawImpression || len(firstPlays) != 1 || firstPlays[0].Handle != "because" {
		t.Fatal(reported)
	}
	retry := call(owner, http.MethodPost, "/Sessions/Playing", `{"PlaySessionId":"s","ItemId":"`+browsed.Items[1]["Id"].(string)+`"}`)
	reported = snapshotInteractions()
	retriedPlays := plays(reported)
	if retry.Code != 204 || len(retriedPlays) != 2 || retriedPlays[1].Handle != firstPlays[0].Handle {
		t.Fatalf("retry did not report the same play receipt: %d %v", retry.Code, reported)
	}
	hideSecond.Store(true)
	restricted := mount(2, nil)
	// Another viewer's shelf id yields nothing: an empty list, the same as a
	// shelf of this viewer's that has since gone, never the other's titles.
	restrictedLatest := call(restricted, http.MethodGet, "/Items/Latest?ParentId="+becauseID, "")
	if restrictedLatest.Code != 200 || strings.TrimSpace(restrictedLatest.Body.String()) != "[]" {
		t.Fatal(restrictedLatest.Code, restrictedLatest.Body.String())
	}
	// Browsing an unknown or rotated-out personal view (a Swiftfin/Findroid
	// folder open) answers an empty page, never 404, like real Jellyfin.
	restrictedBrowseGone := call(restricted, http.MethodGet, "/Items?ParentId="+becauseID+"&SortBy=SortName", "")
	var goneItems struct{ Items []map[string]any }
	if restrictedBrowseGone.Code != 200 || json.Unmarshal(restrictedBrowseGone.Body.Bytes(), &goneItems) != nil || len(goneItems.Items) != 0 {
		t.Fatal(restrictedBrowseGone.Code, restrictedBrowseGone.Body.String())
	}
	ownLatest := waitFor(t, func() *httptest.ResponseRecorder { return call(restricted, http.MethodGet, "/UserViews", "") }, "Because you watched Dune")
	var restrictedViews struct{ Items []map[string]any }
	if json.Unmarshal(ownLatest.Body.Bytes(), &restrictedViews) != nil {
		t.Fatal(ownLatest.Body.String())
	}
	for _, view := range restrictedViews.Items {
		if view["Id"] == becauseID {
			t.Fatal("restricted viewer inherited another viewer's row id")
		}
	}
	restrictedBrowse := call(restricted, http.MethodGet, "/Items?ParentId="+restrictedViews.Items[1]["Id"].(string), "")
	var restrictedItems struct{ Items []map[string]any }
	if json.Unmarshal(restrictedBrowse.Body.Bytes(), &restrictedItems) != nil || len(restrictedItems.Items) != 1 || restrictedItems.Items[0]["Name"] != "Zebra" {
		t.Fatal(restrictedBrowse.Body.String())
	}
	prefsBody := waitFor(t, func() *httptest.ResponseRecorder {
		return call(owner, http.MethodGet, "/DisplayPreferences/usersettings?client=jellyfin-web", "")
	}, "latestmedia")
	var display map[string]any
	if prefsBody.Code != 200 || json.Unmarshal(prefsBody.Body.Bytes(), &display) != nil || display["CustomPrefs"].(map[string]any)["homesection0"] != "latestmedia" {
		t.Fatal(prefsBody.Code, prefsBody.Body.String())
	}
	if savedPrefs := call(owner, http.MethodPost, "/DisplayPreferences/usersettings?client=jellyfin-web", `{"CustomPrefs":{"homesection0":"resume"}}`); savedPrefs.Code != 204 {
		t.Fatal(savedPrefs.Code, savedPrefs.Body.String())
	}
	kept := call(owner, http.MethodGet, "/DisplayPreferences/usersettings?client=jellyfin-web", "")
	if json.Unmarshal(kept.Body.Bytes(), &display) != nil || display["CustomPrefs"].(map[string]any)["homesection0"] != "resume" || display["CustomPrefs"].(map[string]any)["homesection1"] != nil {
		t.Fatal(kept.Body.String())
	}
	userID, err := ids.GUID(ids.User, 1)
	if err != nil {
		t.Fatal(err)
	}
	viewerEight := mount(8, nil)
	var me *httptest.ResponseRecorder
	var user struct{ Configuration map[string]any }
	var order []any
	deadline := time.Now().Add(2 * time.Second)
	for {
		me = call(viewerEight, http.MethodGet, "/Users/Me", "")
		order = nil
		if me.Code == 200 && json.Unmarshal(me.Body.Bytes(), &user) == nil {
			order, _ = user.Configuration["OrderedViews"].([]any)
		}
		if len(order) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(me.Code, me.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if order[0] == "Movies" {
		t.Fatal(user.Configuration["OrderedViews"])
	}
	libraryID, err := ids.GUID(ids.View, 1)
	if err != nil {
		t.Fatal(err)
	}
	chosen := call(owner, http.MethodPost, "/Users/"+userID+"/Configuration", `{"OrderedViews":["`+libraryID+`"],"HidePlayedInLatest":false}`)
	if chosen.Code != 204 {
		t.Fatal(chosen.Code, chosen.Body.String())
	}
	after := call(owner, http.MethodGet, "/Users/Me", "")
	if json.Unmarshal(after.Body.Bytes(), &user) != nil || len(user.Configuration["OrderedViews"].([]any)) != 3 || user.Configuration["OrderedViews"].([]any)[0] != trendingID || user.Configuration["OrderedViews"].([]any)[1] != becauseID || user.Configuration["OrderedViews"].([]any)[2] != libraryID || user.Configuration["HidePlayedInLatest"] != false {
		t.Fatal(after.Body.String())
	}
	movies := call(owner, http.MethodGet, "/Movies/Recommendations", "")
	var categories []map[string]any
	if movies.Code != 200 || json.Unmarshal(movies.Body.Bytes(), &categories) != nil || len(categories) != 1 || categories[0]["RecommendationType"] != "SimilarToRecentlyPlayed" || categories[0]["BaselineItemName"] != "Dune" {
		t.Fatal(movies.Code, movies.Body.String())
	}
	shows := call(owner, http.MethodGet, "/Shows/Recommendations", "")
	if shows.Code != 200 || json.Unmarshal(shows.Body.Bytes(), &categories) != nil || len(categories) != 1 || categories[0]["RecommendationType"] != "SimilarToLikedItem" || categories[0]["Items"].([]any)[0].(map[string]any)["Name"] != "Shown" {
		t.Fatal(shows.Code, shows.Body.String())
	}
	if (Jellyfin{}).ValidateSettings(frontend.Settings{"homeRowCount": float64(4)}) == nil ||
		(Jellyfin{}).ValidateSettings(frontend.Settings{"homeRows": true}) == nil ||
		(Emby{}).ValidateSettings(frontend.Settings{"homeRowKinds": []any{"trending"}}) == nil {
		t.Fatal("retired Home settings accepted")
	}
}

func TestPersonalViewIDsDoNotCollideWithLibraries(t *testing.T) {
	for _, library := range []int64{0, 1, 2, 42, 1 << 20} {
		if ids.PersonalView(library) {
			t.Fatal(library)
		}
	}
	a := personalViewNumber(1, "home.trending")
	b := personalViewNumber(1, "home.trending")
	c := personalViewNumber(2, "home.trending")
	d := personalViewNumber(1, "home.because.dune")
	if a != b || a == c || a == d || !ids.PersonalView(a) || !ids.PersonalView(c) {
		t.Fatal(a, b, c, d)
	}
}

func TestNowAvailableLibraryKeepsRecommendationsOrder(t *testing.T) {
	title := func(key frontend.RatingKey) []frontend.RowEntry {
		item := frontend.Title{Key: key, Type: "movie", Title: "Movie"}
		return []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &item}}
	}
	rows := []frontend.Row{
		{ID: "watchlist.saved.available", Title: "Now available", Purpose: frontend.RowWatchlist, Entries: title(1)},
		{ID: "home.trending", Title: "Trending", Purpose: frontend.RowRecommendation, Entries: title(2)},
		{ID: "home.because", Title: "Because you watched", Purpose: frontend.RowRecommendation, Entries: title(3)},
	}

	got := shelvesFromRows(&frontend.Viewer{ID: 7}, rows, frontend.PlacementHome, "")
	ids := make([]string, len(got))
	for n := range got {
		ids[n] = got[n].row.ID
	}
	if !slices.Equal(ids, []string{"watchlist.saved.available", "home.trending", "home.because"}) {
		t.Fatalf("projected order = %v, want [watchlist.saved.available home.trending home.because]", ids)
	}
}

func waitFor(t *testing.T, call func() *httptest.ResponseRecorder, needle string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last *httptest.ResponseRecorder
	for {
		last = call()
		if last.Code == 200 && strings.Contains(last.Body.String(), needle) {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing %s: %d %s", needle, last.Code, last.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUserProfileDoesNotWaitForRows(t *testing.T) {
	block := make(chan struct{})
	var closeOnce sync.Once
	unblock := func() { closeOnce.Do(func() { close(block) }) }
	t.Cleanup(unblock)
	title := frontend.Title{Key: 4, Type: "show", Title: "Shown"}
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			<-block
			return []frontend.Row{{ID: "home.trending", Title: "Trending", Kind: "trending", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &title}}}}, nil
		},
	}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		v := frontend.Viewer{ID: 1, Username: "ada"}
		return &v, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", "living-room")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call("/Users/Me") }()
	timeout := time.After(5 * time.Second)
	for range 1 {
		select {
		case w := <-done:
			if w.Code != 200 || strings.Contains(w.Body.String(), "Trending") {
				t.Fatalf("cold list did row work: %d %s", w.Code, w.Body.String())
			}
		case <-timeout:
			t.Fatal("user list waited on personalized rows")
		}
	}
	unblock()
	warm := waitFor(t, func() *httptest.ResponseRecorder { return call("/UserViews") }, "Trending")
	if warm.Code != 200 {
		t.Fatal(warm.Code)
	}
}

type savedHomeStore struct {
	body []byte
}

func (s savedHomeStore) LoadPersonalHome(context.Context, string, int64, string) ([]byte, error) {
	return append([]byte(nil), s.body...), nil
}
func (s savedHomeStore) SavePersonalHome(context.Context, string, int64, string, []byte) error {
	return nil
}
func (s savedHomeStore) PersonalHomeViewers(context.Context) ([]frontend.Viewer, error) {
	return []frontend.Viewer{{ID: 1, Username: "ada"}}, nil
}

func TestUserProfileCanUseSavedShelfOrder(t *testing.T) {
	block := make(chan struct{})
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			<-block
			return nil, context.Canceled
		},
	}
	body, err := json.Marshal([]storedPersonalShelf{{Number: 1, WireID: "saved-shelf", Name: "Your 2025 in Review", Kind: "movies", Count: 4}})
	if err != nil {
		t.Fatal(err)
	}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		v := frontend.Viewer{ID: 1, Username: "ada"}
		return &v, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: ident, Experience: exp, Sessions: frontendtest.Sessions{}, PersonalHomes: savedHomeStore{body: body},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(block) })
	raw, ok := inst.(*instance)
	if !ok {
		t.Fatal("instance type")
	}
	raw.PreparePersonalHomes(context.Background())
	for _, platform := range []string{"Web", "Android TV"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/Users/Me", nil)
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", platform)
		r.Header.Set("X-Emby-Client", "Jellyfin")
		r.Header.Set("X-Emby-Device-Name", platform)
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "saved-shelf") {
			t.Fatalf("%s: %d %s", platform, w.Code, w.Body.String())
		}
	}
}

func TestPersonalLatestSharesOneHomeLoad(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	title := frontend.Title{Key: 3, Type: "movie", Title: "Apple"}
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			calls.Add(1)
			once.Do(func() { close(started) })
			<-release
			return []frontend.Row{{ID: "home.trending", Title: "Trending", Kind: "trending", Purpose: frontend.RowRecommendation, Handle: "trend", Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &title}}}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		v := frontend.Viewer{ID: 1, Username: "ada"}
		return &v, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := ids.GUID(ids.View, personalViewNumber(1, "home.trending"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	for n := 0; n < 2; n++ {
		go func(n int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/Items/Latest?ParentId="+parent+"&Limit=10", nil)
			r.Header.Set("X-Emby-Token", "grant")
			r.Header.Set("X-Emby-Device-Id", "living-room")
			inst.Handler().ServeHTTP(w, r)
			codes[n] = w.Code
		}(n)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("home load did not start")
	}
	close(release)
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 || calls.Load() != 1 {
		t.Fatalf("codes %v rows %d", codes, calls.Load())
	}
}

func TestPersonalHomePublishesAllCompatibleRowsInDesignerOrder(t *testing.T) {
	shown := frontend.Title{Key: 4, Type: "movie", Title: "Shown"}
	want := []string{"Trending", "Popular", "Hidden Gems", "Staff Picks"}
	for n := 1; n <= 13; n++ {
		want = append(want, fmt.Sprintf("Designer row %d", n))
	}
	want = append(want, "Movies")
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			rows := []frontend.Row{
				{ID: "home.trending", Title: "Trending", Kind: "trending", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}},
				{ID: "home.popular", Title: "Popular", Kind: "trending", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}},
				{ID: "home.gems", Title: "Hidden Gems", Kind: "hidden-gems", Purpose: frontend.RowRecommendation, Layout: frontend.RowLayout{Always: true}, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}},
				{ID: "collection.c1", Title: "Staff Picks", Kind: "collection:c1", Purpose: frontend.RowCollection, Layout: frontend.RowLayout{Always: true}, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}},
				{ID: "home.continue", Title: "Resume", Purpose: frontend.RowContinue, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}},
				{ID: "home.upnext", Title: "Next up", Purpose: frontend.RowNextUp, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}},
			}
			for n, name := range want[4 : len(want)-1] {
				rows = append(rows, frontend.Row{ID: fmt.Sprintf("home.designer.%d", n), Title: name, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &shown}}})
			}
			return rows, nil
		},
	}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		v := frontend.Viewer{ID: 1, Username: "ada"}
		return &v, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:   ident,
		Experience: exp,
		Sessions:   frontendtest.Sessions{},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := waitFor(t, func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/UserViews", nil)
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", "living-room")
		inst.Handler().ServeHTTP(rec, r)
		return rec
	}, "Staff Picks")
	var views struct{ Items []struct{ Name string } }
	if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, view := range views.Items {
		names = append(names, view.Name)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("views in Designer order: %v", names)
	}
}

type testDesignerHome struct{ frontend.ProfileRowPages }

func (testDesignerHome) ViewerHomeLayoutStamp() string { return "saved" }

func TestSavedDesignerHomeProjectsActivityInOrder(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	movie := frontend.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "A movie"}
	rows := []frontend.Row{
		{ID: "home.trending", Title: "Trending Today", Items: []frontend.Title{movie}},
		{ID: "home.continue", Title: "Continue Watching", Purpose: frontend.RowContinue, Items: []frontend.Title{movie}, Layout: frontend.RowLayout{Present: core.RowPresentation{RowID: "resume"}}},
		{ID: "home.popular", Title: "Top 250 Movies", Items: []frontend.Title{movie}},
	}
	exp := subsetLatestExperience{Experience: frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: core.TypeMovie}}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) { return rows, nil },
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return nil, nil
		},
	}, latest: map[string][]frontend.LatestItem{"1": {{Title: movie}}}}
	host := frontend.Host{Experience: exp, ProfileRowPages: testDesignerHome{}, Identity: frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil },
	}}
	userID, _ := ids.GUID(ids.User, viewer.ID)
	movieView, _ := ids.GUID(ids.View, 1)
	want := []string{"Trending Today", "Top 250 Movies", "Movies"}
	for _, surface := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		t.Run(string(surface.Describe().ID), func(t *testing.T) {
			inst, err := surface.Mount(t.Context(), host)
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(context.Background())
			get := func(path, client string, dst any) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("X-Emby-Token", "grant")
				r.Header.Set("X-Emby-Device-Id", "tv")
				r.Header.Set("X-Emby-Client", client)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dst) != nil {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body)
				}
			}
			var views struct{ Items []struct{ ID, Name string } }
			get("/Users/"+userID+"/Views", "Infuse-Direct", &views)
			var names, order []string
			for _, view := range views.Items {
				names = append(names, view.Name)
				order = append(order, view.ID)
			}
			if !slices.Equal(names, want) {
				t.Fatalf("views = %v, want %v", names, want)
			}
			var user struct {
				Configuration struct{ OrderedViews, LatestItemsExcludes, MyMediaExcludes []string }
			}
			get("/Users/"+userID, "Infuse-Direct", &user)
			if !slices.Equal(user.Configuration.OrderedViews, order) || !slices.Equal(user.Configuration.LatestItemsExcludes, []string{movieView}) {
				t.Errorf("home configuration = %+v, want order %v and excludes %s", user.Configuration, order, movieView)
			}
			if !slices.Equal(user.Configuration.MyMediaExcludes, order[:2]) {
				t.Errorf("My Media excludes = %v, want only Home rows %v", user.Configuration.MyMediaExcludes, order[:2])
			}
			latestPath := "/Items/Latest?userId=" + userID + "&parentId="
			var latest []struct{ Name string }
			get(latestPath+views.Items[0].ID, "Infuse-Direct", &latest)
			if len(latest) != 1 || latest[0].Name != movie.Title {
				t.Errorf("Trending Today Latest = %v", latest)
			}
			get(latestPath+movieView, "Infuse-Direct", &latest)
			if len(latest) != 0 {
				t.Errorf("Infuse library Latest = %v, want empty", latest)
			}
			get(latestPath+movieView, "Emby Web", &latest)
			if len(latest) != 1 || latest[0].Name != movie.Title {
				t.Errorf("library Latest = %v, want %s", latest, movie.Title)
			}
			if surface.Describe().ID == "emby" {
				var sections struct {
					Items []struct{ CollectionID, SectionType string }
				}
				get("/Users/"+userID+"/HomeSections", "Emby Web", &sections)
				var sectionOrder []string
				for _, section := range sections.Items {
					key := section.SectionType
					if key == "LatestMedia" {
						key = section.CollectionID
					}
					sectionOrder = append(sectionOrder, key)
				}
				wantSections := []string{order[0], "Resume", order[1], "SmallLibraryTiles"}
				if !slices.Equal(sectionOrder, wantSections) {
					t.Errorf("Emby HomeSections = %v, want %v", sectionOrder, wantSections)
				}
			}
		})
	}
}
