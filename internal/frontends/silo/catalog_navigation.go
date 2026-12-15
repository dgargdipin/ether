package silo

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (i *instance) catalogClientRoutes() error {
	for _, route := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"POST", "/catalog/query", i.queryCatalog},
		{"POST", "/catalog/letters", i.catalogLetters},
		{"GET", "/catalog/filters", i.catalogFilters},
		{"GET", "/catalog/filters/search", i.catalogFilters},
	} {
		if err := i.router.Handle(route.method, "/api/v2"+route.path, route.handler); err != nil {
			return err
		}
	}
	return nil
}

func catalogUnsupported(w http.ResponseWriter, detail string) {
	problem(w, http.StatusNotImplemented, "https://siloserver.org/docs/api/v2/problems/capability_unsupported", "Capability unsupported", detail)
}

func invalidCatalogCursor(w http.ResponseWriter) {
	problem(w, 400, "https://siloserver.org/docs/api/v2/problems/invalid_cursor", "Invalid cursor", "The catalog boundary changed. Restart paging.")
}

func catalogReadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, frontend.ErrNotFound):
		notFound(w)
	case errors.Is(err, frontend.ErrSeekUnavailable):
		invalidCatalogCursor(w)
	case errors.Is(err, frontend.ErrNotAvailable):
		catalogUnsupported(w, "This catalog scope cannot be served by an indexed query.")
	default:
		http.Error(w, "Unavailable", 503)
	}
}

func (i *instance) catalogLetters(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	q, ok := catalogBody(w, r)
	if !ok {
		return
	}
	for field := range q {
		switch field {
		case "library_id", "type", "match", "groups", "order":
		default:
			catalogValidation(w, r, field, "This field is unavailable for the letter index.")
			return
		}
	}
	q.Set("sort", "title")
	query, err := catalogQueryOptions(q, v.ID)
	if err != nil {
		catalogValidation(w, r, "query", err.Error())
		return
	}
	view := ""
	if id := q.Get("library_id"); id != "" {
		library, err := i.collectionLibrary(r, v, id)
		if err != nil {
			catalogReadError(w, err)
			return
		}
		if library.PluginID != "" {
			catalogUnsupported(w, "This library does not expose a title letter index.")
			return
		}
		view = library.ID
	}
	if query.Recursive || len(query.UnservedTypes) != 0 {
		catalogUnsupported(w, "This media type does not expose a title letter index.")
		return
	}
	if len(query.Types) == 0 {
		query.Types = []frontend.MediaType{frontend.TypeMovie, frontend.TypeShow}
	}
	query.CatalogueOnly = true
	buckets, err := i.catalogLetterCounts(r, v, view, query)
	if err != nil {
		catalogReadError(w, err)
		return
	}
	type run struct {
		Letter   string `json:"letter"`
		Position int    `json:"position"`
	}
	type letter struct {
		run
		Count int `json:"count"`
	}
	letters, runs := []letter{}, []run{}
	total, symbols := 0, -1
	for _, bucket := range buckets {
		label := string(bucket.initial)
		if bucket.initial == '~' {
			label = "#"
		}
		start := run{Letter: label, Position: total}
		runs = append(runs, start)
		total += bucket.count
		if label == "#" && symbols >= 0 {
			letters[symbols].Count += bucket.count
		} else {
			if label == "#" {
				symbols = len(letters)
			}
			letters = append(letters, letter{run: start, Count: bucket.count})
		}
	}
	reply(w, 200, map[string]any{"total": total, "letters": letters, "runs": runs})
}

type catalogLetterBucket struct {
	initial rune
	count   int
}

func (i *instance) catalogLetterCounts(r *http.Request, v *frontend.Viewer, view string, query frontend.ItemQuery) ([]catalogLetterBucket, error) {
	query.Offset, query.After, query.Limit = 0, 0, 1
	query.IndexedOnly, query.NoTotal, query.CheapTotal = true, true, true
	query.CatalogueOnly = true
	query.Sort = frontend.SortTitle
	out := []catalogLetterBucket{}
	buckets := []rune("#ABCDEFGHIJKLMNOPQRSTUVWXYZ~")
	if query.Desc {
		slices.Reverse(buckets)
	}
	for _, bucket := range buckets {
		query.Filter.FirstCharacter = string(bucket)
		page, err := i.host.Experience.LibraryItems(r.Context(), v, device(r), view, query)
		if err != nil {
			return nil, err
		}
		if !page.TotalExact {
			return nil, frontend.ErrNotAvailable
		}
		if page.Total == 0 {
			continue
		}
		out = append(out, catalogLetterBucket{initial: bucket, count: page.Total})
	}
	return out, nil
}

// catalogLetterBoundary turns a client position into the range of sort
// titles starting at that letter. The next ordinary page uses its item key.
func (i *instance) catalogLetterBoundary(r *http.Request, v *frontend.Viewer, view string, query frontend.ItemQuery, offset int) (frontend.Filter, int, bool, error) {
	if query.Sort != frontend.SortTitle || query.Recursive || len(query.UnservedTypes) != 0 || view == "" {
		return query.Filter, 0, false, nil
	}
	buckets, err := i.catalogLetterCounts(r, v, view, query)
	if errors.Is(err, frontend.ErrNotAvailable) {
		return query.Filter, 0, false, nil
	}
	if err != nil {
		return query.Filter, 0, false, err
	}
	filter := query.Filter
	var total int
	found := false
	for _, bucket := range buckets {
		if total == offset {
			found = true
			b := bucket.initial
			switch {
			case query.Desc && b == '#':
				filter.NameLessThan = "a"
			case query.Desc && b != '~':
				filter.NameLessThan = string(b + 1)
				if b == 'Z' {
					filter.NameLessThan = "{"
				}
			case !query.Desc && b == '~':
				filter.NameStartsWithOrGreater = "{"
			case !query.Desc && b != '#':
				filter.NameStartsWithOrGreater = string(b)
			}
		}
		total += bucket.count
	}
	return filter, total, found, nil

}

var siloCatalogFacets = []struct{ wire, plural, engine string }{
	{"genre", "genres", "genre"},
	{"studio", "studios", "studio"},
	{"network", "networks", "network"},
	{"country", "countries", "country"},
	{"original_language", "original_languages", "language"},
	{"content_rating", "content_ratings", "contentRating"},
	{"author", "authors", "author"},
	{"narrator", "narrators", "narrator"},
	{"series", "series", "series"},
}

func (i *instance) catalogFilters(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	reader, ok := i.host.Experience.(frontend.FilterFacetReader)
	if !ok {
		catalogUnsupported(w, "Indexed facets are unavailable.")
		return
	}
	q := r.URL.Query()
	if source := q.Get("source"); source != "" && source != "query" {
		catalogUnsupported(w, "Facet vocabulary for this source is unavailable.")
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		catalogReadError(w, err)
		return
	}
	explicit := q.Get("library_id")
	wanted := map[string]bool{}
	libraries := q["library_ids"]
	if len(libraries) > 200 {
		invalidQuery(w, "library_ids", "Expected at most 200 libraries.")
		return
	}
	if explicit != "" {
		libraries = append(slices.Clone(libraries), explicit)
	}
	for _, id := range libraries {
		native, err := i.nativeID(r.Context(), "library", id)
		if err == nil {
			wanted[native] = true
		}
	}
	media := q.Get("type")
	var scoped []frontend.View
	for _, view := range views {
		if len(libraries) != 0 && !wanted[view.ID] {
			continue
		}
		if view.PluginID == "" && catalogFacetMedia(view, media) {
			scoped = append(scoped, view)
		}
	}
	read := func(name string) ([]frontend.FacetValue, error) {
		values := map[string]frontend.FacetValue{}
		for _, view := range scoped {
			facets, err := reader.FilterFacets(frontend.WithIndexedFacetReads(r.Context()), v, device(r), view.ID, name)
			if errors.Is(err, frontend.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, facet := range facets {
				found := values[facet.Key]
				facet.Count += found.Count
				values[facet.Key] = facet
			}
		}
		facets := make([]frontend.FacetValue, 0, len(values))
		for _, facet := range values {
			facets = append(facets, facet)
		}
		slices.SortFunc(facets, func(a, b frontend.FacetValue) int { return strings.Compare(a.Key, b.Key) })
		return facets, nil
	}
	selected := q.Get("facet")
	if strings.HasSuffix(r.URL.Path, "/search") {
		for _, facet := range siloCatalogFacets {
			if facet.wire != selected {
				continue
			}
			limit := 20
			if q.Has("limit") {
				limit, err = catalogInt(q, "limit", 1, 100)
				if err != nil {
					invalidQuery(w, "limit", err.Error())
					return
				}
			}
			facets, err := read(facet.engine)
			if err != nil {
				catalogReadError(w, err)
				return
			}
			reply(w, 200, catalogFacetMatches(facets, q.Get("q"), limit))
			return
		}
		invalidQuery(w, "facet", "Unknown catalog facet.")
		return
	}
	out := map[string]any{}
	for _, facet := range siloCatalogFacets {
		facets, err := read(facet.engine)
		if err != nil {
			catalogReadError(w, err)
			return
		}
		names := make([]string, 0, len(facets))
		for _, value := range facets {
			names = append(names, value.Key)
		}
		out[facet.plural] = names
	}
	if q.Get("skip_technical") != "true" {
		out["technical"] = map[string][]string{"resolutions": {}, "audio_languages": {}, "subtitle_languages": {}}
	}
	reply(w, 200, out)
}

func catalogFacetMedia(view frontend.View, media string) bool {
	switch catalogMediaType(media) {
	case "":
		return true
	case "video", "video_with_episodes":
		return view.PluginID == "" && (view.Type == frontend.TypeMovie || view.Type == frontend.TypeShow)
	case "movie":
		return view.Type == frontend.TypeMovie
	case "series", "episode":
		return view.Type == frontend.TypeShow
	default:
		return view.KindKey == media
	}
}

func catalogFacetMatches(facets []frontend.FacetValue, search string, limit int) map[string]any {
	prefix := strings.ToLower(strings.TrimSpace(search))
	matches := []string{}
	ranked := []frontend.FacetValue{}
	for _, facet := range facets {
		name := strings.ToLower(facet.Key)
		if prefix == "" {
			ranked = append(ranked, facet)
		} else if strings.HasPrefix(name, prefix) {
			matches = append(matches, facet.Key)
			ranked = append(ranked, facet)
		} else if slices.ContainsFunc(strings.Fields(name), func(word string) bool { return strings.HasPrefix(word, prefix) }) {
			ranked = append(ranked, facet)
		}
	}
	slices.Sort(matches)
	slices.SortFunc(ranked, func(a, b frontend.FacetValue) int {
		ra, rb := strings.EqualFold(a.Key, prefix), strings.EqualFold(b.Key, prefix)
		if ra != rb {
			if ra {
				return -1
			}
			return 1
		}
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(a.Key, b.Key)
	})
	values := make([]map[string]any, 0, min(limit, len(ranked)))
	for _, f := range ranked[:min(limit, len(ranked))] {
		values = append(values, map[string]any{"value": f.Key, "count": f.Count})
	}
	return map[string]any{"matches": matches[:min(limit, len(matches))], "has_more": len(matches) > limit, "values": values, "values_has_more": len(ranked) > limit}
}
