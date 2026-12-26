package adapters

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// VisitPlaylistChildren walks one stored subtree breadth-first. It projects
// playable leaves once and stops as soon as the visitor rejects an overflow.
func (c *KindCatalog) VisitPlaylistChildren(ctx context.Context, parent core.RatingKey, recursive bool, scanLimit, remaining int, visit func([]experience.PluginItemView) (int, error)) (int, error) {
	if scanLimit <= 0 {
		return 0, frontend.ErrPlaylistTooLarge
	}
	root, libID, err := c.items.GetByKey(ctx, parent)
	if err != nil {
		return 0, err
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return 0, err
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return 0, err
	}
	level, _, _ := rec.Decl.Level(root.Level)
	if level.Members {
		return c.visitPlaylistMembers(ctx, root.Ref, scanLimit, remaining, visit)
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return 0, err
	}
	recursive = recursive && hasGrandchildLevels(rec.Decl, root.Level)
	kindMedia := ResolveKindMediaClass(rec.Decl, lib.Present)
	parentMedia := rec.Decl.EffectiveLevelMedia(root.Level, kindMedia)
	queue := []core.ItemRef{root.Ref}
	scanned := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		var after core.KindItem
		for {
			limit := playlistChildBatchSize(scanLimit-scanned, remaining)
			if limit == 0 {
				return scanned, frontend.ErrPlaylistTooLarge
			}
			items, more, err := c.items.StoredChildrenAfter(ctx, libID, cur, after, limit, kindMedia == core.MediaClassMusic)
			if err != nil {
				return scanned, err
			}
			if more {
				after = items[len(items)-1]
			}
			scanned += len(items)
			// Charge hidden rows to the same budget before applying plugin
			// visibility, so a restrictive rule cannot lengthen the scan.
			var visible map[core.ItemRef]bool
			if !policy.Passive() {
				refs := make([]core.ItemRef, len(items))
				for i, item := range items {
					refs[i] = item.Ref
				}
				visible, err = c.items.FilterDiscoveredRefs(ctx, lib, refs)
				if err != nil {
					return scanned, err
				}
			}
			leaves := items[:0]
			for _, item := range items {
				if visible != nil && !visible[item.Ref] {
					continue
				}
				if recursive && rec.Decl.EffectiveLevelMedia(item.Level, kindMedia) != parentMedia {
					continue
				}
				if recursive && !item.Playable && rec.Decl.HasChildLevels(item.Level) {
					queue = append(queue, item.Ref)
				}
				if item.Playable && item.Unavailable == nil && levelIsPlayable(rec.Decl, item.Level) {
					leaves = append(leaves, item)
				}
			}
			if len(leaves) > 0 {
				titles := c.projectItems(ctx, rec, lib, leaves)
				children := make([]experience.PluginItemView, len(titles))
				for i, title := range titles {
					children[i] = experience.PluginItemView{Library: lib, Title: title, Playable: true}
				}
				remaining, err = visit(children)
				if err != nil {
					return scanned, err
				}
			}
			if !more {
				break
			}
		}
	}
	return scanned, nil
}

func (c *KindCatalog) visitPlaylistMembers(ctx context.Context, ref core.ItemRef, scanLimit, remaining int, visit func([]experience.PluginItemView) (int, error)) (int, error) {
	scanned, position := 0, -1
	for {
		limit := playlistChildBatchSize(scanLimit-scanned, remaining)
		if limit == 0 {
			return scanned, frontend.ErrPlaylistTooLarge
		}
		keys, next, more, err := c.items.MemberKeysAfter(ctx, ref, position, limit)
		if err != nil {
			return scanned, err
		}
		scanned += len(keys)
		views, err := c.ItemsMany(core.WithPluginDiscovery(ctx), keys)
		if err != nil {
			return scanned, err
		}
		children := make([]experience.PluginItemView, 0, len(views))
		for _, key := range keys {
			if item, ok := views[key]; ok && item.Playable {
				children = append(children, item)
			}
		}
		remaining, err = visit(children)
		if err != nil || !more {
			return scanned, err
		}
		position = next
	}
}

func playlistChildBatchSize(scanLeft, remaining int) int {
	// Keep a small minimum batch so runs of inaccessible leaves near capacity
	// still make progress without issuing a query per leaf.
	return min(scanLeft, 200, max(32, remaining+1))
}
