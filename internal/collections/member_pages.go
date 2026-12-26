package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// VisitCollectionMemberPages reads the same ordered members and total as Items,
// sharing membership, release validation and title hydration across collections.
// Members carry what visibility needs (ServeTitles: scalar columns and text
// facets), not credits.
// The visitor returns the collections that still need another page; the
// first page holds size members and each later page twice the one before.
func (s *Service) VisitCollectionMemberPages(ctx context.Context, user *core.User, keys []core.RatingKey, size int, visit func(map[core.RatingKey]core.Page) ([]core.RatingKey, error)) error {
	var ids []int64
	for _, key := range keys {
		base, _ := key.CollectionSection()
		if !key.IsEphemeral() && base.Kind() == core.KindSmart {
			ids = append(ids, base.TMDB())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	specs, err := s.rowsByIDs(ctx, ids)
	if err != nil {
		return err
	}
	var rows []*specRow
	var requested []core.RatingKey
	var sections []core.MediaType
	seen := make(map[core.RatingKey]bool)
	for _, key := range keys {
		base, section := s.collectionSection(ctx, key)
		row := specs[base.TMDB()]
		if key.IsEphemeral() || base.Kind() != core.KindSmart || seen[key] ||
			row == nil || !visible(row, user) || section != "" && row.spec.MediaType != MediaMixed {
			continue
		}
		seen[key] = true
		requested = append(requested, key)
		rows = append(rows, row)
		sections = append(sections, section)
	}
	if len(rows) == 0 {
		return nil
	}
	served, _, err := s.servedSectionMembersBatch(ctx, rows, user, sections)
	if err != nil {
		return err
	}
	byRelease := [2][][]core.RatingKey{}
	groupByKey := make(map[core.RatingKey]int, len(rows))
	for i, row := range rows {
		group := 0
		if row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed" {
			group = 1
		}
		key := requested[i]
		groupByKey[key] = group
		_, section := s.collectionSection(ctx, key)
		served[i] = s.sectionKeysFor(ctx, served[i], section)
		byRelease[group] = append(byRelease[group], served[i])
	}
	var valid [2]map[core.RatingKey]bool
	for group, members := range byRelease {
		keys, err := s.validMemberKeys(ctx, uniqueMemberKeys(members), group == 1)
		if err != nil {
			return err
		}
		valid[group] = make(map[core.RatingKey]bool, len(keys))
		for _, key := range keys {
			valid[group][key] = true
		}
	}
	memberKeys := make(map[core.RatingKey][]core.RatingKey, len(rows))
	for i, key := range requested {
		for _, member := range served[i] {
			if valid[groupByKey[key]][member] {
				memberKeys[key] = append(memberKeys[key], member)
			}
		}
	}
	// Each further page doubles: a collection whose first members are all
	// hidden from the viewer is walked in a few reads, however deep its
	// first visible member sits, not one read per page of hidden members.
	size = max(size, 1)
	for offset := 0; len(requested) > 0; offset, size = offset+size, size*2 {
		pageKeys := [2][][]core.RatingKey{}
		prefixes := make(map[core.RatingKey][]core.RatingKey, len(requested))
		for _, key := range requested {
			members := memberKeys[key]
			prefix := members[min(offset, len(members)):min(offset+size, len(members))]
			prefixes[key] = prefix
			group := groupByKey[key]
			pageKeys[group] = append(pageKeys[group], prefix)
		}
		var hydrated [2]map[core.RatingKey]core.Title
		for group, pages := range pageKeys {
			keys := uniqueMemberKeys(pages)
			// Pages answer visibility probes: policy reads scalar columns
			// and text facets, never credits (serveMemberTitles).
			titles, err := s.serveMemberTitles(ctx, keys, group == 1)
			if err != nil {
				return err
			}
			hydrated[group] = make(map[core.RatingKey]core.Title, len(titles))
			for _, title := range titles {
				hydrated[group][title.Key] = title
			}
		}
		pages := make(map[core.RatingKey]core.Page, len(requested))
		for _, key := range requested {
			page := core.Page{Total: len(memberKeys[key])}
			for _, member := range prefixes[key] {
				if title, ok := hydrated[groupByKey[key]][member]; ok {
					page.Items = append(page.Items, title)
				}
			}
			pages[key] = page
		}
		next, err := visit(pages)
		if err != nil {
			return err
		}
		requested = requested[:0]
		for _, key := range next {
			if offset+size < len(memberKeys[key]) && len(pages[key].Items) != 0 {
				requested = append(requested, key)
			}
		}
	}
	return nil
}
