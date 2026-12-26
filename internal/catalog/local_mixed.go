package catalog

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// AllowsLocalTitleRanks reports whether catalogue rules can use the complete
// admitted local membership ordered by the persisted title key.
func (c *Catalog) AllowsLocalTitleRanks(ctx context.Context, f core.Filter, viewer int64) bool {
	if localLibrarySource(f) == "" || !c.libraryViewerPolicy(ctx, f, viewer, false).Passive() {
		return false
	}
	if len(f.ExtraRules) == 0 && (f.ExtraFallback == "" || f.ExtraFallback == "show") {
		return true
	}
	extra, err := c.compileLibraryRulesModeForViewer(ctx, f.ExtraRules, f.ExtraFallback, false, viewer)
	return err == nil && c.libraryBrowsePolicy(ctx, f, extra).Passive()
}

// CachedAdmittedLocalTitles hydrates catalogue keys already selected by local
// membership and policy. A matched file supplies release admission; cached
// titles still go through the adult and season checks.
func (c *Catalog) CachedAdmittedLocalTitles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return c.cachedProjectedTitles(ctx, keys, c.visibleLocalTitle)
}

// LocalLibraryTitles checks local membership and browse policy for a set of
// keys, then hydrates the admitted keys from title snapshots.
func (c *Catalog) LocalLibraryTitles(ctx context.Context, f core.Filter, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if len(keys) == 0 || localLibrarySource(f) == "" {
		return map[core.RatingKey]core.Title{}, nil
	}
	f.IncludeKeys = keys
	matched, err := c.matchTitleKeys(ctx, c.metadataReader(ctx), f)
	if err != nil {
		return nil, err
	}
	admitted := make([]core.RatingKey, 0, len(matched))
	for key := range matched {
		admitted = append(admitted, key)
	}
	return c.CachedAdmittedLocalTitles(ctx, admitted)
}

// LocalSearchMemberships finds local matches in the bounded title search
// window. The caller must apply each library's viewer policy before exposing
// the titles. Membership probes use the key-first partial index from localmedia.
func (c *Catalog) LocalSearchMemberships(ctx context.Context, query string, sources []string, limit int) (map[string]map[core.RatingKey]float64, error) {
	return c.localSearchMemberships(ctx, query, sources, limit, false)
}

// LocalMovieSearchMemberships adds stored ID matches and the trailing-year
// retry for Vela's movie search. Neither path needs a provider lookup.
func (c *Catalog) LocalMovieSearchMemberships(ctx context.Context, query string, sources []string, limit int) (map[string]map[core.RatingKey]float64, error) {
	return c.localSearchMemberships(ctx, query, sources, limit, true)
}

func (c *Catalog) localSearchMemberships(ctx context.Context, query string, sources []string, limit int, movieOnly bool) (map[string]map[core.RatingKey]float64, error) {
	if len(sources) == 0 || limit <= 0 || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if movieOnly {
		id := parseSearchTitleID(query)
		if id.valid() || id.rejectedLink {
			source, value := "", ""
			switch {
			case id.imdb != "":
				source, value = "imdb", id.imdb
			case id.tmdb != 0 && id.typ != core.TypeShow:
				source, value = "tmdb", strconv.FormatInt(id.tmdb, 10)
			default:
				return nil, nil
			}
			keys, err := c.KeysByProviderID(ctx, source, value, []core.MediaType{core.TypeMovie})
			if err != nil {
				return nil, err
			}
			scores := make(map[core.RatingKey]float64, len(keys))
			for _, key := range keys {
				scores[key] = 1
			}
			return c.localSearchKeyMemberships(ctx, sources, keys, scores)
		}
	}
	keys, scores, err := c.localSearchNameKeys(ctx, query, limit, movieOnly)
	if err != nil {
		return nil, err
	}
	hits, err := c.localSearchKeyMemberships(ctx, sources, keys, scores)
	if err != nil || len(hits) > 0 || !movieOnly {
		return hits, err
	}
	if title, year := searchTitleYear(query); year != 0 {
		keys, scores, err = c.localSearchNameKeys(ctx, title, limit, true)
		if err != nil {
			return nil, err
		}
		return c.localSearchKeyMemberships(ctx, sources, keys, scores)
	}
	return hits, nil
}

func (c *Catalog) localSearchNameKeys(ctx context.Context, query string, limit int, movieOnly bool) ([]core.RatingKey, map[core.RatingKey]float64, error) {
	sq := parseSearchQuery(query)
	var keys []core.RatingKey
	var scores map[core.RatingKey]float64
	if c.searchIndex(ctx, !noReadWait(ctx)) != nil {
		keys, scores, _ = c.searchKeys(sq, true, !movieOnly, limit, true)
	} else {
		// The normal cold-search fallback is shared across all libraries.
		types := "'movie','show'"
		if movieOnly {
			types = "'movie'"
		}
		items, err := c.searchLiteral(ctx, query, types, 0, limit*2, true, true, true, false, nil, false)
		if err != nil {
			return nil, nil, err
		}
		scores = make(map[core.RatingKey]float64, len(items))
		for i := range items {
			keys = append(keys, items[i].Key)
			scores[items[i].Key] = scoreSearchText(sq, &items[i])
		}
	}
	return keys, scores, nil
}

func (c *Catalog) localSearchKeyMemberships(ctx context.Context, sources []string, keys []core.RatingKey, scores map[core.RatingKey]float64) (map[string]map[core.RatingKey]float64, error) {
	out := make(map[string]map[core.RatingKey]float64)
	if len(keys) == 0 {
		return out, nil
	}
	membership, args := c.keyMembership("m.canonical_key", false, keys)
	for _, source := range sources {
		args = append(args, source)
	}
	rows, err := c.db.QueryContext(ctx, `SELECT m.canonical_key, m.source_id FROM libraries_search_local_titles m
		WHERE `+searchWithoutAlias("m.canonical_key")+` AND `+membership+`
		AND source_id IN (`+placeholders(len(sources))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var source string
		if err := rows.Scan(&key, &source); err != nil {
			return nil, err
		}
		if out[source] == nil {
			out[source] = make(map[core.RatingKey]float64)
		}
		out[source][key] = scores[key]
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// localSearchScope limits the release exemption to an explicitly scoped
// Local folders library. A stored catalogue row alone does not imply a file.
func localSearchScope(ctx context.Context) (core.Filter, bool) {
	f, ok := core.LibraryVisibilityScope(ctx)
	return f, ok && localLibrarySource(f) != ""
}

// filterLocalSearchTitles checks the bounded candidate window against the same
// SQL as browse, including the local child membership and library rules.
func (c *Catalog) filterLocalSearchTitles(ctx context.Context, f core.Filter, items []core.Title) ([]core.Title, error) {
	byType := make(map[core.MediaType][]core.RatingKey)
	for _, title := range items {
		byType[title.Type] = append(byType[title.Type], title.Key)
	}
	admitted := make(map[core.RatingKey]bool, len(items))
	for typ, keys := range byType {
		f.Type = typ
		f.IncludeKeys = keys
		matched, err := c.matchTitleKeys(ctx, c.metadataReader(ctx), f)
		if err != nil {
			return nil, err
		}
		for key := range matched {
			admitted[key] = true
		}
	}
	return slices.DeleteFunc(items, func(t core.Title) bool { return !admitted[t.Key] }), nil
}
