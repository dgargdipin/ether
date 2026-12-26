package adapters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

func (c *KindCatalog) readChildParts(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, item core.KindItem, q frontend.ItemQuery, cursor string, limit int) (experience.PluginBrowsePage, error) {
	parent := c.projectItems(ctx, rec, lib, []core.KindItem{item})[0]
	prefix := "part:"
	var titles []core.Title
	if q.SplitAudioChapters && (cursor == "" || strings.HasPrefix(cursor, "chapter:")) {
		titles = chapterTracks(c.withCachedAudioChapters(parent))
		if len(titles) > 0 {
			prefix = "chapter:"
		}
	}
	if len(titles) == 0 && !strings.HasPrefix(cursor, "stored-part:") && !strings.HasPrefix(cursor, "chapter:") {
		if parts := syntheticAudiobookParts(item, parent); len(parts) > 1 {
			for _, part := range parts {
				if title, ok := buildSyntheticPartTitle(parent, part); ok {
					titles = append(titles, title)
				}
			}
		}
	}
	if len(titles) == 0 && !strings.HasPrefix(cursor, "part:") && limit != 0 && item.Playable && item.Unavailable == nil {
		prefix = "stored-part:"
		if parts, err := c.items.ListParts(ctx, item.Ref); err == nil {
			for _, part := range parts {
				titles = append(titles, projectPartTitle(rec, lib, parent, part))
			}
		}
		if len(titles) == 0 && cursor == "" && flatPlayableAlbum(rec.Decl, lib.Present) {
			titles = append(titles, flatAlbumIncarnation(parent))
		}
	}
	if q.Sort.IsLastViewed() {
		if err := c.items.LoadTitleHistory(ctx, core.CatalogViewerID(ctx), titles); err != nil {
			return experience.PluginBrowsePage{}, err
		}
	}
	if q.Sort.IsLastViewed() || q.Sort == core.SortUpdated {
		experience.SortBrowseTimes(titles, q)
	}
	offset, _ := strconv.Atoi(strings.TrimPrefix(cursor, prefix))
	if core.ExactListingTotal(ctx) && cursor == "" {
		offset = q.Offset
	}
	if limit <= 0 {
		limit = pluginitems.DefaultBrowseLimit
	}
	start, end := paging.Bounds(len(titles), max(0, offset), min(limit, pluginitems.MaxBrowseLimit))
	next := ""
	if end < len(titles) {
		next = prefix + strconv.Itoa(end)
	}
	return experience.PluginBrowsePage{
		Items: titles[start:end], Total: len(titles), TotalExact: true, NextCursor: next,
	}, nil
}

const recursiveChildPrefix = "descendants:"

type recursiveChildFrame struct {
	Parent core.ItemRef `json:"p"`
	Cursor string       `json:"c,omitempty"`
	Done   bool         `json:"d,omitempty"`
}

type recursiveChildPosition struct {
	Frames []recursiveChildFrame `json:"f"`
	Seen   int                   `json:"n,omitempty"`
	Skip   int                   `json:"s,omitempty"`
}

func (c *KindCatalog) readRecursiveChildren(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, parent core.KindItem, q frontend.ItemQuery, query pluginitems.BrowseQuery, targetLevels map[string]bool) (pluginitems.BrowsePage, error) {
	position := recursiveChildPosition{Frames: []recursiveChildFrame{{Parent: parent.Ref}}}
	if raw, ok := strings.CutPrefix(query.Cursor, recursiveChildPrefix); ok {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(data, &position) != nil ||
			len(position.Frames) == 0 || len(position.Frames) > len(rec.Decl.Levels)+1 ||
			position.Frames[0].Parent != parent.Ref || position.Seen < 0 || position.Skip < 0 {
			return pluginitems.BrowsePage{}, core.ErrNotFound
		}
		refs := make([]core.ItemRef, 0, len(position.Frames)-1)
		for _, frame := range position.Frames[1:] {
			refs = append(refs, frame.Parent)
		}
		if len(refs) > 0 {
			entries, err := c.items.GetByRefs(ctx, refs)
			if err != nil {
				return pluginitems.BrowsePage{}, err
			}
			for i, ref := range refs {
				entry, ok := entries[ref]
				predecessor := position.Frames[i].Parent
				if !ok || entry.LibraryID != lib.ID || entry.Item.ParentID != predecessor.External() {
					return pluginitems.BrowsePage{}, core.ErrNotFound
				}
			}
		}
	} else if offset, err := strconv.Atoi(query.Cursor); err == nil {
		position.Skip = max(0, offset)
	}
	limit := query.Limit
	if limit <= 0 {
		limit = pluginitems.DefaultBrowseLimit
	}
	limit = min(limit, pluginitems.MaxBrowseLimit)
	budget := 2500
	if q.ChildScanLimit > 0 {
		budget = min(budget, q.ChildScanLimit)
	}
	kindMedia := ResolveKindMediaClass(rec.Decl, lib.Present)
	parentMedia := rec.Decl.EffectiveLevelMedia(parent.Level, kindMedia)
	page := pluginitems.BrowsePage{}
	query.Levels, query.Sort, query.NoTotal = nil, kindBrowseSort(rec, lib, core.SortIndex, false), true
	for len(position.Frames) > 0 {
		frame := &position.Frames[len(position.Frames)-1]
		if frame.Done {
			position.Frames = position.Frames[:len(position.Frames)-1]
			continue
		}
		if budget == 0 || len(page.Items) == limit {
			break
		}
		query.ParentRef, query.Cursor = frame.Parent, frame.Cursor
		query.Limit = min(budget, 200, max(1, limit-len(page.Items)+min(position.Skip, 200)))
		children, err := c.items.Browse(ctx, query)
		if err != nil {
			return pluginitems.BrowsePage{}, err
		}
		// Charge the fetched window even when descending interrupts it.
		budget -= max(1, len(children.Items))
		frame.Done = len(children.Items) == 0
		for i, item := range children.Items {
			frame.Cursor = pluginitems.ChildIndexCursor(item, query.Sort)
			frame.Done = i == len(children.Items)-1 && children.NextCursor == ""
			matchingMedia := targetLevels != nil || rec.Decl.EffectiveLevelMedia(item.Level, kindMedia) == parentMedia
			container := rec.Decl.HasChildLevels(item.Level) && (!item.Playable || q.ChildScanLimit > 0)
			if matchingMedia && ((targetLevels == nil && !container) || targetLevels[item.Level]) {
				position.Seen++
				if position.Skip > 0 {
					position.Skip--
				} else {
					page.Items = append(page.Items, item)
				}
			}
			if matchingMedia && container && len(position.Frames) <= len(rec.Decl.Levels) {
				position.Frames = append(position.Frames, recursiveChildFrame{Parent: item.Ref})
				break
			}
			if len(page.Items) == limit {
				break
			}
		}
	}

	page.Total = position.Seen
	page.TotalExact = len(position.Frames) == 0
	if !page.TotalExact {
		data, err := json.Marshal(position)
		if err != nil {
			return pluginitems.BrowsePage{}, err
		}
		page.NextCursor = recursiveChildPrefix + base64.RawURLEncoding.EncodeToString(data)
		page.Total++
	}
	if q.Sort.IsLastViewed() && len(page.Items) > 0 {
		if err := c.items.LoadItemHistory(ctx, lib.ID, core.CatalogViewerID(ctx), page.Items); err != nil {
			return pluginitems.BrowsePage{}, err
		}
	}
	return page, nil
}
