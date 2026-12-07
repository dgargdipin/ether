package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type scopeMatrixExperience struct {
	frontendtest.Experience
	people func(frontend.PeopleQuery) []frontend.PersonDetail
}

func (e scopeMatrixExperience) People(_ context.Context, _ *frontend.Viewer, _ frontend.Device, q frontend.PeopleQuery) ([]frontend.PersonDetail, error) {
	return e.people(q), nil
}

func (scopeMatrixExperience) Person(context.Context, *frontend.Viewer, frontend.Device, string, frontend.PersonReadOptions) (frontend.PersonDetail, error) {
	return frontend.PersonDetail{}, frontend.ErrNotFound
}

func (scopeMatrixExperience) PersonCredit(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey, int64) (frontend.PersonDetail, error) {
	return frontend.PersonDetail{}, frontend.ErrNotFound
}

func TestLibraryScopeEndpointMatrix(t *testing.T) {
	catalogueID, _ := ids.GUID(ids.View, 1)
	fixedID, _ := ids.GUID(ids.View, 42)
	collectionID, _ := ids.GUID(ids.View, collectionsViewNumber)
	viewer := &frontend.Viewer{ID: 1}
	title := frontend.Title{Key: 1, Type: frontend.TypeMovie, Title: "Inside"}
	for _, protocol := range []struct {
		name  string
		mount func(context.Context, frontend.Host) (frontend.Instance, error)
	}{
		{"jellyfin", (Jellyfin{MachineID: "test"}).Mount},
		{"emby", (Emby{MachineID: "test"}).Mount},
	} {
		for _, endpoint := range []struct {
			path, query string
			result      string
		}{
			{"/Persons", "", "Inside"},
			{"/Persons", "SearchTerm=Inside", "Inside"},
			{"/Genres", "", "Inside"},
			{"/MusicGenres", "", "Inside"},
			{"/Studios", "", "Inside"},
			{"/Studios", "SearchTerm=Inside", "Inside"},
			{"/Years", "", "2001"},
			{"/Tags", "", "Inside"},
			{"/Items/Filters", "", "Inside"},
			{"/Items/Filters2", "", "Inside"},
			{"/Items", "IncludeItemTypes=BoxSet", "Inside"},
			{"/Items", "IncludeItemTypes=BoxSet&SearchTerm=Inside", "Inside"},
			{"/Artists", "", "Inside"},
			{"/Artists/AlbumArtists", "", "Inside"},
			{"/Items/" + ids.RatingKeyGUID(title.Key) + "/Similar", "", "Inside"},
			{"/Search/Hints", "SearchTerm=Inside&IncludeItemTypes=Person", "Inside"},
			{"/Items", "SearchTerm=Inside&IncludeItemTypes=Person", "Inside"},
			{"/Items", "PersonIds=known-person&IncludeItemTypes=Movie,Series", "Inside"},
		} {
			for _, scope := range []struct {
				name, param, wireID, view string
			}{
				{"catalogue", "ParentId", catalogueID, "1"},
				{"fixed", "ParentId", fixedID, "42"},
				{"global", "", "", ""},
				{"global-collections-view", "ParentId", collectionID, ""},
				{"top-parent", "TopParentId", fixedID, "42"},
				{"library-id", "LibraryId", fixedID, "42"},
				{"numeric-library-id", "LibraryId", "42", "42"},
			} {
				if scope.name == "global-collections-view" && !strings.Contains(endpoint.query, "BoxSet") {
					continue
				}
				t.Run(protocol.name+endpoint.path+"?"+endpoint.query+"/"+scope.name, func(t *testing.T) {
					for _, empty := range []bool{false, true} {
						items := func(actual, term string) []frontend.Title {
							t.Helper()
							if actual != scope.view && !(strings.HasPrefix(endpoint.path, "/Artists") && scope.view == "" && actual == "1") {
								t.Fatalf("view = %q, want %q", actual, scope.view)
							}
							if empty || term == "Absent" {
								return nil
							}
							return []frontend.Title{title}
						}
						exp := scopeMatrixExperience{
							Experience: frontendtest.Experience{
								ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
									return []frontend.View{{ID: "1", Type: "music"}, {ID: "42", Type: "music", Subset: true}}, nil
								},
								FacetsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view, kind string) ([]frontend.FacetValue, error) {
									if len(items(view, "")) == 0 {
										return nil, frontend.ErrNotFound
									}
									name := "Inside"
									if kind == "year" {
										name = "2001"
									}
									return []frontend.FacetValue{{Title: name, Key: name}}, nil
								},
								ResolveFacetFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view, kind, id string) (frontend.FacetValue, error) {
									if kind != "person" || id != "known-person" {
										t.Fatalf("unexpected filter %s=%s", kind, id)
									}
									if len(items(view, "")) == 0 {
										return frontend.FacetValue{}, frontend.ErrNotFound
									}
									return frontend.FacetValue{Key: "11", Title: "Inside"}, nil
								},
								LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (frontend.Page, error) {
									if strings.Contains(endpoint.query, "PersonIds") && q.Filter.Person != 11 {
										t.Fatalf("person filter = %d", q.Filter.Person)
									}
									ts := items(view, q.Filter.Query)
									return frontend.Page{Items: ts, Total: len(ts)}, nil
								},
								CollectionsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, q frontend.CollectionQuery) (frontend.CollectionPage, error) {
									if len(items(q.ViewID, q.Query)) == 0 {
										return frontend.CollectionPage{}, frontend.ErrNotFound
									}
									return frontend.CollectionPage{Items: []frontend.Collection{{Title: "Inside"}}, Total: 1}, nil
								},
								SimilarFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ frontend.RatingKey, q frontend.ItemQuery) (frontend.SearchPage, error) {
									ts := items(q.SearchView, q.Filter.Query)
									return frontend.SearchPage{Page: frontend.Page{Items: ts, Total: len(ts)}}, nil
								},
							},
							people: func(q frontend.PeopleQuery) []frontend.PersonDetail {
								if len(items(q.ViewID, q.Query)) == 0 {
									return nil
								}
								return []frontend.PersonDetail{{ID: "12345678901234567890123456789012", Name: "Inside"}}
							},
						}
						inst, err := protocol.mount(t.Context(), frontend.Host{
							Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
							Experience: exp,
						})
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = inst.Close(context.Background()) })
						r := httptest.NewRequest(http.MethodGet, endpoint.path+"?"+endpoint.query+"&"+scope.param+"="+scope.wireID, nil)
						r.Header.Set("X-Emby-Token", "test")
						w := httptest.NewRecorder()
						inst.Handler().ServeHTTP(w, r)
						if w.Code != http.StatusOK || strings.Contains(w.Body.String(), endpoint.result) == empty {
							t.Fatalf("empty=%t: HTTP %d %s", empty, w.Code, w.Body.String())
						}
						if empty && !strings.Contains(w.Body.String(), "[]") {
							t.Fatalf("expected an empty result: %s", w.Body.String())
						}
					}
				})
			}
		}
	}
}
