package silo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/conform/openapi/spectest"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type fakeArtworkExperience = frontendtest.Experience
type relatedArtworkExperience struct {
	fakeArtworkExperience
	related func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) (frontend.RelatedArtwork, error)
}

func (e relatedArtworkExperience) RelatedArtwork(ctx context.Context, viewer *frontend.Viewer, dev frontend.Device, key frontend.RatingKey) (frontend.RelatedArtwork, error) {
	return e.related(ctx, viewer, dev, key)
}

func TestHomeOnNowUsesGuideChannels(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	exp := frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{{
				ID: "live", Title: "On Now", Purpose: frontend.RowLive,
				Entries: []frontend.RowEntry{{Kind: frontend.RowEntryLiveChannel, LiveChannel: &frontend.RowLiveChannel{
					ID: "news", Number: "2", Name: "News",
					Current: &frontend.RowProgramme{ID: "p", Title: "Evening News", Start: start, End: start.Add(time.Hour)},
				}}},
			}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/home/sections?timezone=Europe/Paris", nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"section_type":"live"`) || !strings.Contains(w.Body.String(), `"title":"On Now"`) || !strings.Contains(w.Body.String(), `"title":"News"`) || !strings.Contains(w.Body.String(), `"overview":"Evening News · 13:00–14:00"`) || strings.Contains(w.Body.String(), `"title":"2 News"`) || !strings.Contains(w.Body.String(), `"item_source":"live"`) {
		t.Fatalf("on now %d %s", w.Code, w.Body.String())
	}
	id, err := ids.StringGUID(ids.Channel, "news")
	if err != nil || !strings.Contains(w.Body.String(), id) {
		t.Fatal(err, id, w.Body.String())
	}
}

func TestHomeNextUpReportsActualSource(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	next := frontend.Title{Key: 1000000000000001, Type: "episode", Title: "Next episode"}
	exp := frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{{ID: "next", Purpose: frontend.RowNextUp, Items: []frontend.Title{next}}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/home/sections", nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("next-up response: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Sections []struct {
			ID          string `json:"id"`
			SectionType string `json:"section_type"`
			Items       []struct {
				ItemSource string `json:"item_source"`
			} `json:"items"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode next-up response: %v", err)
	}
	if len(body.Sections) != 1 || body.Sections[0].ID != "next" {
		t.Fatalf("expected the next-up section: %s", w.Body.String())
	}
	section := body.Sections[0]
	if section.SectionType != "next_up" {
		t.Errorf("next-up section type = %q, want next_up", section.SectionType)
	}
	if len(section.Items) != 1 || section.Items[0].ItemSource != "next_up" {
		t.Errorf("expected a next-up item with source next_up: %s", w.Body.String())
	}
}

func TestTitleDTOReportsKnownMetadata(t *testing.T) {
	released := time.Date(2020, 2, 3, 0, 0, 0, 0, time.UTC)
	item := titleDTO(frontend.Title{Key: 1000000000000001, Type: "movie", Title: "Example", Language: "fr", ContentRating: "PG", Released: released}, frontend.WatchStatus{IsNotInterested: true})
	if item["original_language"] != "fr" || item["content_rating"] != "PG" || item["release_date"] != "2020-02-03" {
		t.Fatalf("metadata: %+v", item)
	}
	if state := item["user_state"].(map[string]any); state["not_interested"] != true {
		t.Fatalf("state: %+v", state)
	}
	unknown := titleDTO(frontend.Title{Key: 1000000000000002, Type: "movie", Title: "Unknown"}, frontend.WatchStatus{})
	if _, ok := unknown["added_at"]; ok {
		t.Fatal("invented added time")
	}
}

func TestCreditPortraitUsesTitleBoundGrant(t *testing.T) {
	key := frontend.RatingKey(1000000000000001)
	var issued frontend.ImageGrantRequest
	i := &instance{host: frontend.Host{ImageGrants: frontendtest.ImageGrants{IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
		issued = req
		return "opaque-grant", nil
	}}}}
	r := httptest.NewRequest("GET", "/api/v2/catalog/items/x", nil)
	r.Header.Set("X-Silo-Device-Id", "tv")
	d := frontend.ItemDetail{Title: frontend.Title{Key: key}, ImagesAuthoritative: true, Images: []frontend.Image{{Kind: frontend.ImagePerson, Subject: "tmdb:12", Path: "/private", ThumbHash: "AQID"}}}
	got := i.creditPortraits(r, &frontend.Viewer{ID: 7}, "account-token", d)
	if got[12].url != "/api/v2/images/opaque-grant" || got[12].thumbHash != "AQID" || issued.Item != key || issued.Credential != "account-token" || strings.Contains(got[12].url, "account-token") {
		t.Fatalf("portrait grant: %v %+v", got, issued)
	}
	d.ImagesAuthoritative = false
	if len(i.creditPortraits(r, &frontend.Viewer{ID: 7}, "account-token", d)) != 0 {
		t.Fatal("issued portrait for non-authoritative artwork")
	}
}

func TestArtworkThumbhashMatchesGrantedImage(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := frontend.RatingKey(1000000000000001)
	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		if req.Viewer != viewer || req.Key != key {
			return frontend.ItemDetail{}, errors.New("unauthorized")
		}
		return frontend.ItemDetail{ImagesAuthoritative: true, Images: []frontend.Image{
			{Kind: "poster", Path: "/first"},
			{Kind: "poster", Path: "/second", ThumbHash: "second-hash"},
			{Kind: "backdrop", Path: "/backdrop", ThumbHash: "AQID"},
		}}, nil
	}}
	grants := frontendtest.ImageGrants{IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
		return strings.TrimPrefix(req.Image.Path, "/"), nil
	}}
	i := &instance{host: frontend.Host{Experience: exp, ImageGrants: grants}}
	out := map[string]any{}
	i.artwork(httptest.NewRequest("GET", "/", nil), viewer, "token", key, out)
	if out["poster_url"] != "/api/v2/images/first" || out["backdrop_url"] != "/api/v2/images/backdrop?w=1920" || out["backdrop_thumbhash"] != "AQID" {
		t.Fatalf("artwork: %+v", out)
	}
	if _, ok := out["poster_thumbhash"]; ok {
		t.Fatalf("used hash from a different poster: %+v", out)
	}
}

func TestRelatedArtworkUsesAuthorizedOwnerGrants(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	const episode, season, series frontend.RatingKey = 10, 20, 30
	allowed, authoritative := true, true
	exp := relatedArtworkExperience{fakeArtworkExperience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		if req.Viewer != viewer || req.Key != episode {
			return frontend.ItemDetail{}, errors.New("unauthorized")
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: episode, Type: "episode"}}, nil
	}}, related: func(_ context.Context, v *frontend.Viewer, d frontend.Device, key frontend.RatingKey) (frontend.RelatedArtwork, error) {
		if !allowed || v != viewer || d.ID != "tv" || key != episode {
			return frontend.RelatedArtwork{}, errors.New("unauthorized")
		}
		return frontend.RelatedArtwork{PeopleAuthoritative: true, People: []frontend.Image{{Kind: frontend.ImagePerson, Subject: "tmdb:12", Path: "/person", ThumbHash: "person-hash"}},
			Season: &frontend.ArtworkOwner{Item: season, Authoritative: authoritative, Images: []frontend.Image{{Kind: "poster", Path: "/season", ThumbHash: "season-hash"}}},
			Series: &frontend.ArtworkOwner{Item: series, Authoritative: authoritative, Images: []frontend.Image{{Kind: "poster", Path: "/series", ThumbHash: "series-hash"}, {Kind: "backdrop", Path: "/backdrop"}}}}, nil
	}}
	var owners []frontend.RatingKey
	grants := frontendtest.ImageGrants{IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
		owners = append(owners, req.Item)
		return strings.TrimPrefix(req.Image.Path, "/"), nil
	}}
	i := &instance{host: frontend.Host{Experience: exp, ImageGrants: grants}}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Silo-Device-Id", "tv")
	out := map[string]any{}
	i.artwork(r, viewer, "credential", episode, out)
	if out["season_poster_url"] != "/api/v2/images/season" || out["season_poster_thumbhash"] != "season-hash" || out["series_poster_thumbhash"] != "series-hash" || out["series_backdrop_url"] != "/api/v2/images/backdrop?w=1920" {
		t.Fatalf("parent artwork: %+v", out)
	}
	if _, ok := out["series_backdrop_thumbhash"]; ok {
		t.Fatal("invented cold hash")
	}
	if len(owners) != 3 || owners[0] != season || owners[1] != series || owners[2] != series {
		t.Fatalf("wrong grant owners: %+v", owners)
	}
	portraits := i.creditPortraits(r, viewer, "credential", frontend.ItemDetail{Title: frontend.Title{Key: episode}})
	if portraits[12].url != "/api/v2/images/person" || portraits[12].thumbHash != "person-hash" || owners[len(owners)-1] != episode {
		t.Fatalf("person grant: %+v owners=%+v", portraits, owners)
	}
	authoritative = false
	out = map[string]any{}
	i.artwork(r, viewer, "credential", episode, out)
	if len(out) != 0 {
		t.Fatalf("incomplete parent art exposed: %+v", out)
	}
	allowed = false
	out = map[string]any{}
	i.artwork(r, viewer, "credential", episode, out)
	if len(out) != 0 {
		t.Fatalf("unauthorized parent art exposed: %+v", out)
	}
}

func TestRecentlyAddedHomeRowKeepsLibrarySectionType(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	key := frontend.RatingKey(1000000000000001)
	exp := frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{{ID: "library.recent.1", Purpose: frontend.RowRecentlyAdded, Title: "Recently Added Movies", Items: []frontend.Title{{Key: key, Type: "movie", Title: "Visible"}}}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/home/sections", nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"section_type":"recently_added"`) || !strings.Contains(w.Body.String(), `"title":"Visible"`) {
		t.Fatalf("recent row: %d %s", w.Code, w.Body.String())
	}
}

type pageImageSigner struct {
	frontendtest.ImageGrants
	sign func(context.Context, frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error)
}

func (s pageImageSigner) SignPage(ctx context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
	return s.sign(ctx, req)
}

func TestHomeSectionItemsIncludeArtwork(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	key := frontend.RatingKey(1000000000000001)
	// The stored row title has no poster fields. Home still has to paint the
	// artwork identity the page signer authorizes.
	title := frontend.Title{Key: key, Type: "movie", Title: "Silo"}
	exp := frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{{ID: "home.trending", Title: "Trending", Purpose: frontend.RowRecommendation, Items: []frontend.Title{title}}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	var signed []frontend.RatingKey
	grants := pageImageSigner{
		ImageGrants: frontendtest.ImageGrants{IssueFunc: func(context.Context, frontend.ImageGrantRequest) (string, error) {
			t.Fatal("home cards must sign the page, not issue the stored path")
			return "", errors.New("stored path")
		}},
		sign: func(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
			if len(req.Titles) != 1 || req.Titles[0].Key != key {
				t.Fatalf("signed titles: %+v", req.Titles)
			}
			signed = append(signed, req.Titles[0].Key)
			return []frontend.ImageBatchItem{{Item: key, Authoritative: true, Images: []frontend.GrantedImage{
				{Image: frontend.Image{Kind: frontend.ImagePoster, Path: "ref-poster"}, Secret: "poster-token"},
				{Image: frontend.Image{Kind: frontend.ImageBackdrop, Path: "ref-backdrop"}, Secret: "backdrop-token"},
				{Image: frontend.Image{Kind: frontend.ImageLogo, Path: "ref-logo"}, Secret: "logo-token"},
			}}}, nil
		},
	}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp, ImageGrants: grants}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"/silo", "", "/silo"} {
		r := httptest.NewRequest("GET", prefix+"/api/v2/home/sections", nil)
		r.Header.Set("Authorization", "Bearer grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, `"poster_url":"`+prefix+`/api/v2/images/poster-token"`) || !strings.Contains(body, `"backdrop_url":"`+prefix+`/api/v2/images/backdrop-token?w=1920"`) || !strings.Contains(body, `"logo_url":"`+prefix+`/api/v2/images/logo-token"`) {
			t.Fatalf("home artwork at %q: %d %s", prefix, w.Code, body)
		}
	}
	if len(signed) != 2 {
		t.Fatalf("signed %d pages", len(signed))
	}
}

func TestStoredCardGrantUsesArtworkIdentity(t *testing.T) {
	key := frontend.RatingKey(1000000000000001)
	var paths []string
	i := &instance{host: frontend.Host{
		Experience: frontendtest.Experience{ItemArtworkFunc: func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) ([]frontend.Image, bool, error) {
			return []frontend.Image{
				{Kind: frontend.ImagePoster, Path: "ref-poster"},
				{Kind: frontend.ImageBackdrop, Path: "ref-backdrop"},
				{Kind: frontend.ImageLogo, Path: "ref-logo"},
			}, true, nil
		}},
		ImageGrants: frontendtest.ImageGrants{IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
			paths = append(paths, req.Image.Path)
			return req.Image.Path, nil
		}},
	}}
	title := frontend.Title{Key: key, Type: "movie", Title: "Silo", PosterPath: "/stored.jpg", BackdropPath: "/stored-b.jpg", LogoPath: "/stored-l.jpg"}
	got := i.storedCardGrants(httptest.NewRequest("GET", "/", nil), &frontend.Viewer{ID: 7}, "token", title)
	if len(got) != 3 || paths[0] != "ref-poster" || paths[1] != "ref-backdrop" || paths[2] != "ref-logo" {
		t.Fatalf("grants: %+v paths=%v", got, paths)
	}
	out := map[string]any{}
	i.paintCardArtwork(httptest.NewRequest("GET", "/", nil), got, out)
	if out["poster_url"] != "/api/v2/images/ref-poster" || out["backdrop_url"] != "/api/v2/images/ref-backdrop?w=1920" || out["logo_url"] != "/api/v2/images/ref-logo" {
		t.Fatalf("card urls: %+v", out)
	}
}

func TestEmptyHomeStaysOnExperienceRows(t *testing.T) {
	v := &frontend.Viewer{ID: 5}
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			t.Fatal("home must not invent library shelves")
			return nil, nil
		},
		LibraryItemsFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.Page, error) {
			t.Fatal("home must not browse libraries itself")
			return frontend.Page{}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return nil, nil
		},
	}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return v, nil }}, Experience: exp}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v2/home/sections", nil)
	req.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"sections":[]`) {
		t.Fatalf("empty home: %d %s", w.Code, w.Body.String())
	}
}

func TestBrowseAndMutationsUseViewer(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	key := frontend.RatingKey(1000000000000001)
	var played, dismissed frontend.RatingKey
	var excluded bool
	ident := frontendtest.Identity{ResolveFunc: func(_ context.Context, s string) (*frontend.Viewer, error) {
		if s != "grant" {
			return nil, errors.New("bad")
		}
		return viewer, nil
	}}
	exp := frontendtest.Experience{ViewsFunc: func(_ context.Context, v *frontend.Viewer) ([]frontend.View, error) {
		if v.ID != 5 {
			t.Fatal("viewer")
		}
		return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}}, nil
	}, RowsFunc: func(_ context.Context, r frontend.RowRequest) ([]frontend.Row, error) {
		if r.Viewer.ID != 5 {
			t.Fatal("viewer")
		}
		return []frontend.Row{{ID: "continue", Purpose: frontend.RowContinue, Title: "Keep watching", Items: []frontend.Title{{Key: key, Type: "movie", Title: "Example"}}}}, nil
	}, ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
		if r.Key != key {
			return frontend.ItemDetail{}, errors.New("not visible")
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Title: "Example", Type: "movie"}}, nil
	}, SetPlayedFunc: func(_ context.Context, v *frontend.Viewer, k frontend.RatingKey) error {
		if v.ID != 5 {
			t.Fatal("viewer")
		}
		if k != key {
			return frontend.ErrNotFound
		}
		played = k
		return nil
	}, RemoveFromContinueFunc: func(_ context.Context, v *frontend.Viewer, k frontend.RatingKey) error {
		if v.ID != 5 {
			t.Fatal("wrong dismissal owner")
		}
		if k != key {
			return frontend.ErrNotFound
		}
		dismissed = k
		return nil
	}, SetNotInterestedFunc: func(_ context.Context, v *frontend.Viewer, k frontend.RatingKey, on bool) error {
		if v.ID != 5 {
			t.Fatal("wrong exclusion owner")
		}
		if k != key {
			return frontend.ErrNotFound
		}
		excluded = on
		return nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"progress_updated_at":"2026-12-21T09:00:00.000Z","series_id":"series"}`))
		r.Header.Set("Authorization", "Bearer grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	if w := call("GET", "/api/v2/user/libraries"); w.Code != 200 || !strings.Contains(w.Body.String(), "Movies") {
		t.Fatalf("views %d %s", w.Code, w.Body.String())
	}
	if w := call("GET", "/api/v2/home/sections"); w.Code != 200 || !strings.Contains(w.Body.String(), "continue_watching") || !strings.Contains(w.Body.String(), "Example") {
		t.Fatalf("home %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/api/v2/user/libraries", "/api/v2/home/sections"} {
		w := call("GET", path)
		if doc := spectest.Document(t, "silo"); doc != nil {
			if e := doc.Validate("GET", path, w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); e != nil {
				t.Errorf("%s spec: %v", path, e)
			}
		}
	}
	detailPath := "/api/v2/catalog/items/" + ids.RatingKeyGUID(key)
	dw := call("GET", detailPath)
	if dw.Code != 200 {
		t.Fatalf("detail %d %s", dw.Code, dw.Body.String())
	}
	if doc := spectest.Document(t, "silo"); doc != nil {
		if e := doc.Validate("GET", detailPath, dw.Code, dw.Header().Get("Content-Type"), dw.Body.Bytes()); e != nil {
			t.Errorf("detail spec: %v", e)
		}
	}

	if w := call("POST", "/api/v2/watched/"+ids.RatingKeyGUID(key)); w.Code != 204 || played != key {
		t.Fatalf("played %d %d", w.Code, played)
	}
	if w := call("POST", "/api/v2/watched/"+ids.RatingKeyGUID(key+1)); w.Code != 404 || played != key {
		t.Fatalf("hidden item %d", w.Code)
	}
	if w := call("PUT", "/api/v2/not-interested/"+ids.RatingKeyGUID(key)); w.Code != 204 || !excluded {
		t.Fatalf("exclude %d %v", w.Code, excluded)
	}
	if w := call("DELETE", "/api/v2/not-interested/"+ids.RatingKeyGUID(key)); w.Code != 204 || excluded {
		t.Fatalf("undo %d %v", w.Code, excluded)
	}
	if w := call("PUT", "/api/v2/not-interested/"+ids.RatingKeyGUID(key+1)); w.Code != 404 || excluded {
		t.Fatalf("hidden exclusion %d", w.Code)
	}
	if w := call("PUT", "/api/v2/home/dismissals/next_up/"+ids.RatingKeyGUID(key)); w.Code != 204 || dismissed != key {
		t.Fatalf("dismiss %d %d", w.Code, dismissed)
	}
	if w := call("PUT", "/api/v2/home/dismissals/watchlist/"+ids.RatingKeyGUID(key)); w.Code != 404 {
		t.Fatalf("unknown dismissal surface %d", w.Code)
	}
	if w := call("PUT", "/api/v2/home/dismissals/continue_watching/"+ids.RatingKeyGUID(key+1)); w.Code != 404 {
		t.Fatalf("hidden dismissal %d", w.Code)
	}
}

func TestSiloAudioLanguageReportsUntaggedAsUnd(t *testing.T) {
	if siloAudioLanguage("") != "und" || siloAudioLanguage("eng") != "eng" {
		t.Fatal("untagged audio must be reported as und without rewriting a real tag")
	}
}

func TestDetailWithEstimatedVersionSpec(t *testing.T) {
	v := &frontend.Viewer{ID: 1}
	hdr10Plus := true
	knownPresent, progressive := true, false
	partCount := 1
	media := frontend.MediaInfo{Container: "mp4", Duration: time.Minute, BitrateKbps: 1000, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080, FrameRate: 24, ProbedInterlaced: &progressive, PixelFormat: "yuv420p", ColorTransfer: "smpte2084", HDR10Plus: &hdr10Plus, DolbyVisionConfigurationPresent: &knownPresent, DolbyVisionBLCompatibilityIDPresent: &knownPresent, DolbyVisionCompatibilityID: 1}, {Type: "audio", Codec: "aac", Language: "en", Channels: 2, Default: true}}}
	key := frontend.RatingKey(1000000000000001)
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return v, nil }}
	itemReads := 0
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		itemReads++
		return frontend.ItemDetail{
			Title:    frontend.Title{Key: key, Type: "movie", Title: "Film", Released: time.Unix(10000, 0)},
			Versions: []frontend.Version{{ID: "cut", Name: "release label", FileName: "real.mp4", AddedAt: time.Unix(10000, 0), Media: media, PartCount: &partCount}},
			Markers:  []frontend.Marker{{Type: "intro", Start: time.Second, End: 10 * time.Second}},
			Extras:   []frontend.Extra{{Title: "Trailer", Kind: "trailer", Source: "YouTube", SourceID: "clip", Language: "en"}},
			Images:   []frontend.Image{{Kind: "poster", Path: "/poster"}, {Kind: "logo", Path: "/logo"}}, ImagesAuthoritative: true,
		}, nil
	}}
	sess := frontendtest.Sessions{PlanFunc: func(_ context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
		if !r.Intent.Estimate {
			t.Fatal("resolved detail")
		}
		return frontend.PlayPlan{Estimated: true, Media: media}, nil
	}}
	var imageKinds []string
	grants := frontendtest.ImageGrants{IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
		imageKinds = append(imageKinds, req.Image.Kind)
		return strings.TrimPrefix(req.Image.Path, "/"), nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, ImageGrants: grants, Sessions: sess, SourceOffers: testSourceOffers{}, VersionHandles: testVersionHandles{}, Capabilities: frontendtest.Capabilities{}, IDs: ids.Codecs{Allocator: fileIDs{}}})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/catalog/items/" + ids.RatingKeyGUID(key)
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"audio_tracks"`) || !strings.Contains(w.Body.String(), `"language":"en"`) {
		t.Fatalf("missing real audio tracks: %s", w.Body.String())
	}
	for _, fact := range []string{`"video_tracks"`, `"frame_rate":"24.000"`, `"interlaced":false`, `"pixel_format":"yuv420p"`, `"site_key":"clip"`, `"file_name":"Film - 1080p H.264 DV.mp4"`, `"total_duration":60`, `"overlay_summary"`, `"resolution":"1080p"`, `"hdr":"Dolby Vision"`, `"kind":"trailer"`} {
		if !strings.Contains(w.Body.String(), fact) {
			t.Errorf("missing known detail %s: %s", fact, w.Body.String())
		}
	}
	if strings.Contains(w.Body.String(), `"file_name":"release label"`) {
		t.Error("release label exposed as a filename")
	}
	// Plex has a theme attribute and Ether never stores theme audio, so the
	// set is present and empty.
	if !strings.Contains(w.Body.String(), `"themes":{"items":[],"owner_id":"`) {
		t.Errorf("theme set: %s", w.Body.String())
	}
	knownPresent = false
	negative := httptest.NewRecorder()
	inst.Handler().ServeHTTP(negative, r)
	if negative.Code != 200 || !strings.Contains(negative.Body.String(), `"dv_config_present":false`) || !strings.Contains(negative.Body.String(), `"dv_bl_compat_id_present":false`) {
		t.Fatalf("known negative probe facts: %d %s", negative.Code, negative.Body.String())
	}
	watchPath := "/api/v2/watch/" + ids.RatingKeyGUID(key)
	req := httptest.NewRequest("GET", watchPath, nil)
	req.Header.Set("Authorization", "Bearer grant")
	req.Header.Set("X-Silo-Device-Id", "tv")
	rec := httptest.NewRecorder()
	itemReads, imageKinds = 0, nil
	inst.Handler().ServeHTTP(rec, req)
	if itemReads != 1 || len(imageKinds) != 1 || imageKinds[0] != "poster" || !strings.Contains(rec.Body.String(), `"poster_url"`) {
		t.Fatalf("watch detail reads=%d, image grants=%v, response=%s", itemReads, imageKinds, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"bitrate":1000000`) {
		t.Errorf("watch bitrate units: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"kind":"intro"`) || !strings.Contains(rec.Body.String(), `"start_seconds":1`) || !strings.Contains(rec.Body.String(), `"end_seconds":10`) {
		t.Errorf("single probed file markers: %s", rec.Body.String())
	}
	if doc := spectest.Document(t, "silo"); doc != nil {
		if e := doc.Validate("GET", path, w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); e != nil {
			t.Errorf("detail spec: %v", e)
		}
		if e := doc.Validate("GET", watchPath, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes()); e != nil {
			t.Errorf("watch spec: %v", e)
		}

	}
}

// Atmos badge provenance (Lead C9iii): a probed row's atmos comes from the
// probed audio stream, never the filename.
func TestWatchAtmosBadgeComesFromProbedStream(t *testing.T) {
	v := &frontend.Viewer{ID: 1}
	partCount := 1
	media := frontend.MediaInfo{Container: "mkv", Duration: time.Minute, Streams: []frontend.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
		{Type: "audio", Codec: "eac3", Language: "en", Channels: 6, Default: true, Title: "Dolby Atmos"},
	}}
	key := frontend.RatingKey(1000000000000002)
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return v, nil }}
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{
			Title:    frontend.Title{Key: key, Type: "movie", Title: "Film", Released: time.Unix(10000, 0)},
			Versions: []frontend.Version{{ID: "cut", Name: "release label", FileName: "Film.Atmos.real.mkv", AddedAt: time.Unix(10000, 0), Media: media, PartCount: &partCount, DisplayFacts: &core.VersionDisplayFacts{Atmos: true}}},
		}, nil
	}}
	sess := frontendtest.Sessions{PlanFunc: func(_ context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{Estimated: true, Media: media}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, ImageGrants: frontendtest.ImageGrants{}, Sessions: sess, SourceOffers: testSourceOffers{}, VersionHandles: testVersionHandles{}, Capabilities: frontendtest.Capabilities{}, IDs: ids.Codecs{Allocator: fileIDs{}}})
	if err != nil {
		t.Fatal(err)
	}
	serve := func() string {
		r := httptest.NewRequest("GET", "/api/v2/watch/"+ids.RatingKeyGUID(key), nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if body := serve(); !strings.Contains(body, `"atmos":true`) {
		t.Fatalf("probed Atmos stream must badge: %s", body)
	}
	media.Streams[1].Title = "English"
	if body := serve(); strings.Contains(body, `"atmos":true`) {
		t.Fatalf("filename Atmos alone must not badge a probed row: %s", body)
	}
}

func TestDiscoverAndNowAvailableUseExperienceRows(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	ready := frontend.Title{Key: frontend.RatingKey(1000000000000003), Type: "movie", Title: "Ready"}
	similar := frontend.Title{Key: frontend.RatingKey(1000000000000004), Type: "movie", Title: "Similar"}
	var impressions int
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: "movie"}}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			impressions++
			return []frontend.Row{
				{ID: "home.continue", Title: "Continue Watching", Purpose: frontend.RowContinue, Items: []frontend.Title{similar}},
				{ID: "home.because.dune", Title: "Because you watched Dune", Kind: "because-you-watched", Purpose: frontend.RowRecommendation, Items: []frontend.Title{similar}},
				{ID: "watchlist.saved.available", Title: "Watchlist: Now available", Purpose: frontend.RowWatchlist, Items: []frontend.Title{ready}},
				{ID: "watchlist.saved.coming", Title: "Watchlist: Waiting for a stream", Purpose: frontend.RowWatchlist, Items: []frontend.Title{similar}},
				{ID: "watchlist.family", Title: "Family picks", Purpose: frontend.RowWatchlist, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &similar, Badge: "Not yet available"}}},
			}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	call := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	home := call("/api/v2/home/sections")
	if home.Code != 200 || !strings.Contains(home.Body.String(), `"section_type":"because_you_watched"`) || !strings.Contains(home.Body.String(), `"section_type":"new_to_library"`) || !strings.Contains(home.Body.String(), `"section_type":"continue_watching"`) || !strings.Contains(home.Body.String(), `"title":"Family picks"`) || !strings.Contains(home.Body.String(), `"badge":"Not yet available"`) {
		t.Fatalf("home %d %s", home.Code, home.Body.String())
	}
	before := impressions
	discover := call("/api/v2/recommendations/discover?image_size=medium")
	if discover.Code != 200 || !strings.Contains(discover.Body.String(), `"title":"Because you watched Dune"`) || !strings.Contains(discover.Body.String(), `"title":"Watchlist: Now available"`) || strings.Contains(discover.Body.String(), "Continue Watching") || !strings.Contains(discover.Body.String(), "Waiting for a stream") {
		t.Fatalf("discover %d %s", discover.Code, discover.Body.String())
	}
	if impressions == before {
		t.Fatal("discover did not read Experience rows")
	}
	libs := call("/api/v2/user/libraries")
	if libs.Code != 200 || !strings.Contains(libs.Body.String(), `"id":"`+nowAvailableLibraryID+`"`) || !strings.Contains(libs.Body.String(), `"name":"Movies"`) {
		t.Fatalf("libraries %d %s", libs.Code, libs.Body.String())
	}
	catalog := call("/api/v2/catalog?library_id=" + nowAvailableLibraryID)
	if catalog.Code != 200 || !strings.Contains(catalog.Body.String(), `"title":"Ready"`) || strings.Contains(catalog.Body.String(), "Similar") {
		t.Fatalf("catalog %d %s", catalog.Code, catalog.Body.String())
	}
}

func TestUnresolvedColdTitleDoesNotInventAPlayableSource(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := frontend.RatingKey(1000000000000001)
	calls := 0
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie"}}, nil
	}}
	sessions := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		calls++
		return frontend.PlayPlan{}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer), Experience: exp, Sessions: sessions, SourceOffers: testSourceOffers{}, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/watch/"+ids.RatingKeyGUID(key), nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || calls != 0 || !strings.Contains(w.Body.String(), `"versions":[]`) {
		t.Fatalf("invented source: %d %s calls=%d", w.Code, w.Body.String(), calls)
	}
}

// TestCatalogPageSignsArtworkOnce keeps a catalogue page off per-title
// detail loads and per-image grant writes, including episode ancestors and
// titles with an authoritative empty artwork list.
func TestCatalogPageSignsArtworkOnce(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	movie, show := core.MovieKey(1), core.ShowKey(2)
	season, episode := core.SeasonKey(2, 1), core.EpisodeKey(2, 1, 1)
	exp := frontendtest.Experience{
		LibraryItemsFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.Page, error) {
			return frontend.Page{Items: []frontend.Title{
				{Key: movie, Type: "movie", Title: "M"},
				{Key: show, Type: "show", Title: "S"},
				{Key: episode, Type: "episode", Title: "E", ShowKey: show, PosterPath: "/still", StillPath: "/still"},
			}, Total: 3}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
		ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			t.Fatal("a catalogue card must not load the title's detail")
			return frontend.ItemDetail{}, nil
		},
	}
	pages := 0
	grants := pageImageSigner{
		ImageGrants: frontendtest.ImageGrants{IssueFunc: func(context.Context, frontend.ImageGrantRequest) (string, error) {
			t.Fatal("a catalogue card must not write a grant per image")
			return "", nil
		}},
		sign: func(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
			pages++
			var out []frontend.ImageBatchItem
			for _, title := range req.Titles {
				if title.Key == episode {
					out = append(out, frontend.ImageBatchItem{Item: episode, Authoritative: true})
					continue
				}
				out = append(out, frontend.ImageBatchItem{Item: title.Key, Authoritative: true, Images: []frontend.GrantedImage{
					{Image: frontend.Image{Kind: frontend.ImagePoster, Path: "p", ThumbHash: "hash"}, Secret: fmt.Sprintf("poster-%d", title.Key)},
					{Image: frontend.Image{Kind: frontend.ImageBackdrop, Path: "b"}, Secret: "backdrop"},
					{Image: frontend.Image{Kind: frontend.ImageBackdrop, Path: "b2"}, Secret: "second-backdrop"},
				}})
			}
			return out, nil
		},
	}
	editions := 0
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: relatedArtworkExperience{fakeArtworkExperience: exp, related: func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) (frontend.RelatedArtwork, error) {
		t.Fatal("episode ancestors must be signed in the catalogue batch")
		return frontend.RelatedArtwork{}, nil
	}}, ImageGrants: grants,
		Editions: batchEditions{many: func(_ context.Context, keys []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Version, error) {
			editions++
			return map[frontend.RatingKey][]frontend.Version{}, nil
		}}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/catalog?library_id=1", nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, fmt.Sprintf(`"poster_url":"/api/v2/images/poster-%d"`, movie)) || !strings.Contains(body, `"poster_thumbhash":"hash"`) || !strings.Contains(body, `"backdrop_url":"/api/v2/images/backdrop?w=1920"`) || strings.Contains(body, "second-backdrop") {
		t.Fatalf("catalogue artwork: %d %s", w.Code, body)
	}
	if !strings.Contains(body, fmt.Sprintf(`"season_poster_url":"/api/v2/images/poster-%d"`, season)) ||
		!strings.Contains(body, fmt.Sprintf(`"series_poster_url":"/api/v2/images/poster-%d"`, show)) ||
		!strings.Contains(body, `"series_backdrop_url":"/api/v2/images/backdrop?w=1920"`) ||
		!strings.Contains(body, `"poster_is_episode_still":true`) {
		t.Fatalf("episode artwork: %s", body)
	}
	if pages != 1 || editions != 1 {
		t.Fatalf("signed %d pages, read editions %d times", pages, editions)
	}
}

type batchEditions struct {
	many func(context.Context, []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Version, error)
}

func (b batchEditions) Editions(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) ([]frontend.Version, error) {
	panic("a catalogue page reads its editions in one batch")
}
func (batchEditions) Variants(context.Context, frontend.ResolveRequest, int) ([]frontend.ReleaseVariant, error) {
	return nil, nil
}
func (batchEditions) RefillSearchCache(*frontend.Title) <-chan struct{} { return nil }
func (batchEditions) Available(context.Context, frontend.RatingKey) (bool, bool) {
	return false, false
}

func (b batchEditions) EditionsMany(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, keys []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Version, error) {
	return b.many(ctx, keys)
}

// Browse sizing must survive grant URL construction, with a bounded hero size.
func TestSiloImageSizing(t *testing.T) {
	for _, tc := range []struct{ query, kind, want string }{
		{"backdrop_width=2688&image_size=medium", "backdrop", "?w=2688"},
		{"image_size=medium", "backdrop", "?w=1920"},
		{"image_size=large", "backdrop", "?w=2560"},
		{"image_size=original", "backdrop", "?w=3840"},
		{"backdrop_width=999999", "backdrop", "?w=3840"},
		{"image_size=small", "backdrop", "?w=300"},
		{"poster_width=300", "poster", "?w=300"},
		{"", "poster", ""},
	} {
		r := httptest.NewRequest("GET", "/?"+tc.query, nil)
		if got := siloImageURL(r, "/image", tc.kind); got != "/image"+tc.want {
			t.Errorf("%s %s: %s", tc.query, tc.kind, got)
		}
	}
}

func TestHomeSectionsFollowTheRowLook(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	var many []frontend.Title
	for n := 1; n <= 14; n++ {
		many = append(many, frontend.Title{Key: frontend.RatingKey(1000000000000000 + n), Type: "movie", Title: "Movie " + strconv.Itoa(n)})
	}
	exp := frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{
				{ID: "hero", Title: "Big", Purpose: frontend.RowRecommendation, Items: many[:2], Layout: frontend.RowLayout{Present: core.RowPresentation{Layout: "hero"}}},
				{ID: "top", Title: "Top", Purpose: frontend.RowRecommendation, Items: many, RankedTop10: true, More: true, Promoted: true, Layout: frontend.RowLayout{Present: core.RowPresentation{Layout: "wide"}}},
				{ID: "tonight", Title: "Tonight", Layout: frontend.RowLayout{Present: core.RowPresentation{Surface: &core.RowSurface{Plugin: "sports", Surface: "sports.tonight"}}}},
			}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/home/sections", nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	var body struct {
		Sections []struct {
			ID         string `json:"id"`
			Featured   bool   `json:"featured"`
			Items      []any  `json:"items"`
			TotalCount *int   `json:"total_count"`
		} `json:"sections"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Sections) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	hero, top := body.Sections[0], body.Sections[1]
	if hero.ID != "hero" || !hero.Featured || top.ID != "top" || top.Featured || len(top.Items) != 10 || top.TotalCount == nil || *top.TotalCount != 10 {
		t.Fatalf("%s", w.Body.String())
	}
}

func TestHomeSectionsContinueSpliceAvoidsFullColdRebuild(t *testing.T) {
	viewer := &frontend.Viewer{ID: 9}
	ep1 := frontend.Title{Key: frontend.RatingKey(4000000000000001), Type: "episode", Title: "Episode 1"}
	ep2 := frontend.Title{Key: frontend.RatingKey(4000000000000002), Type: "episode", Title: "Episode 2"}
	movie := frontend.Title{Key: frontend.RatingKey(1000000000000001), Type: "movie", Title: "Trending Movie"}
	currentCW := ep1
	fullBuilds := 0
	cwBuilds := 0
	fresh := frontend.PageFreshness{Catalog: 1, Watch: 1, Libraries: 1}
	exp := frontendtest.Experience{
		RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.Purpose == frontend.RowContinue {
				cwBuilds++
				return []frontend.Row{{ID: "home.continue", Title: "Continue Watching", Purpose: frontend.RowContinue, Items: []frontend.Title{currentCW}}}, nil
			}
			fullBuilds++
			return []frontend.Row{
				{ID: "home.continue", Title: "Continue Watching", Purpose: frontend.RowContinue, Items: []frontend.Title{currentCW}},
				{ID: "home.trending", Title: "Trending", Purpose: frontend.RowRecommendation, Items: []frontend.Title{movie}},
			}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:      frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience:    exp,
		PageFreshness: func() frontend.PageFreshness { return fresh },
	})
	if err != nil {
		t.Fatal(err)
	}
	getHome := func() string {
		r := httptest.NewRequest("GET", "/api/v2/home/sections", nil)
		r.Header.Set("Authorization", "Bearer grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	// 1. Cold build populates both shelves.
	body1 := getHome()
	if !strings.Contains(body1, "Episode 1") || !strings.Contains(body1, "Trending Movie") || fullBuilds != 1 {
		t.Fatalf("cold build unexpected: fullBuilds=%d body=%s", fullBuilds, body1)
	}
	// 2. Background Catalog bump must NOT bust cache key into a cold rebuild.
	fresh.Catalog++
	body2 := getHome()
	if !strings.Contains(body2, "Episode 1") || fullBuilds != 1 {
		t.Fatalf("catalog tick should hit cache: fullBuilds=%d", fullBuilds)
	}
	// 3. Watch-state change splices ONLY home.continue immediately!
	currentCW = ep2
	fresh.Watch++
	body3 := getHome()
	if !strings.Contains(body3, "Episode 2") || strings.Contains(body3, "Episode 1") || !strings.Contains(body3, "Trending Movie") {
		t.Fatalf("splice failed: body=%s", body3)
	}
	if cwBuilds < 1 {
		t.Fatalf("expected fast RowContinue splice, got cwBuilds=%d", cwBuilds)
	}
}
