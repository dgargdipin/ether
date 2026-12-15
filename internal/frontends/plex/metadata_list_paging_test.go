package plex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type listPage struct {
	Size      int  `json:"size"`
	Offset    *int `json:"offset"`
	TotalSize *int `json:"totalSize"`
	Metadata  []struct {
		RatingKey string `json:"ratingKey"`
	} `json:"Metadata"`
}

// Plex Web pages a merged Home row through its listing key. The hubKey
// still returns the whole batch when a client refreshes the row.
func TestMetadataKeyListHonorsPage(t *testing.T) {
	decode := func(t *testing.T, rec *httptest.ResponseRecorder) listPage {
		t.Helper()
		var body struct{ MediaContainer listPage }
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.MediaContainer
	}
	f := newFixture()
	defer f.srv.Close()
	list := "/library/metadata/" + fightClub.Key.String() + "," + alien.Key.String() + "," + breakingBad.Key.String()
	accept := map[string]string{"Accept": "application/json"}

	listing := list + "?etherPage=1"
	for _, path := range []string{listing, list + "?X-Plex-Container-Start=1&X-Plex-Container-Size=1"} {
		all := decode(t, f.request(t, http.MethodGet, path, accept))
		if all.Size != 3 || len(all.Metadata) != 3 || all.Offset != nil || all.TotalSize != nil {
			t.Fatalf("whole batch at %s: %+v", path, all)
		}
	}

	page := decode(t, f.request(t, http.MethodGet, listing+"&X-Plex-Container-Start=1&X-Plex-Container-Size=1", accept))
	if page.TotalSize == nil || *page.TotalSize != 3 || page.Offset == nil || *page.Offset != 1 || page.Size != 1 ||
		len(page.Metadata) != 1 || page.Metadata[0].RatingKey != alien.Key.String() {
		t.Fatalf("second item page: %+v", page)
	}

	rest := decode(t, f.request(t, http.MethodGet, listing, map[string]string{
		"Accept":                 "application/json",
		"X-Plex-Container-Start": "2",
		"X-Plex-Container-Size":  "54",
	}))
	if rest.TotalSize == nil || *rest.TotalSize != 3 || rest.Offset == nil || *rest.Offset != 2 || rest.Size != 1 ||
		len(rest.Metadata) != 1 || rest.Metadata[0].RatingKey != breakingBad.Key.String() {
		t.Fatalf("tail page: %+v", rest)
	}

	past := decode(t, f.request(t, http.MethodGet, listing+"&X-Plex-Container-Start=12&X-Plex-Container-Size=54", accept))
	if past.TotalSize == nil || *past.TotalSize != 3 || past.Offset == nil || *past.Offset != 3 || past.Size != 0 || len(past.Metadata) != 0 {
		t.Fatalf("page past the end: %+v", past)
	}
}
