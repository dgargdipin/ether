package frontend

// MergeSearchTitleIdentities keeps the strongest row for each title in first
// match order. The leading group has priority, as descriptive results are
// ranked ahead of keyword results. The returned count describes that prefix
// after duplicates have been removed.
func MergeSearchTitleIdentities(leading, rest []Title) ([]Title, int) {
	if len(leading)+len(rest) == 0 {
		return rest, 0
	}
	items, prefix := MergeSearchTitleKeys(leading, rest)
	items, prefix = distinctSearchTitles(items, prefix, searchCatalogueKey)
	return distinctSearchTitles(items, prefix, searchExternalGUID)
}

// MergeSearchTitleKeys merges rows with the same source key. A caller that
// resolves catalogue identity after applying source policy can defer the
// cross-source identity decisions until then.
func MergeSearchTitleKeys(leading, rest []Title) ([]Title, int) {
	items := make([]Title, 0, len(leading)+len(rest))
	items = append(items, leading...)
	items = append(items, rest...)
	return distinctSearchTitles(items, len(leading), func(t Title) RatingKey { return t.Key })
}

func distinctSearchTitles[K comparable](items []Title, prefix int, identity func(Title) K) ([]Title, int) {
	seen := make(map[K]int, len(items))
	var unknown K
	n, leading := 0, 0
	for i, title := range items {
		key := identity(title)
		if key != unknown {
			if at, exists := seen[key]; exists {
				if (at >= leading || i < prefix) && title.SearchScore > items[at].SearchScore {
					items[at] = title
				}
				continue
			}
			seen[key] = n
		}
		items[n] = title
		n++
		if i < prefix {
			leading++
		}
	}
	clear(items[n:])
	return items[:n], leading
}

func searchCatalogueKey(t Title) RatingKey {
	id := t.IDs.TMDB
	if id == 0 && (t.Key.Kind() == KindMovie || t.Key.Kind() == KindShow) {
		id = t.Key.TMDB()
	}
	if id <= 0 {
		return 0
	}
	switch t.Type {
	case TypeMovie:
		return MovieKey(id)
	case TypeShow:
		return ShowKey(id)
	default:
		return 0
	}
}

type searchTitleGUID struct {
	typ  MediaType
	imdb string
	tvdb int64
}

func searchExternalGUID(t Title) searchTitleGUID {
	// Child rows can carry the series' external IDs.
	if t.Type == TypeMovie || t.Type == TypeShow {
		if t.IDs.IMDB != "" {
			return searchTitleGUID{typ: t.Type, imdb: t.IDs.IMDB}
		}
		if t.IDs.TVDB > 0 {
			return searchTitleGUID{typ: t.Type, tvdb: t.IDs.TVDB}
		}
	}
	return searchTitleGUID{}
}
