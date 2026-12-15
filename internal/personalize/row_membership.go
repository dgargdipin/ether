package personalize

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// rowLibraryScope resolves a known library to its media type and, when
// configured, its explicit membership. An empty successful result is valid.
func (e *Engine) rowLibraryScope(lib core.PageLibrary, limit int, mediaType func(core.RatingKey) core.MediaType) core.RowKeyScope {
	return core.RowKeyScope{Limit: limit, Match: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		typed := make([]core.RatingKey, 0, len(keys))
		for _, key := range keys {
			if lib.MediaType == "" || mediaType(key) == lib.MediaType {
				typed = append(typed, key)
			}
		}
		if len(typed) == 0 {
			return nil, nil
		}
		if e.opts.LibraryMembers != nil {
			members, _, scoped, err := e.opts.LibraryMembers(ctx, lib.ID, typed)
			if scoped || err != nil {
				return members, err
			}
		}
		members := make(map[core.RatingKey]bool, len(typed))
		for _, key := range typed {
			members[key] = true
		}
		return members, nil
	}}
}

// ownerRowScopes gathers the catalogue libraries used by each placed source.
// Several placements can share a single ordered read and title hydration.
func (e *Engine) ownerRowScopes(pl *pagePlan, user *core.User) (map[string]core.CollectionRowScopes, string) {
	if pl.key != core.PageHome {
		return nil, ""
	}
	type sourceScope struct {
		includeDefault bool
		libraries      map[core.LibraryID]core.PageLibrary
	}
	byID := make(map[string]*sourceScope)
	for _, r := range pl.rules {
		if r.row == nil || r.Status == "off" || r.Gate != "" {
			continue
		}
		var id string
		switch {
		case r.Source == SourceCollection:
			id = r.row.Source.Param("collection", "")
		case r.Source == core.RowSourceSeasonal:
			id = r.seasonalCollection
		case strings.HasPrefix(r.Source, "plugin:"):
			id = core.PluginListRowID(r.Source, r.row.Source.Params)
		}
		if id == "" {
			continue
		}
		req := byID[id]
		if req == nil {
			req = &sourceScope{libraries: make(map[core.LibraryID]core.PageLibrary)}
			byID[id] = req
		}
		if len(r.row.Scope.Libraries) == 0 && !r.row.Scope.PerLibrary {
			req.includeDefault = true
			continue
		}
		libs := pl.scopeLibraries(r.row, user, e.sourceNeeds(r.Source))
		if r.row.Scope.PerLibrary {
			libs = libs[:min(len(libs), core.MaxRowsPerLibraryRow)]
		}
		for _, lib := range libs {
			if lib.Plugin == "" {
				req.libraries[lib.ID] = lib
			}
		}
	}
	requests := make(map[string]core.CollectionRowScopes)
	var sig strings.Builder
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		req := byID[id]
		if len(req.libraries) == 0 {
			continue
		}
		ids := slices.Sorted(maps.Keys(req.libraries))
		var sourceKey strings.Builder
		fmt.Fprintf(&sourceKey, "%t", req.includeDefault)
		for _, libID := range ids {
			fmt.Fprintf(&sourceKey, ":%d:%s", libID, req.libraries[libID].MediaType)
		}
		fmt.Fprintf(&sig, "|%q:%s", id, sourceKey.String())
		requests[id] = core.CollectionRowScopes{
			CacheKey:       sourceKey.String(),
			IncludeDefault: req.includeDefault,
			Libraries:      ids,
			Select: func(ctx context.Context, keys []core.RatingKey, limit int) (core.RowKeySelection, error) {
				scopes := make([]core.RowKeyScope, 0, len(ids))
				for _, id := range ids {
					scopes = append(scopes, e.rowLibraryScope(req.libraries[id], limit, rowKeyMediaType))
				}
				return core.WalkRowKeys(ctx, keys, scopes)
			},
		}
	}
	return requests, sig.String()
}

func rowKeyMediaType(key core.RatingKey) core.MediaType {
	switch key.Kind() {
	case core.KindMovie:
		return core.TypeMovie
	case core.KindShow, core.KindSeason, core.KindEpisode:
		return core.TypeShow
	}
	return ""
}
