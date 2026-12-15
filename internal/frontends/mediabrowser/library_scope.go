package mediabrowser

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// libraryParents accepts the view selectors used by MediaBrowser clients.
// Repeated or conflicting selectors must never fall through to global browse.
func libraryParents(r *http.Request) []string {
	q := r.URL.Query()
	parents := route.Query(q, "ParentId")
	for _, name := range []string{"TopParentId", "LibraryId"} {
		values := route.Query(q, name)
		if name == "LibraryId" && len(values) == 1 {
			if n, err := ids.ParseDecimal(values[0]); err == nil && n > 0 {
				if guid, err := ids.GUID(ids.View, n); err == nil {
					values = []string{guid}
				}
			}
		}
		if len(values) == 1 && values[0] == "" {
			continue
		}
		if len(parents) == 1 && len(values) == 1 {
			if parents[0] == "" || strings.EqualFold(parents[0], jellyfinRootID()) {
				parents = values
				continue
			}
			if strings.EqualFold(parents[0], values[0]) {
				continue
			}
		}
		parents = append(parents, values...)
	}
	return parents
}

// facetView returns a nonempty, unresolvable view for a selector that cannot
// name a library. Only the server root and an omitted selector are global.
func facetView(r *http.Request) string {
	view, scoped, valid := parseLibraryParentView(r)
	if valid && !scoped {
		return ""
	}
	if view == "" {
		return "invalid"
	}
	return view
}

func collectionView(r *http.Request) string {
	if parents := libraryParents(r); len(parents) == 1 {
		if n, err := ids.ParseGUID(ids.View, parents[0]); err == nil && n == collectionsViewNumber {
			return ""
		}
	}
	return facetView(r)
}

func firstLibraryParent(r *http.Request) string {
	if parents := libraryParents(r); len(parents) == 1 {
		return parents[0]
	}
	return ""
}

// libraryTitleFilter checks a bounded batch against a published view. The
// membership reader uses the same indexed predicate as catalogue browsing.
func (i *instance) libraryTitleFilter(r *http.Request, v *frontend.Viewer, viewID string, titles []frontend.Title) []frontend.Title {
	if viewID == "" || len(titles) == 0 {
		return titles
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return nil
	}
	for _, view := range views {
		if view.ID != viewID {
			continue
		}
		libraryID, err := ids.ParseDecimal(viewID)
		if err != nil {
			return nil
		}
		if view.PluginID != "" {
			return retainLibraryTitles(titles, func(t frontend.Title) bool {
				return t.LibraryID == frontend.LibraryID(libraryID)
			})
		}
		keys := make([]frontend.RatingKey, len(titles))
		for n, title := range titles {
			keys[n] = libraryMembershipKey(title)
		}
		reader, ok := i.host.Experience.(frontend.LibraryScopeReader)
		if ok {
			members, scoped, err := reader.LibraryMembers(r.Context(), frontend.LibraryID(libraryID), keys)
			if err != nil {
				return nil
			}
			if scoped {
				return retainLibraryTitles(titles, func(t frontend.Title) bool {
					if t.Key.IsLocalPersonalKey() {
						return t.LibraryID == frontend.LibraryID(libraryID)
					}
					return members[libraryMembershipKey(t)]
				})
			}
		}
		if view.Subset {
			return nil
		}
		return retainLibraryTitles(titles, func(t frontend.Title) bool {
			return !t.Key.IsPluginKey() && !t.Key.IsLocalPersonalKey() && (t.Type == view.Type || view.Type == frontend.TypeShow && (t.Type == frontend.TypeEpisode || t.Type == frontend.TypeSeason))
		})
	}
	return nil
}

func libraryMembershipKey(title frontend.Title) frontend.RatingKey {
	if title.ShowKey != 0 && (title.Type == frontend.TypeSeason || title.Type == frontend.TypeEpisode) {
		return title.ShowKey
	}
	return title.Key
}

func retainLibraryTitles(titles []frontend.Title, keep func(frontend.Title) bool) []frontend.Title {
	out := make([]frontend.Title, 0, len(titles))
	for _, title := range titles {
		if keep(title) {
			out = append(out, title)
		}
	}
	return out
}

func (i *instance) libraryAllowsParent(r *http.Request, v *frontend.Viewer, key frontend.RatingKey) bool {
	viewID := facetView(r)
	if viewID == "" {
		return true
	}
	title, ok := i.storedListTitle(r, v, key)
	return ok && len(i.libraryTitleFilter(r, v, viewID, []frontend.Title{title})) > 0
}
