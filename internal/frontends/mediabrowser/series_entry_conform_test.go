package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type seriesEntryExperience struct {
	collageExperience
	latest frontend.LatestItem
}

func (e *seriesEntryExperience) LatestAdded(context.Context, *frontend.Viewer, frontend.Device, string, int) ([]frontend.LatestItem, error) {
	return []frontend.LatestItem{e.latest}, nil
}

func (*seriesEntryExperience) Resume(context.Context, *frontend.Viewer, frontend.Device, string, []frontend.MediaType, int, int, bool) (frontend.ActivityPage, error) {
	return frontend.ActivityPage{}, frontend.ErrNotAvailable
}

// #1125: all three Android TV entry cards open the same detail and rows.
// The library collage can become available between requests.
func TestJellyfinSeriesEntryConformance(t *testing.T) {
	viewID, err := ids.GUID(ids.View, 2)
	if err != nil {
		t.Fatal(err)
	}
	show := frontend.Title{Key: core.ShowKey(42), Type: "show", Title: "Series", ChildCount: 1}
	season := frontend.Title{Key: core.SeasonKey(42, 1), Type: "season", Title: "Season 1", ShowKey: show.Key, ParentKey: show.Key, Season: 1}
	episode := frontend.Title{Key: core.EpisodeKey(42, 1, 1), Type: "episode", Title: "Episode 1", ShowKey: show.Key, ParentKey: season.Key, Season: 1, Episode: 1}
	second := frontend.Title{Key: core.EpisodeKey(42, 1, 2), Type: "episode", Title: "Episode 2", ShowKey: show.Key, ParentKey: season.Key, Season: 1, Episode: 2}
	upcoming := frontend.Title{Key: core.EpisodeKey(42, 1, 3), Type: "episode", Title: "Episode 3", ShowKey: show.Key, ParentKey: season.Key, Season: 1, Episode: 3, Released: time.Now().AddDate(0, 0, 3)}
	similar := frontend.Title{Key: core.ShowKey(43), Type: "show", Title: "Related series"}
	page := frontend.Page{Items: []frontend.Title{show}, Total: 1}
	added := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	exp := &seriesEntryExperience{latest: frontend.LatestItem{Title: show, AddedAt: &added}}
	exp.Experience = frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "2", LibraryID: core.LibraryShows, Name: "TV Shows", Type: core.TypeShow}}, nil
		},
		LibraryItemsFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.Page, error) {
			return page, nil
		},
		SearchFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.SearchPage, error) {
			return frontend.SearchPage{Page: page}, nil
		},
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			switch req.Key {
			case show.Key:
				return frontend.ItemDetail{Title: show}, nil
			case season.Key:
				return frontend.ItemDetail{Title: season}, nil
			case episode.Key:
				return frontend.ItemDetail{Title: episode}, nil
			default:
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
		},
		ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, error) {
			if key == season.Key && q.Offset == 1 {
				return frontend.Page{Items: []frontend.Title{second}, Total: 2}, nil
			}
			if key != show.Key {
				return frontend.Page{}, nil
			}
			if len(q.Filter.ReleasedFilters) != 0 {
				return frontend.Page{Items: []frontend.Title{upcoming}, Total: 1}, nil
			}
			if q.Recursive {
				return frontend.Page{Items: []frontend.Title{episode, second}, Total: 2}, nil
			}
			return frontend.Page{Items: []frontend.Title{season}, Total: 1}, nil
		},
		SimilarFunc: func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey, frontend.ItemQuery) (frontend.SearchPage, error) {
			return frontend.SearchPage{Page: frontend.Page{Items: []frontend.Title{similar}, Total: 1}}, nil
		},
	}
	inst, err := (Jellyfin{MachineID: "series-entry"}).Mount(t.Context(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		Experience: exp, ImageGrants: &collageGrantFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })

	get := func(t *testing.T, path string, dst any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", `MediaBrowser Client="Jellyfin for Android TV", DeviceId="tv", Version="0.20.2", Token="grant"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dst) != nil {
			t.Fatalf("%s: HTTP %d %s", path, w.Code, w.Body.String())
		}
	}
	showID := ids.RatingKeyGUID(show.Key)
	seasonID := ids.RatingKeyGUID(season.Key)
	// The 0.20.2 client repeats Fields on its detail rows and follows
	// Next Up with a season list starting immediately after that episode.
	const detailRowFields = "CanDelete ChannelInfo Chapters ChildCount CumulativeRunTimeTicks " +
		"DateCreated DisplayPreferencesId Genres ItemCounts MediaSourceCount MediaSources " +
		"MediaStreams Overview Path PrimaryImageAspectRatio Taglines Trickplay"
	rowFields := url.Values{"fields": strings.Fields(detailRowFields)}.Encode()
	checkItem := func(t *testing.T, item map[string]any, id, kind, parent string, artwork bool) {
		t.Helper()
		state, hasState := item["UserData"].(map[string]any)
		_, hasImages := item["ImageTags"].(map[string]any)
		if item["Id"] != id || item["Type"] != kind || item["ParentId"] != parent || !hasImages ||
			!hasState || state["ItemId"] != id || state["Key"] == nil || state["Played"] != false || state["PlaybackPositionTicks"] != float64(0) {
			t.Fatalf("invalid %s shape: %v", kind, item)
		}
		if kind == "Season" || kind == "Episode" {
			if item["SeriesId"] != showID {
				t.Fatalf("%s SeriesId = %v, want %s", kind, item["SeriesId"], showID)
			}
		}
		if kind == "Episode" && item["SeasonId"] != seasonID {
			t.Fatalf("Episode SeasonId = %v, want %s", item["SeasonId"], seasonID)
		}
		tag, hasTag := item["ParentPrimaryImageTag"]
		imageID, hasID := item["ParentPrimaryImageItemId"]
		if !hasTag || !hasID || artwork && (tag != "collage-secret" || imageID != parent) || !artwork && (tag != nil || imageID != nil) {
			t.Fatalf("invalid %s parent artwork: id=%v (present=%t), tag=%v (present=%t)", kind, imageID, hasID, tag, hasTag)
		}
	}

	type rowResult struct {
		Items            []map[string]any
		TotalRecordCount *int
		StartIndex       *int
	}
	var libraryDetail map[string]any
	libraryRows := map[string]rowResult{}
	for _, entry := range []struct {
		name, path string
		latest     bool
		artwork    bool
	}{
		{"library", "/Items?ParentId=" + viewID + "&Recursive=true&IncludeItemTypes=Series", false, true},
		{"recently added", "/Items/Latest?ParentId=" + viewID + "&GroupItems=true", true, false},
		{"search", "/Items?SearchTerm=Series&Recursive=true&IncludeItemTypes=Series", false, false},
	} {
		t.Run(entry.name, func(t *testing.T) {
			exp.image = frontend.Image{}
			if entry.artwork {
				ref := frontend.LibraryCollagePrefix + strings.Repeat("ab", 32)
				exp.image = frontend.Image{Kind: frontend.ImagePoster, Path: ref, Tag: ref, Subject: viewID}
			}
			var cards struct{ Items []map[string]any }
			if entry.latest {
				get(t, entry.path, &cards.Items)
			} else {
				get(t, entry.path, &cards)
			}
			if len(cards.Items) != 1 {
				t.Fatalf("expected one series card, got %v", cards.Items)
			}
			card := cards.Items[0]
			checkItem(t, card, showID, "Series", viewID, entry.artwork)
			if entry.latest && card["DateCreated"] != wireTime(added) {
				t.Fatalf("Recently Added date = %v", card["DateCreated"])
			}
			id := card["Id"].(string)
			var detail map[string]any
			get(t, "/Items/"+id, &detail)
			checkItem(t, detail, showID, "Series", viewID, entry.artwork)
			detail["ParentPrimaryImageTag"], detail["ParentPrimaryImageItemId"] = nil, nil
			if libraryDetail == nil {
				libraryDetail = detail
			} else if !reflect.DeepEqual(libraryDetail, detail) {
				t.Fatalf("series detail differs from the library entry: %v vs %v", detail, libraryDetail)
			}
			for _, row := range []struct {
				path, id, kind, parent string
				total, offset          int
				artwork                bool
			}{
				{"/Shows/NextUp?seriesId=" + id + "&enableTotalRecordCount=true&enableResumable=true&enableRewatching=false&" + rowFields, ids.RatingKeyGUID(episode.Key), "Episode", seasonID, 1, 0, false},
				{"/Shows/" + id + "/Seasons?" + rowFields, seasonID, "Season", showID, 1, 0, false},
				{"/Shows/Upcoming?parentId=" + id + "&" + rowFields, ids.RatingKeyGUID(upcoming.Key), "Episode", seasonID, 1, 0, false},
				{"/Items/" + id + "/Similar?limit=20&" + rowFields, ids.RatingKeyGUID(similar.Key), "Series", viewID, 1, 0, entry.artwork},
				{"/Items?startIndex=1&parentId=" + seasonID + "&enableTotalRecordCount=true&enableImages=true", ids.RatingKeyGUID(second.Key), "Episode", seasonID, 2, 1, false},
			} {
				var body rowResult
				get(t, row.path, &body)
				if len(body.Items) != 1 || body.TotalRecordCount == nil || *body.TotalRecordCount != row.total ||
					body.StartIndex == nil || *body.StartIndex != row.offset {
					t.Fatalf("%s: expected one item out of %d at offset %d, got %+v", row.path, row.total, row.offset, body)
				}
				item := body.Items[0]
				checkItem(t, item, row.id, row.kind, row.parent, row.artwork)
				item["ParentPrimaryImageTag"], item["ParentPrimaryImageItemId"] = nil, nil
				if reference, ok := libraryRows[row.path]; !ok {
					libraryRows[row.path] = body
				} else if !reflect.DeepEqual(reference, body) {
					t.Fatalf("%s: row differs from the library entry: %v vs %v", row.path, body.Items, reference.Items)
				}
			}
			for _, suffix := range []string{"/SpecialFeatures", "/LocalTrailers"} {
				var extras []json.RawMessage
				get(t, "/Items/"+id+suffix, &extras)
				if extras == nil || len(extras) != 0 {
					t.Fatalf("%s: expected an empty array, got %v", suffix, extras)
				}
			}
		})
	}
}
