package collections

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The fixtures are the first 40 items of MDBList's public mirrors of Trakt's
// trending charts, as mdblist.com/lists/<user>/<list>/json answered on
// 2026-12-21 without an API key. They pin that Ether's MDBList path reads
// them as one kind each, with ids it can match.
func TestHomeTraktMirrorsReadAsOneKindEach(t *testing.T) {
	for _, c := range []struct {
		id, fixture, kind string
	}{
		{"home-trakt-trending-films", "testdata/mdblist_trakt_trending_movies.json", "movie"},
		{"home-trakt-trending-series", "testdata/mdblist_trakt_trending_shows.json", "show"},
	} {
		raw, err := os.ReadFile(c.fixture)
		if err != nil {
			t.Fatal(err)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatal(err)
		}
		var listURL string
		for _, d := range templateDefs {
			if d.id == c.id {
				listURL = d.spec.Sources[0].URL
			}
		}
		path, _, err := parseMDBListURL(listURL)
		if err != nil {
			t.Fatalf("%s: %v", c.id, err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path+"/json" {
				http.NotFound(w, r)
				return
			}
			off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			end := min(off+lim, len(items))
			off = min(off, end)
			parts := make([]string, 0, end-off)
			for _, it := range items[off:end] {
				parts = append(parts, string(it))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[" + strings.Join(parts, ",") + "]"))
		}))
		now := func() time.Time { return time.Now() }
		s := &Service{web: newWebClient(srv.Client(), "Ether/test", now), bases: ExternalBases{MDBList: srv.URL, MDBListPageSize: 15}, now: now, log: slog.Default()}
		refs, err := s.fetchMDBList(context.Background(), listURL)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", c.id, err)
		}
		if len(refs) != len(items) {
			t.Fatalf("%s: read %d of %d items", c.id, len(refs), len(items))
		}
		for _, r := range refs {
			if r.Type != c.kind {
				t.Errorf("%s: %q is %q, want %q", c.id, r.Title, r.Type, c.kind)
			}
			if r.IMDB == "" && r.TMDB == 0 {
				t.Errorf("%s: %q has no id Ether can match", c.id, r.Title)
			}
		}
	}
}
