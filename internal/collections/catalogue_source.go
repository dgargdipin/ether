package collections

import (
	"context"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

// CatalogueSync is one catalogue-source sync: the matched titles, how many
// items the list read and the most it was allowed to read. Listed reaching
// Limit means the list may hold more than this sync took.
type CatalogueSync struct {
	ArrItems []ArrItem
	Titles   []core.Title
	Listed   int
	Limit    int
}

// Capped reports whether the sync stopped at its limit.
func (s CatalogueSync) Capped() bool { return s.Limit > 0 && s.Listed >= s.Limit }

// GatherCatalogueSource reuses the installed list-source adapter, including its
// paging and external-ID matching. How many items it reads is the list's
// granted size (what the plugin declares, or what the owner set in the
// plugin's limits); nothing here caps it further. Only a background
// catalogue-source sync invokes it. kind is the list-source kind id, label
// names the list for the owner, and mediaType is "movie" or "show".
func (s *Service) GatherCatalogueSource(ctx context.Context, kind, label, mediaType string) (CatalogueSync, error) {
	k, ok := s.kindRegistry().Lookup(kind)
	if !ok {
		return CatalogueSync{}, fmt.Errorf("%s isn't loaded on this server yet; turn its plugin off and on again in Plugins, or restart Ether", label)
	}
	gatherKind := "movie"
	if mediaType == string(core.TypeShow) {
		gatherKind = "tv"
	}
	src := core.CollectionSource{Kind: kind}
	g := &Gather{Strict: true, Ctx: ctx, Svc: s, Spec: &core.CollectionSpec{}, Src: src, Kinds: []string{gatherKind}}
	k.Gather(g)
	if err := ctx.Err(); err != nil {
		return CatalogueSync{}, err
	}
	return CatalogueSync{Titles: g.Titles(), Listed: g.Listed, Limit: g.Limit}, g.Res.err
}

// LibrarySourceDescriptors projects the collection registry into library sources.
// The whole catalogue already has native library sources. Friends' watchlists
// depend on collection-specific account and viewer settings.
func LibrarySourceDescriptors() []extend.Descriptor {
	out := defaultKinds.Descriptors()
	return slices.DeleteFunc(out, func(d extend.Descriptor) bool {
		return !librarySourceKind(d.ID)
	})
}

func librarySourceKind(id string) bool {
	_, ok := defaultKinds.Lookup(id)
	return ok && id != "catalog" && id != "friendsWatchlist"
}

const LibrarySourceLimit = 500

func LibrarySourceMediaTypes(kind string) []string {
	switch kind {
	case "tmdbNetwork":
		return []string{"show"}
	case "tmdbCollection", "stevenlu", "letterboxdList":
		return []string{"movie"}
	default:
		return []string{"movie", "show"}
	}
}

func ValidateLibrarySource(source core.CollectionSource, mediaType string) error {
	if !librarySourceKind(source.Kind) || !slices.Contains(LibrarySourceMediaTypes(source.Kind), mediaType) {
		return fmt.Errorf("unsupported library source or media type")
	}
	kind, _ := defaultKinds.Lookup(source.Kind)
	var invalid ValidationError
	kind.Validate(&invalid, "source", source)
	if len(source.Keys) > LibrarySourceLimit {
		invalid.Add("source.keys", "choose up to 500 titles")
	}
	if source.MediaType != "" && source.MediaType != mediaType {
		invalid.Add("source.mediaType", "must match the library")
	}
	if len(invalid.Fields) > 0 {
		return &invalid
	}
	return nil
}

// GatherLibrarySource runs the same source as the collection builder, for
// one library media type and within a bounded number of titles.
func (s *Service) GatherLibrarySource(ctx context.Context, source core.CollectionSource, mediaType string) (CatalogueSync, error) {
	kind, ok := s.kindRegistry().Lookup(source.Kind)
	if !ok {
		return CatalogueSync{}, fmt.Errorf("library source unavailable")
	}
	gatherKind := "movie"
	if mediaType == "show" {
		gatherKind = "tv"
	}
	spec := &core.CollectionSpec{MediaType: mediaType}
	g := &Gather{Strict: true, Ctx: ctx, Svc: s, Spec: spec, Src: source, Kinds: []string{gatherKind}, Want: LibrarySourceLimit}
	kind.Gather(g)
	if g.Res.err != nil {
		return CatalogueSync{}, g.Res.err
	}
	if err := ctx.Err(); err != nil {
		return CatalogueSync{}, err
	}
	keys := slices.DeleteFunc(g.Res.keys, func(key core.RatingKey) bool {
		return coreType(gatherKind) != keyMediaType(key)
	})
	g.Res.titles = append(g.Res.titles, s.titlesFor(ctx, keys)...)
	if err := ctx.Err(); err != nil {
		return CatalogueSync{}, err
	}
	titles := slices.DeleteFunc(g.Res.titles, func(t core.Title) bool { return string(t.Type) != mediaType })
	listed := len(titles)
	return CatalogueSync{Titles: titles[:min(listed, LibrarySourceLimit)], Listed: listed, Limit: LibrarySourceLimit}, nil
}

func keyMediaType(key core.RatingKey) core.MediaType {
	if key.Kind() == core.KindShow {
		return core.TypeShow
	}
	return core.TypeMovie
}
