package mediabrowser

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libattr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

type titlePageLibrariesKey struct{}

// A movie or show names, as ParentId, the library that lists it for the
// viewer (#788): two libraries of one type over one source, split by rules,
// each own the titles their rules show. Emby used to name the built-in
// library of the type, and Jellyfin left the field out once a type had two
// libraries.

// titleLibraries builds the resolver for the request's viewer: the library
// the request browses (ParentId) first, then the built-in library of the
// type, then the other catalogue libraries in published order. Plugin
// libraries own their items by key and are not candidates.
func (i *instance) titleLibraries(r *http.Request, viewer *frontend.Viewer) (libattr.Resolver, bool) {
	if r == nil || viewer == nil || i.host.Experience == nil {
		return libattr.Resolver{}, false
	}
	views, err := i.cardLibraryViews(r, viewer)
	if err != nil {
		return libattr.Resolver{}, false
	}
	prefer, _, _ := parseLibraryParentView(r)
	res := libattr.Resolver{
		Candidates: map[frontend.MediaType][]frontend.LibraryID{},
		Memo:       fmt.Sprintf("mb:%p:%d:%s", i, viewer.ID, prefer),
	}
	seen := map[frontend.LibraryID]bool{}
	add := func(v frontend.View) {
		if v.PluginID != "" || v.KindKey != "" || (v.Type != frontend.TypeMovie && v.Type != frontend.TypeShow) {
			return
		}
		lib := v.LibraryID
		if lib == 0 {
			n, err := ids.ParseDecimal(v.ID)
			if err != nil || n <= 0 {
				return
			}
			lib = frontend.LibraryID(n)
		}
		if seen[lib] {
			return
		}
		seen[lib] = true
		res.Candidates[v.Type] = append(res.Candidates[v.Type], lib)
	}
	for _, v := range views {
		if prefer != "" && v.ID == prefer {
			add(v)
		}
	}
	for _, v := range views {
		if v.LibraryID == frontend.LibraryMovies || v.LibraryID == frontend.LibraryShows {
			add(v)
		}
	}
	for _, v := range views {
		add(v)
	}
	if sr, ok := i.host.Experience.(frontend.LibraryScopeReader); ok {
		res.Members = sr.LibraryMembers
	}
	return res, true
}

// primeTitleLibraries resolves a page's libraries in one pass and carries
// the result through rendering, including titles without a library match.
func (i *instance) primeTitleLibraries(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) *http.Request {
	if !slices.ContainsFunc(titles, hasCatalogueLibraryParent) {
		return r
	}
	var resolved map[frontend.RatingKey]frontend.LibraryID
	if res, ok := i.titleLibraries(r, viewer); ok {
		resolved = res.Resolve(r.Context(), titles)
	}
	return r.WithContext(context.WithValue(r.Context(), titlePageLibrariesKey{}, resolved))
}

// attachTitleLibrary sets a movie's or show's ParentId to the library that
// lists it. A title no candidate lists keeps what the item already carries.
func (i *instance) attachTitleLibrary(r *http.Request, viewer *frontend.Viewer, item map[string]any, title frontend.Title) {
	if r == nil || item == nil || !hasCatalogueLibraryParent(title) {
		return
	}
	resolved, primed := r.Context().Value(titlePageLibrariesKey{}).(map[frontend.RatingKey]frontend.LibraryID)
	if !primed {
		res, ok := i.titleLibraries(r, viewer)
		if !ok {
			return
		}
		resolved = res.Resolve(r.Context(), []frontend.Title{title})
	}
	lib, ok := resolved[title.Key]
	if !ok {
		return
	}
	if id, err := ids.GUID(ids.View, int64(lib)); err == nil {
		item["ParentId"] = id
	}
}

func hasCatalogueLibraryParent(title frontend.Title) bool {
	return (title.Type == frontend.TypeMovie || title.Type == frontend.TypeShow) &&
		!title.Key.IsPluginKey() && !title.Key.IsLocalPersonalKey() && !mbDeclaredNonVideo(title)
}

// The same page consults views for card artwork and again for each item's
// parent library. Resolve the viewer's published views once per request.
func (i *instance) cardLibraryViews(r *http.Request, viewer *frontend.Viewer) ([]frontend.View, error) {
	key := fmt.Sprintf("mb:card-library-views:%p:%d", i, viewer.ID)
	return reqmemo.Do(r.Context(), key, func() ([]frontend.View, error) {
		return i.host.Experience.Views(r.Context(), viewer)
	})
}
