package plex

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// Plex section bases beyond the built-in movie/show (spec §6.4). The value
// is the Plex section `type` string a client reads from /library/sections.
const (
	plexBaseMovie  = "movie"
	plexBaseShow   = "show"
	plexBaseArtist = "artist"
	plexBaseAlbum  = "album"
	plexBaseTrack  = "track"
	plexBasePhoto  = "photo"
)

// Plex metadata type numbers for the non-video bases (spec §6.4): the music
// hierarchy is artist -> album -> track, photo is a flat photo album.
const (
	typeNumArtist = 8
	typeNumAlbum  = 9
	typeNumTrack  = 10
	typeNumPhoto  = 13
)

type localPersonalKeyChecker interface {
	IsLocalPersonalKey(frontend.RatingKey) bool
}

// isExpKindKey reports whether k is resolved through Experience (plugin items,
// local personal folders, and local personal videos when LocalPersonal is
// active on Experience) rather than the built-in TMDB catalogue.
func (s *Server) isExpKindKey(k frontend.RatingKey) bool {
	if _, _, ok := k.PluginArtist(); ok {
		return true
	}
	if k.IsPluginKey() {
		return true
	}
	if !k.IsLocalPersonalKey() {
		return false
	}
	if checker, ok := s.exp().(localPersonalKeyChecker); ok {
		return checker.IsLocalPersonalKey(k)
	}
	return k.IsLocalFolderKey()
}

// publishedKindSections returns one Section per Plex-published plugin or
// catalogue library, including the preseeded catalogues. A non-nil empty list
// is authoritative; nil is reserved for legacy hosts without stored libraries.
func (s *Server) publishedKindSections(ctx context.Context) []Section {
	exp := s.exp()
	if exp == nil {
		return nil
	}
	views, err := exp.PublishedViews(ctx)
	if err != nil {
		return []Section{}
	}
	if views == nil {
		return nil
	}
	out := make([]Section, 0, len(views))
	for _, v := range views {
		base, ok := plexBaseForView(v)
		if !ok {
			continue
		}
		id, err := strconv.Atoi(v.ID)
		if err != nil || id <= 0 {
			continue
		}
		var tabKinds []string
		if v.TabsCustomized {
			tabKinds = make([]string, 0, 3)
			for _, tab := range v.Tabs {
				switch tab.Kind {
				case frontend.TabRecommended, frontend.TabLibrary:
					tabKinds = append(tabKinds, tab.Kind)
				case frontend.TabCollections:
					if tab.Facet == "" {
						tabKinds = append(tabKinds, tab.Kind)
					}
				}
			}
		}
		var pluginSorts []string
		for _, sort := range v.Sorts {
			if !strings.HasPrefix(sort, "field:") {
				pluginSorts = append(pluginSorts, sort)
			}
		}
		out = append(out, Section{
			ID:                 id,
			Type:               frontend.MediaType(base),
			Title:              v.Name,
			LibraryID:          frontend.LibraryID(id),
			Mixed:              v.Type == "" && v.PluginID == "",
			GeneratedCatalogue: v.GeneratedCatalogue,
			PluginID:           v.PluginID,
			SpokenAudio:        base == plexBaseArtist && spokenAudioClass(v.Media),
			AuthorFacet:        spokenAuthorFacet(v),
			KindKey:            v.KindKey,
			Subset:             v.Subset,
			PluginSorts:        pluginSorts,
			PluginFacets:       append([]frontend.ViewFacet(nil), v.Facets...),
			ListLevels:         v.ListLevels,
			TabKinds:           tabKinds,
		})
	}
	return out
}

// plexBaseForView maps a published view to its Plex section base, or reports
// false when the library does not publish to Plex. The base is taken from the
// protocol-native presentation the Experience already resolved (View.Native),
// never guessed from the name.
func plexBaseForView(v frontend.View) (string, bool) {
	switch strings.TrimSpace(v.Native) {
	case plexBaseMovie:
		return plexBaseMovie, true
	case plexBaseShow:
		return plexBaseShow, true
	case plexBaseArtist:
		return plexBaseArtist, true
	case plexBasePhoto:
		return plexBasePhoto, true
	}
	return "", false
}

// mergeKindSections appends the published plugin/filter sections to base,
// skipping any id already present so a built-in identity is never replaced.
func mergeKindSections(base []Section, extra []Section) []Section {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[int]bool, len(base))
	for _, sec := range base {
		seen[sec.ID] = true
	}
	out := base
	for _, sec := range extra {
		if seen[sec.ID] {
			continue
		}
		seen[sec.ID] = true
		out = append(out, sec)
	}
	return out
}

// sectionForLibrary returns the section for a library id (spec §6.4).
func (s *Server) sectionForLibrary(id frontend.LibraryID) (Section, bool) {
	return s.sectionForLibraryCtx(context.Background(), id)
}

func (s *Server) sectionForLibraryCtx(ctx context.Context, id frontend.LibraryID) (Section, bool) {
	if !reqmemo.Active(ctx) {
		for _, sec := range s.withLibraryTitles(s.getSectionsCtx(ctx)) {
			if sec.LibraryID == id || frontend.LibraryID(sec.ID) == id {
				return sec, true
			}
		}
		return Section{}, false
	}
	sec, ok := s.sectionsByID(ctx).byLibrary[id]
	return sec, ok
}

// isKindSection reports whether sec is a non-builtin library section (either a
// catalogue-backed custom library or a plugin library) served via
// Experience.LibraryItems.
func isKindSection(sec Section) bool {
	return sec.LibraryID != frontend.LibraryMovies && sec.LibraryID != frontend.LibraryShows && sec.LibraryID != 0
}
