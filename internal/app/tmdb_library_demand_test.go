package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Deleting the built-in Movies library stops movie indexing, listing it as
// a source lets the owner add it back from New library, and adding it back
// restores the original library and resumes indexing.
func TestDeletedBuiltinLibraryIsRestoredFromTheSourceList(t *testing.T) {
	a := setupTestApp(t, true)
	h := (&librariesConsole{app: a}).handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	sources := func() map[string]catalogueSource {
		t.Helper()
		w := call(http.MethodGet, "/catalogue-sources?picker=true", "")
		if w.Code != http.StatusOK {
			t.Fatalf("catalogue sources: %d %s", w.Code, w.Body)
		}
		var body struct {
			Sources []catalogueSource `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]catalogueSource{}
		for _, s := range body.Sources {
			out[s.ID] = s
		}
		return out
	}
	if d := a.tmdbLibraryDemand(); !d.Movies || !d.Shows {
		t.Fatalf("seeded demand = %+v", d)
	}

	if w := call(http.MethodDelete, "/1", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete built-in Movies: %d %s", w.Code, w.Body)
	}
	if d := a.tmdbLibraryDemand(); d.Movies || !d.Shows {
		t.Fatalf("demand after deleting Movies = %+v", d)
	}
	if w := call(http.MethodDelete, "/2", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete built-in TV Shows: %d %s", w.Code, w.Body)
	}
	if d := a.tmdbLibraryDemand(); d.Movies || d.Shows {
		t.Fatalf("demand after deleting both defaults = %+v", d)
	}
	src := sources()
	for id, name := range map[string]string{"tmdb-movies": "Movies", "tmdb-tv": "TV Shows"} {
		if row := src[id]; row.Name != name || row.Group != "builtin" || !row.Enabled || len(row.Libraries) != 0 {
			t.Fatalf("deleted default should be a selectable source: %+v", row)
		}
	}
	w := call(http.MethodPost, "/", `{"name":"TV Shows","mediaType":"show","sources":["tmdb-tv"]}`)
	var restoredShow libraryDTO
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &restoredShow) != nil || restoredShow.ID != core.LibraryShows {
		t.Fatalf("restore TV Shows: %d %s", w.Code, w.Body)
	}
	if d := a.tmdbLibraryDemand(); d.Movies || !d.Shows {
		t.Fatalf("demand after restoring TV Shows = %+v", d)
	}

	// Narrowed by rules it is a new library, and the built-in stays deleted.
	w = call(http.MethodPost, "/", `{"name":"Action","mediaType":"movie","sources":["tmdb-movies"],"rules":[{"name":"No JP","mediaType":"movie","match":"all","rules":[{"field":"language","op":"is","value":"ja"}]}]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create narrowed: %d %s", w.Code, w.Body)
	}
	var custom libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &custom); err != nil {
		t.Fatal(err)
	}
	if custom.ID == core.LibraryMovies {
		t.Fatal("a narrowed library restored the built-in")
	}
	if d := a.tmdbLibraryDemand(); !d.Movies {
		t.Fatal("a custom TMDB library did not count")
	}
	if w := call(http.MethodDelete, "/"+itoa(int64(custom.ID)), ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete custom: %d", w.Code)
	}

	// The plain source restores the original.
	w = call(http.MethodPost, "/", `{"name":"Movies","mediaType":"movie","sources":["tmdb-movies"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	var restored libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &restored); err != nil {
		t.Fatal(err)
	}
	if restored.ID != core.LibraryMovies {
		t.Fatalf("restored library id = %d, want the built-in %d", restored.ID, core.LibraryMovies)
	}
	if d := a.tmdbLibraryDemand(); !d.Movies {
		t.Fatal("restoring Movies did not resume movie indexing")
	}
	if _, deleted, err := a.libraries.DeletedBuiltin(context.Background(), core.TypeMovie); err != nil || deleted {
		t.Fatalf("tombstone kept: %t %v", deleted, err)
	}
	if libs := sources()["tmdb-movies"].Libraries; len(libs) != 1 || libs[0].ID != core.LibraryMovies {
		t.Fatalf("restored library not listed on its source: %v", libs)
	}

	// With the built-in live again, the same request is an ordinary new library.
	w = call(http.MethodPost, "/", `{"name":"Second","mediaType":"movie","sources":["tmdb-movies"]}`)
	var second libraryDTO
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &second) != nil || second.ID == core.LibraryMovies {
		t.Fatalf("second library: %d %s", w.Code, w.Body)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
