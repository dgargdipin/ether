package plex

import (
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPM4KLibrarySlash(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	rec := f.get(t, "/library/?X-Plex-Token="+ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /library/ with token: got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	var root struct{ XMLName xml.Name }
	if err := xml.Unmarshal(rec.Body.Bytes(), &root); err != nil || root.XMLName.Local != "MediaContainer" {
		t.Fatalf("expected Plex MediaContainer XML: %v, %s", err, rec.Body.String())
	}
}

func TestPM4KLibrarySlashCompatibility(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for _, accept := range []string{"application/xml", "application/json"} {
		t.Run(accept, func(t *testing.T) {
			headers := map[string]string{"Accept": accept}
			canonical := f.request(t, http.MethodGet, "/library", headers)
			alias := f.request(t, http.MethodGet, "/library/", headers)
			if canonical.Code != http.StatusOK || alias.Code != canonical.Code || alias.Body.String() != canonical.Body.String() || alias.Header().Get("Content-Type") != canonical.Header().Get("Content-Type") {
				t.Fatalf("canonical: %d %s; alias: %d %s", canonical.Code, canonical.Body.String(), alias.Code, alias.Body.String())
			}
			head := f.request(t, http.MethodHead, "/library/", headers)
			if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Type") != canonical.Header().Get("Content-Type") {
				t.Fatalf("HEAD: %d body %q", head.Code, head.Body.String())
			}
		})
	}
	if rec := f.request(t, http.MethodGet, "/library/", map[string]string{"X-Plex-Token": ""}); rec.Code != http.StatusUnauthorized {
		t.Errorf("missing token: got %d, want 401", rec.Code)
	}
	if rec := f.get(t, "/library/not-a-real-endpoint"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown endpoint: got %d, want 404", rec.Code)
	}
	f.srv.testAuth().users[friendToken] = core.User{ID: 2, Username: "friend", AllowedLibraries: []core.LibraryID{1}}
	if rec := f.get(t, "/library/", "X-Plex-Token", friendToken); rec.Code != http.StatusOK {
		t.Fatalf("friend library root: %d", rec.Code)
	}
	sections := f.get(t, "/library/sections", "X-Plex-Token", friendToken)
	if sections.Code != http.StatusOK || !strings.Contains(sections.Body.String(), `title="Movies"`) || strings.Contains(sections.Body.String(), `title="TV Shows"`) {
		t.Errorf("friend sections: %d %s", sections.Code, sections.Body.String())
	}
	if rec := f.get(t, "/library/sections/2/all", "X-Plex-Token", friendToken); rec.Code != http.StatusNotFound {
		t.Errorf("restricted section: got %d, want 404", rec.Code)
	}
}

func TestPM4KCollectionReloadPreservesHubURL(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	key := core.SmartKey(156)
	f.cols.cols[key] = core.Collection{Key: key, Title: "Dramas", Kind: "smart", Type: core.TypeMovie, ChildCount: 1}
	f.cols.items[key] = []core.Title{fightClub}
	path := "/library/collections/" + key.String() + "/children?X-Plex-Container-Start=0&X-Plex-Container-Size=10"
	for _, product := range []string{"PM4K", "Plex for Kodi", "Plex Web"} {
		t.Run(product, func(t *testing.T) {
			rec := f.get(t, path, "X-Plex-Product", product)
			var page struct {
				Key   *string `xml:"key,attr"`
				Video []struct {
					Key string `xml:"ratingKey,attr"`
				} `xml:"Video"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != 200 || len(page.Video) != 1 || page.Video[0].Key != fightClub.Key.String() {
				t.Fatalf("collection reload: %v %d %s", err, rec.Code, rec.Body.String())
			}
			if product == "Plex Web" {
				if page.Key == nil || *page.Key != key.String() {
					t.Fatal("expected numeric collection key")
				}
			} else if page.Key != nil {
				t.Fatalf("reload would overwrite the hub URL with %q", *page.Key)
			}
		})
	}
}

func TestPM4KHomeCollectionPaging(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	var rows []core.Hub
	for _, n := range []int64{155, 156} {
		key := core.SmartKey(n)
		id := "collection." + strconv.FormatInt(n, 10)
		f.cols.cols[key] = core.Collection{Key: key, Title: id, Type: core.TypeMovie, Kind: "smart", ChildCount: 2}
		f.cols.items[key] = []core.Title{fightClub, alien}
		rows = append(rows, core.Hub{ID: id, Title: id, Key: key, Type: core.TypeMovie, Items: f.cols.items[key]})
	}
	f.srv.setRecommender(&fakeRecommender{home: rows})
	get := func(path string) []byte {
		t.Helper()
		rec := f.get(t, path, "X-Plex-Product", "PM4K")
		if rec.Code != 200 {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		return rec.Body.Bytes()
	}
	var home struct {
		Hubs []struct {
			ID    string `xml:"hubIdentifier,attr"`
			Key   string `xml:"key,attr"`
			Size  int    `xml:"size,attr"`
			Total int    `xml:"totalSize,attr"`
			More  bool   `xml:"more,attr"`
		} `xml:"Hub"`
	}
	if err := xml.Unmarshal(get("/hubs?count=1"), &home); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, h := range home.Hubs {
		if !strings.HasPrefix(h.ID, "collection.") {
			continue
		}
		seen[h.ID[:strings.LastIndexByte(h.ID, '.')]] = true
		if h.Size != 1 || h.Total != 2 || !h.More || !strings.Contains(h.Key, "?etherShelf=") {
			t.Fatalf("bad collection window: %+v", h)
		}
		for i, want := range []core.Title{fightClub, alien} {
			var page struct {
				Key   *string `xml:"key,attr"`
				Video []struct {
					Key string `xml:"ratingKey,attr"`
				} `xml:"Video"`
			}
			body := get(h.Key + "&X-Plex-Container-Size=1&X-Plex-Container-Start=" + strconv.Itoa(i))
			if err := xml.Unmarshal(body, &page); err != nil || page.Key != nil || len(page.Video) != 1 || page.Video[0].Key != want.Key.String() {
				t.Fatalf("page %d: %v %s", i, err, body)
			}
		}
	}
	if !seen["collection.155"] || !seen["collection.156"] {
		t.Fatalf("PM4K refresh identifiers: %v", seen)
	}
}
