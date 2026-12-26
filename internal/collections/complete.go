package collections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// ListComplete lists every eligible collection that can be served. A row
// waiting for its first build contributes no visible members to the total.
// Other read failures propagate so callers can report an accurate total.
func (s *Service) ListComplete(ctx context.Context, user *core.User, typ core.MediaType) ([]core.Collection, error) {
	return s.listCompleteUntil(ctx, user, typ, nil)
}

// ListOwnedComplete lists eligible non-franchise collections (built-in,
// owner and ephemeral) without materializing TMDB franchises, and reports
// whether TMDB franchises also belong to typ for this server configuration.
func (s *Service) ListOwnedComplete(ctx context.Context, user *core.User, typ core.MediaType) ([]core.Collection, bool, error) {
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, false, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].builtin && !rows[j].builtin })
	out, err := s.completeOwnedHeaders(ctx, rows, user, typ)
	if err != nil {
		return nil, false, err
	}
	out = append(out, s.listEphemeral(user, typ)...)
	hideFranchises := s.catCfg != nil && s.catCfg().HideFranchiseCollections
	return out, !hideFranchises && (typ == "" || typ == core.TypeMovie), nil
}

// completeOwnedHeaders resolves shared member facts once for a complete list.
func (s *Service) completeOwnedHeaders(ctx context.Context, rows []*specRow, user *core.User, typ core.MediaType) ([]core.Collection, error) {
	eligible := make([]*specRow, 0, len(rows))
	options := core.RequestedCollectionListOptions(ctx)
	match := options.MatchTitle
	for _, row := range rows {
		if (!options.ServerOnly || row.owner == 0) && visible(row, user) && row.spec.BrowseInApps && typeMatches(row.spec, typ) &&
			(match == nil || match(row.spec.Name)) {
			eligible = append(eligible, row)
		}
	}
	headers, err := s.completeCollectionHeaders(ctx, eligible, user, typ, core.RequestedCollectionListOptions(ctx).CountOnly)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(headers, func(c core.Collection) bool { return c.ChildCount == 0 }), nil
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
	// A caller listing everything passes an unbounded batch; grow as read.
	batchRows := make([]*specRow, 0, min(batchSize, maxSpecBatch))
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
		// Each later batch doubles, as the spec reads do (visitCollectionSpecs).
		batchSize = max(batchSize, min(batchSize*2, maxSpecBatch))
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
	options := core.RequestedCollectionListOptions(ctx)
	match := options.MatchTitle
	// A server-only listing drops profile-owned collections, so it never
	// builds their headers: a personal collection's header can read its
	// whole membership.
	serverOnly := sharedOnly || options.ServerOnly
	stop, err := s.visitCollectionSpecs(ctx, user, typ, query, batchSize, after, serverOnly, func(row *specRow) (bool, error) {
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
	if !serverOnly {
		if stop, err := visit(s.listEphemeral(user, typ)); stop || err != nil {
			return false, err
		}
	}
	return s.IncludesFranchises(typ), nil
}

func (s *Service) collectionHeaders(ctx context.Context, rows []*specRow, user *core.User, typ core.MediaType) ([]core.Collection, error) {
	return s.completeCollectionHeaders(ctx, rows, user, typ, true)
}

func (s *Service) completeCollectionHeaders(ctx context.Context, rows []*specRow, user *core.User, typ core.MediaType, allowHeads bool) ([]core.Collection, error) {
	var coldIDs []int64
	var remaining []*specRow
	var remainingIndexes []int
	options := core.RequestedCollectionListOptions(ctx)
	countOnly := options.CountOnly
	published := core.PublishedCollectionReads(ctx)
	useHeads := allowHeads && s.plainMemberViewer(user)
	for i, row := range rows {
		if (useHeads || published && countOnly && row.sharedCatalogueMembers()) && witnessedPersistedMembers(row) {
			coldIDs = append(coldIDs, row.id)
		} else {
			remaining = append(remaining, row)
			remainingIndexes = append(remainingIndexes, i)
		}
	}
	headLimit := 4
	if countOnly {
		headLimit = 0
	}
	var heads map[int64]catalog.CollectionMemberHead
	var released map[int64]int
	var err error
	if countOnly && options.MemberPresenceOnly {
		released, err = s.mirror.CollectionReleasedMemberPresence(ctx, coldIDs)
	} else {
		heads, err = s.mirror.CollectionMemberHeads(ctx, coldIDs, headLimit, false)
	}
	if err != nil {
		return nil, err
	}
	served := make([][]core.RatingKey, len(rows))
	builds := make([]*memberSet, len(rows))
	for i, row := range rows {
		served[i] = heads[row.id].Keys
		served[i] = served[i][:min(len(served[i]), collectionReadLimit(row.spec))]
	}
	if len(remaining) > 0 {
		var sections []core.MediaType
		if typ != "" {
			sections = make([]core.MediaType, len(remaining))
			for i := range sections {
				sections[i] = typ
			}
		}
		batch, members, err := s.servedSectionMembersBatch(ctx, remaining, user, sections)
		if err != nil {
			return nil, err
		}
		for i, pos := range remainingIndexes {
			served[pos], builds[pos] = batch[i], members[i]
		}
	}
	var art map[core.RatingKey]core.Title
	if !countOnly {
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
			col.ChildCount = min(head.Count, collectionReadLimit(row.spec))
		}
		if present, ok := released[row.id]; ok {
			col.ChildCount = present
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

// persistedNativeMembers reports whether serving a collection reads only its
// stored membership and native titles, so several collections can share those
// reads. Limits, rotation, order and release mode are applied to each one
// afterwards.
func persistedNativeMembers(row *specRow) bool {
	if row.lastBuilt.IsZero() || row.buildHash == "" || row.spec.Refresh == RefreshLive || rowNeedsPluginServing(row.spec) {
		return false
	}
	_, dynamic := etherSource(row.spec)
	_, facet := localFacetSpec(row.spec)
	return !dynamic && !facet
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
	return s.servedSectionMembersBatch(ctx, rows, user, nil)
}

// servedSectionMembersBatch is servedMembersBatch for callers that keep only
// one section of each row's served members: sections[i], when set, is the
// type the caller passes row i's members through sectionKeysFor. A mixed
// collection seen from the Movies or TV tab drops its other members before
// their titles are hydrated, so a Shows listing never reads the plugin items
// or movies it would discard. The served keys are the same as sectioning
// afterwards; sectionFirst says when that holds.
func (s *Service) servedSectionMembersBatch(ctx context.Context, rows []*specRow, user *core.User, sections []core.MediaType) ([][]core.RatingKey, []*memberSet, error) {
	sectionSets, fullRows, err := s.sectionMemberSets(ctx, rows, sections)
	if err != nil {
		return nil, nil, fmt.Errorf("collections: complete list: %w", err)
	}
	if err := s.preloadMembers(ctx, fullRows); err != nil {
		return nil, nil, err
	}
	members := make([]*memberSet, len(rows))
	serving := make([]*memberSet, len(rows))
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
		first := i < len(sections) && sectionFirst(row.spec, sections[i])
		var ms *memberSet
		var err error
		switch {
		case sectionSets != nil && sectionSets[i] != nil:
			ms = sectionSets[i]
		case first:
			// Only plugin members carry item tokens, and a Movies or TV
			// section keeps none of them: resolving the tokens would read
			// every plugin member only to discard it.
			ms, err = s.membersForRaw(ctx, row, true)
		default:
			ms, err = s.membersFor(ctx, row, true)
		}
		if errors.Is(err, errNotBuilt) {
			dynamic[i] = true // There is no published membership to include yet.
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("collections: complete list: %w", err)
		}
		members[i] = ms
		if first {
			ms = ms.servingOnly(sectionKeys(ms.keys, sections[i]))
		}
		serving[i] = ms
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
		for i, ms := range members {
			if serving[i] != nil {
				ms = serving[i]
			}
			if ms == nil {
				continue
			}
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
		if dynamic[i] || len(serving[i].keys) == 0 {
			continue
		}
		if statusErr != nil {
			pr := serving[i].personalRules()
			if len(pr.include)+len(pr.exclude) > 0 {
				continue
			}
		}
		keys := s.serveMembersWithStatuses(ctx, row, user, serving[i], snapshots[groups[i]], statuses, true)
		served[i] = keys
	}
	return served, members, nil
}

// sectionFirst reports whether serving a mixed collection's section members
// gives the same keys as serving every member and sectioning the result.
// Release, visibility and personal-rule filters judge each member alone, so
// they commute with the section; a member limit, a rotation window and the
// personal taste order all depend on the members around a key, so those
// collections are still served whole.
func sectionFirst(sp core.CollectionSpec, section core.MediaType) bool {
	return sp.MediaType == MediaMixed && (section == core.TypeMovie || section == core.TypeShow) &&
		sp.Limit <= 0 && sp.Sort != "personal" && !rotatingCollection(sp)
}

// servingOnly is ms restricted to keys for one serve. It shares the build's
// identity and rules but never enters the member cache.
func (ms *memberSet) servingOnly(keys []core.RatingKey) *memberSet {
	if len(keys) == len(ms.keys) {
		return ms
	}
	return &memberSet{keys: keys, personal: ms.personal, personalX: ms.personalX, unshared: ms.unshared, spec: ms.spec,
		builtAt: ms.builtAt, changedAt: ms.changedAt, hash: ms.hash, loadedAt: ms.loadedAt, partialBuild: ms.partialBuild}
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
	if accept == nil {
		out, err = s.completeOwnedHeaders(ctx, rows, user, typ)
		if err != nil {
			return nil, err
		}
	} else {
		for _, row := range rows {
			if !visible(row, user) || !row.spec.BrowseInApps || !typeMatches(row.spec, typ) {
				continue
			}
			keys, ms, err := s.serveWithMembers(ctx, row, user, true)
			if errors.Is(err, errNotBuilt) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("collections: complete list: %w", err)
			}
			if len(keys) > 0 && (row.spec.MediaType != MediaMixed || typ == "" || len(s.sectionKeysFor(ctx, keys, typ)) > 0) {
				c := s.collectionFor(ctx, row.withMembership(ms), user, typ, keys)
				yes, e := accept(c)
				if e != nil {
					return nil, e
				}
				if yes {
					return []core.Collection{c}, nil
				}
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
