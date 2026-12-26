package adapters

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

type spokenLibraryPage struct {
	lib     core.Library
	kind    pluginitems.KindRecord
	parents []core.KindItem
}

type spokenChildPlan struct {
	members bool
	parts   bool
}

func (c *KindCatalog) spokenChildrenPlan(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]pluginitems.KeyedItem, map[core.LibraryID]*spokenLibraryPage, map[core.ItemRef]spokenChildPlan, []pluginitems.SpokenChildScope, error) {
	parents, err := c.items.GetByKeysWithoutArt(ctx, keys)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	byLibrary := make(map[core.LibraryID]*spokenLibraryPage)
	for _, parent := range parents {
		page := byLibrary[parent.LibraryID]
		if page == nil {
			lib, err := c.libs.Get(ctx, parent.LibraryID)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			rec, err := c.items.GetKindByLibrary(ctx, parent.LibraryID)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			page = &spokenLibraryPage{lib: lib, kind: rec}
			byLibrary[parent.LibraryID] = page
		}
		page.parents = append(page.parents, parent.Item)
	}

	plans := make(map[core.ItemRef]spokenChildPlan, len(parents))
	var scopes []pluginitems.SpokenChildScope
	for _, page := range byLibrary {
		refs := make([]core.ItemRef, 0, len(page.parents))
		for _, parent := range page.parents {
			refs = append(refs, parent.Ref)
		}
		visible, err := c.items.FilterDiscoveredRefs(core.WithExplicitSearch(ctx), page.lib, refs)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		page.parents = slices.DeleteFunc(page.parents, func(parent core.KindItem) bool { return !visible[parent.Ref] })
		if len(page.parents) == 0 {
			continue
		}
		policy, err := c.items.DiscoveryPolicy(ctx, page.lib)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		byLevel := make(map[string]*pluginitems.SpokenChildScope)
		for _, item := range page.parents {
			scope, known := byLevel[item.Level]
			if !known {
				level, _, _ := page.kind.Decl.Level(item.Level)
				q := frontend.ItemQuery{}
				title := pluginitems.Project(item, page.kind.Decl, page.lib.Present)
				if title.Type == core.TypeShow {
					q.Level = title.PrimaryChildLevel
				}
				levels, filtering, _ := resolveChildLevelsForQuery(page.kind.Decl, page.lib.Present, item.Level, q)
				if !filtering || len(levels) > 0 {
					scope = &pluginitems.SpokenChildScope{Library: page.lib.ID, Levels: levels, Policy: policy, Members: level.Members, Parts: !level.Members && !filtering}
				}
				byLevel[item.Level] = scope
			}
			if scope != nil {
				scope.Parents = append(scope.Parents, item.Ref)
				plans[item.Ref] = spokenChildPlan{scope.Members, scope.Parts}
			}
		}
		for _, scope := range byLevel {
			if scope != nil {
				scopes = append(scopes, *scope)
			}
		}
	}

	return parents, byLibrary, plans, scopes, nil
}

func (c *KindCatalog) SpokenChildrenPage(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]experience.SpokenChildrenPage, error) {
	parents, byLibrary, plans, scopes, err := c.spokenChildrenPlan(ctx, keys)
	if err != nil {
		return nil, err
	}
	children, err := c.items.ReadSpokenChildren(ctx, scopes)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]experience.SpokenChildrenPage, len(parents))
	var probeKeys []core.RatingKey
	var fallback []core.RatingKey
	for _, page := range byLibrary {
		items := slices.Clone(page.parents)
		for _, item := range page.parents {
			tracks := children[item.Ref].Items
			if !plans[item.Ref].members && strings.HasPrefix(kindBrowseSort(page.kind, page.lib, core.SortIndex, false), "track_order:") {
				slices.SortStableFunc(tracks, func(a, b core.KindItem) int {
					if order := strings.Compare(a.TrackOrder, b.TrackOrder); order != 0 {
						return order
					}
					return strings.Compare(string(a.Ref), string(b.Ref))
				})
			}
			items = append(items, tracks...)
		}
		titles := c.projectItems(ctx, page.kind, page.lib, items)
		at := len(page.parents)
		for i, item := range page.parents {
			parent := titles[i]
			n := len(children[item.Ref].Items)
			tracks := titles[at : at+n : at+n]
			at += n
			if plans[item.Ref].members {
				for j := range tracks {
					tracks[j].ItemIndex, tracks[j].Disc = j+1, 0
				}
			}
			out[parent.Key] = experience.SpokenChildrenPage{
				Parent: experience.PluginItemView{Title: parent, Library: page.lib},
				Tracks: tracks,
			}
			if n == 0 && plans[item.Ref].parts {
				fallback = append(fallback, parent.Key)
				if needsAudioChapterProbe(parent) {
					probeKeys = append(probeKeys, parent.Key)
				}
			}
		}
	}
	var probes map[core.RatingKey]core.MediaInfo
	if len(probeKeys) > 0 && c.cachedAudioProbes != nil {
		probes = c.cachedAudioProbes(ctx, probeKeys)
	}
	for _, key := range fallback {
		parent := out[key]
		item := parents[key].Item
		page := byLibrary[parents[key].LibraryID]
		title := parent.Parent.Title
		chapterTitle := title
		if len(probes[key].Chapters) > 0 {
			chapterTitle = withAudioChapterProbe(title, probes[key])
		}
		parent.Tracks = chapterTracks(chapterTitle)
		if len(parent.Tracks) == 0 {
			if parts := syntheticAudiobookParts(item, title); len(parts) > 1 {
				for _, part := range parts {
					if track, ok := buildSyntheticPartTitle(title, part); ok {
						parent.Tracks = append(parent.Tracks, track)
					}
				}
			}
		}
		if len(parent.Tracks) == 0 && item.Playable && item.Unavailable == nil {
			for _, part := range children[item.Ref].Parts {
				parent.Tracks = append(parent.Tracks, projectPartTitle(page.kind, page.lib, title, part))
			}
			if len(parent.Tracks) == 0 && flatPlayableAlbum(page.kind.Decl, page.lib.Present) {
				parent.Tracks = append(parent.Tracks, flatAlbumIncarnation(title))
			}
		}
		out[key] = parent
	}
	return out, nil
}

func (c *KindCatalog) SpokenHomeFacts(ctx context.Context, keys, visible []core.RatingKey, viewer int64) (map[core.RatingKey]core.SpokenHomeBook, error) {
	_, _, _, scopes, err := c.spokenChildrenPlan(ctx, keys)
	if err != nil {
		return nil, err
	}
	return c.items.ReadSpokenHomeFacts(ctx, scopes, viewer, visible)
}
