package collections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// ListComplete builds every eligible collection or returns an error. Unlike
// List, it never suppresses refresh or franchise-list failures; consumers that
// advertise an exact total must not use a partial result.
func (s *Service) ListComplete(ctx context.Context, user *core.User, typ core.MediaType) ([]core.Collection, error) {
	return s.listCompleteUntil(ctx, user, typ, nil)
}

// ListOwnedComplete builds every eligible non-franchise collection (built-in,
// owner and ephemeral) without materializing TMDB franchises, and reports
// whether TMDB franchises also belong to typ for this server configuration.
func (s *Service) ListOwnedComplete(ctx context.Context, user *core.User, typ core.MediaType) ([]core.Collection, bool, error) {
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, false, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].builtin && !rows[j].builtin })
	out := make([]core.Collection, 0)
	for _, row := range rows {
		if !visible(row, user) || !row.spec.BrowseInApps || !typeMatches(row.spec, typ) {
			continue
		}
		keys, ms, err := s.serveWithMembers(ctx, row, user, true)
		if err != nil {
			return nil, false, fmt.Errorf("collections: complete list: %w", err)
		}
		if len(keys) > 0 && (row.spec.MediaType != MediaMixed || typ == "" || len(s.sectionKeysFor(ctx, keys, typ)) > 0) {
			out = append(out, s.collectionFor(ctx, row.withMembership(ms), user, typ, keys))
		}
	}
	out = append(out, s.listEphemeral(user, typ)...)
	hideFranchises := s.catCfg != nil && s.catCfg().HideFranchiseCollections
	return out, !hideFranchises && (typ == "" || typ == core.TypeMovie), nil
}

// IncludesFranchises reports whether the configured listing adds franchises
// after owned collections of this type.
func (s *Service) IncludesFranchises(typ core.MediaType) bool {
	return (typ == "" || typ == core.TypeMovie) && (s.catCfg == nil || !s.catCfg().HideFranchiseCollections)
}

// VisitOwned evaluates non-franchise collections in display order, stopping
// when visit has enough visible results for the requested page.
func (s *Service) VisitOwned(ctx context.Context, user *core.User, typ core.MediaType, query string, batchSize int, after core.RatingKey, visit func([]core.Collection) (bool, error)) (bool, error) {
	return s.visitOwned(ctx, user, typ, query, batchSize, after, false, visit)
}

// VisitSharedCollections shares collection index order with ordinary
// browse and uses indexed card reads for each bounded batch of public specs.
func (s *Service) VisitSharedCollections(ctx context.Context, user *core.User, typ core.MediaType, query string, batchSize int, after core.RatingKey, visit func([]core.Collection) (bool, error)) (bool, error) {
	return s.visitOwned(ctx, user, typ, query, batchSize, after, true, visit)
}

func (s *Service) visitOwned(ctx context.Context, user *core.User, typ core.MediaType, query string, batchSize int, after core.RatingKey, sharedOnly bool, visit func([]core.Collection) (bool, error)) (bool, error) {
	batchSize = max(1, batchSize)
	batchRows := make([]*specRow, 0, batchSize)
	flush := func() (bool, error) {
		if len(batchRows) == 0 {
			return false, nil
		}
		var cols []core.Collection
		var err error
		useCardHeaders := sharedOnly && (typ == "" || typ == core.TypeMovie || typ == core.TypeShow) &&
			!slices.ContainsFunc(batchRows, func(r *specRow) bool { return rowNeedsPluginServing(r.spec) })
		if useCardHeaders {
			keys := make([]core.RatingKey, 0, len(batchRows))
			for _, row := range batchRows {
				key := row.key()
				if row.spec.MediaType == MediaMixed {
					key = s.sectionCollectionKey(ctx, key, typ)
				}
				keys = append(keys, key)
			}
			cards, e := s.CollectionReadHeaders(ctx, user, keys, true)
			err = e
			for _, key := range keys {
				if col := cards[key]; col != nil && (typ == "" || col.Type == typ) {
					cols = append(cols, *col)
				}
			}
		} else {
			cols, err = s.collectionHeaders(ctx, batchRows, user, typ)
		}
		batchRows = batchRows[:0]
		if err != nil {
			return false, err
		}
		nonempty := cols[:0]
		for _, col := range cols {
			if col.ChildCount > 0 {
				nonempty = append(nonempty, col)
			}
		}
		return visit(nonempty)
	}
	match := core.RequestedCollectionListOptions(ctx).MatchTitle
	stop, err := s.visitCollectionSpecs(ctx, user, typ, query, batchSize, after, sharedOnly, func(row *specRow) (bool, error) {
		if match != nil && !match(row.spec.Name) {
			return false, nil
		}
		batchRows = append(batchRows, row)
		if len(batchRows) == batchSize {
			return flush()
		}
		return false, nil
	})
	if stop || err != nil {
		return false, err
	}
	if stop, err := flush(); stop || err != nil {
		return false, err
	}
	if !sharedOnly {
		if stop, err := visit(s.listEphemeral(user, typ)); stop || err != nil {
			return false, err
		}
	}
	return s.IncludesFranchises(typ), nil
}

func (s *Service) collectionHeaders(ctx context.Context, rows []*specRow, user *core.User, typ core.MediaType) ([]core.Collection, error) {
	var coldIDs []int64
	var remaining []*specRow
	var remainingIndexes []int
	cold := s.idx.current() == nil && s.plainMemberViewer(user)
	for i, row := range rows {
		if cold && s.plainPersistedMembers(row) {
			coldIDs = append(coldIDs, row.id)
		} else {
			remaining = append(remaining, row)
			remainingIndexes = append(remainingIndexes, i)
		}
	}
	heads, err := s.mirror.CollectionMemberHeads(ctx, coldIDs, 4, false)
	if err != nil {
		return nil, err
	}
	served := make([][]core.RatingKey, len(rows))
	builds := make([]*memberSet, len(rows))
	for i, row := range rows {
		served[i] = heads[row.id].Keys
	}
	if len(remaining) > 0 {
		batch, members, err := s.servedMembersBatch(ctx, remaining, user)
		if err != nil {
			return nil, err
		}
		for i, pos := range remainingIndexes {
			served[pos], builds[pos] = batch[i], members[i]
		}
	}
	var art map[core.RatingKey]core.Title
	if !core.RequestedCollectionListOptions(ctx).CountOnly {
		var artKeys []core.RatingKey
		artSeen := make(map[core.RatingKey]bool)
		for i, row := range rows {
			keys := served[i]
			if row.spec.MediaType == MediaMixed && typ != "" {
				keys = s.sectionKeysFor(ctx, keys, typ)
			}
			for _, key := range keys[:min(len(keys), 4)] {
				if !artSeen[key] {
					artSeen[key] = true
					artKeys = append(artKeys, key)
				}
			}
		}
		titles, _ := s.artSummaryTitles(ctx, artKeys)
		art = make(map[core.RatingKey]core.Title, len(titles))
		for _, title := range titles {
			art[title.Key] = title
		}
	}
	out := make([]core.Collection, 0, len(rows))
	for i, row := range rows {
		keys := served[i]
		col := s.collectionWithArt(ctx, row.withMembership(builds[i]), typ, keys, art)
		if head, ok := heads[row.id]; ok {
			col.ChildCount = head.Count
			if col.RankedTop10 {
				col.ChildCount = min(col.ChildCount, 10)
			}
		}
		out = append(out, col)
	}
	return out, nil
}

// A plain persisted build has no serving-time transformation of member order
// or membership beyond the mirror release check.
func (s *Service) plainPersistedMembers(row *specRow) bool {
	return !row.lastBuilt.IsZero() && row.buildHash != "" && plainCollectionSpec(row.spec)
}

func rowNeedsPluginServing(sp core.CollectionSpec) bool {
	return isPluginMediaType(sp.MediaType) || specHasNonCatalogScopes(sp) || hasPluginHandPick(sp)
}

func plainCollectionSpec(sp core.CollectionSpec) bool {
	if (sp.MediaType != MediaMovie && sp.MediaType != MediaShow) || rowNeedsPluginServing(sp) ||
		sp.Refresh == RefreshLive || sp.ReleaseMode == "upcoming" || sp.ReleaseMode == "mixed" ||
		sp.HasLibraryScope() || sp.MediaType == MediaMixed || sp.Sort == "personal" || sp.Limit > 0 || sp.Rotate != nil {
		return false
	}
	if _, facet := localFacetSpec(sp); facet {
		return false
	}
	for _, rules := range [][]core.CollectionRule{sp.Rules, sp.Exclude} {
		for _, rule := range rules {
			if rule.Field == "watched" || rule.Field == "inProgress" {
				return false
			}
		}
	}
	return true
}

func (s *Service) plainMemberViewer(user *core.User) bool {
	if user != nil && (user.MaxContentRating != "" || !user.IsOwner && len(user.AllowedLibraries) > 0) {
		return false
	}
	if source, ok := s.cat.(interface{ VisibilityFilter() *libraryfilter.Filter }); ok {
		filter := source.VisibilityFilter()
		return filter == nil || filter.Passive()
	}
	return true
}

// servedMembersBatch shares catalogue and watch-state reads across a batch
// while applying each collection's own rules and ordering.
func (s *Service) servedMembersBatch(ctx context.Context, rows []*specRow, user *core.User) ([][]core.RatingKey, []*memberSet, error) {
	if err := s.preloadMembers(ctx, rows); err != nil {
		return nil, nil, err
	}
	members := make([]*memberSet, len(rows))
	served := make([][]core.RatingKey, len(rows))
	dynamic := make([]bool, len(rows))
	var all [2][]core.RatingKey
	var seen [2]map[core.RatingKey]bool
	groups := make([]int, len(rows))
	for i, row := range rows {
		if _, dynamicSource := etherSource(row.spec); dynamicSource {
			keys, ms, err := s.serveWithMembers(ctx, row, user, true)
			if err != nil {
				return nil, nil, fmt.Errorf("collections: live row: %w", err)
			}
			served[i], members[i], dynamic[i] = keys, ms, true
			continue
		}
		ms, err := s.membersFor(ctx, row, true)
		if err != nil {
			return nil, nil, fmt.Errorf("collections: complete list: %w", err)
		}
		members[i] = ms
		if includesFuture(row.spec) {
			groups[i] = 1
		}
		g := groups[i]
		if seen[g] == nil {
			seen[g] = make(map[core.RatingKey]bool)
		}
		for _, key := range ms.keys {
			if !seen[g][key] {
				seen[g][key] = true
				all[g] = append(all[g], key)
			}
		}
	}
	var snapshots [2]*snapshot
	for g, keys := range all {
		if len(keys) > 0 {
			snap, err := s.snapshotForServe(ctx, keys, g == 1)
			if err != nil {
				return nil, nil, err
			}
			snapshots[g] = snap
		}
	}
	var statusKeys []core.RatingKey
	state := s.stateDep()
	if user != nil && state != nil {
		seen := make(map[core.RatingKey]bool)
		for _, ms := range members {
			pr := ms.personalRules()
			if len(pr.include)+len(pr.exclude) == 0 {
				continue
			}
			for _, key := range ms.keys {
				if !seen[key] {
					seen[key] = true
					statusKeys = append(statusKeys, key)
				}
			}
		}
	}
	var statuses map[core.RatingKey]core.WatchStatus
	var statusErr error
	if len(statusKeys) > 0 {
		statuses, statusErr = state.GetMany(ctx, user.ID, statusKeys)
		if statusErr != nil {
			s.log.Debug("collections: watch state", "err", statusErr)
		}
	}
	for i, row := range rows {
		if dynamic[i] || len(members[i].keys) == 0 {
			continue
		}
		if statusErr != nil {
			pr := members[i].personalRules()
			if len(pr.include)+len(pr.exclude) > 0 {
				continue
			}
		}
		keys := s.serveMembersWithStatuses(ctx, row, user, members[i], snapshots[groups[i]], statuses, true)
		served[i] = keys
	}
	return served, members, nil
}

// preloadMembers fills cold persisted membership in one batch. Live and
// unbuilt specs still follow their normal refresh policy in membersFor.
func (s *Service) preloadMembers(ctx context.Context, rows []*specRow) error {
	var missing []*specRow
	var ids []int64
	for _, row := range rows {
		_, facet := localFacetSpec(row.spec)
		if !facet && !row.lastBuilt.IsZero() && row.buildHash != "" && s.cached(row.id) == nil {
			missing = append(missing, row)
			ids = append(ids, row.id)
		}
	}
	keys, refs, unshared, err := s.loadMembersManyWithRefs(ctx, ids)
	if err != nil {
		return err
	}
	for _, row := range missing {
		ms := s.newMemberSet(row.spec, keys[row.id], unshared[row.id], row.lastBuilt, row.changedAt, row.buildHash)
		ms.itemRefs = refs[row.id]
		if row.spec.Refresh == RefreshLive {
			ms.loadedAt = row.lastBuilt
		}
		s.mu.Lock()
		if s.members[row.id] == nil {
			s.members[row.id] = ms
		}
		s.mu.Unlock()
	}
	return nil
}

// FindVisible stops evaluating collections as soon as accept finds a visible
// member. It never materializes the complete collection listing.
func (s *Service) FindVisible(ctx context.Context, user *core.User, typ core.MediaType, accept func(core.Collection) (bool, error)) (bool, error) {
	rows, err := s.listCompleteUntil(ctx, user, typ, accept)
	return len(rows) > 0, err
}

func (s *Service) listCompleteUntil(ctx context.Context, user *core.User, typ core.MediaType, accept func(core.Collection) (bool, error)) ([]core.Collection, error) {
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].builtin && !rows[j].builtin })
	out := make([]core.Collection, 0)
	for _, row := range rows {
		if !visible(row, user) || !row.spec.BrowseInApps || !typeMatches(row.spec, typ) {
			continue
		}
		keys, ms, err := s.serveWithMembers(ctx, row, user, true)
		if err != nil {
			return nil, fmt.Errorf("collections: complete list: %w", err)
		}
		if len(keys) > 0 && (row.spec.MediaType != MediaMixed || typ == "" || len(s.sectionKeysFor(ctx, keys, typ)) > 0) {
			c := s.collectionFor(ctx, row.withMembership(ms), user, typ, keys)
			if accept != nil {
				yes, e := accept(c)
				if e != nil {
					return nil, e
				}
				if yes {
					return []core.Collection{c}, nil
				}
			} else {
				out = append(out, c)
			}
		}
	}
	for _, c := range s.listEphemeral(user, typ) {
		if accept != nil {
			yes, e := accept(c)
			if e != nil {
				return nil, e
			}
			if yes {
				return []core.Collection{c}, nil
			}
		} else {
			out = append(out, c)
		}
	}
	hideFranchises := s.catCfg != nil && s.catCfg().HideFranchiseCollections
	if !hideFranchises && (typ == "" || typ == core.TypeMovie) {
		if accept != nil {
			var after int64
			for {
				c, e := s.mirror.NextFranchise(ctx, after)
				if errors.Is(e, sql.ErrNoRows) {
					return out, nil
				}
				if e != nil {
					return nil, e
				}
				yes, e := accept(*c)
				if e != nil {
					return nil, e
				}
				if yes {
					return []core.Collection{*c}, nil
				}
				after = c.Key.TMDB()
			}
		}
		franchises, err := s.mirror.Franchises(ctx)
		if err != nil {
			return nil, fmt.Errorf("collections: complete franchises: %w", err)
		}
		out = append(out, franchises...)
	}
	return out, nil
}
