package experience

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type crossLibraryBrowseKey struct{}
type skipLocalPersonalMergeKey struct{}

func withCrossLibraryBrowse(ctx context.Context) context.Context {
	return context.WithValue(ctx, crossLibraryBrowseKey{}, true)
}

func isCrossLibraryBrowse(ctx context.Context) bool {
	yes, _ := ctx.Value(crossLibraryBrowseKey{}).(bool)
	return yes
}

func withSkipLocalPersonalMerge(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipLocalPersonalMergeKey{}, true)
}

func shouldSkipLocalPersonalMerge(ctx context.Context) bool {
	yes, _ := ctx.Value(skipLocalPersonalMergeKey{}).(bool)
	return yes
}

// IsLocalPersonalKey reports whether key is a personal local item or folder
// handled by LocalPersonal on this service.
func (s *Service) IsLocalPersonalKey(key core.RatingKey) bool {
	return s != nil && s.d.LocalPersonal != nil && key.IsLocalPersonalKey()
}

// LocalPersonalItem carries stored metadata, artwork descriptors, and probed
// playback facts for a native local personal folder or personal video leaf.
type LocalPersonalItem struct {
	Title    core.Title
	Images   []frontend.Image
	Playable bool
	Tracks   []core.StreamInfo
	Chapters []core.Chapter
	Versions []frontend.Version
}

// LocalPersonal supplies stored folder-tree browsing and detail projection for
// personal items inside folder-sourced libraries. Implementations
// must read SQLite rows only and never walk the filesystem or run ffprobe on a
// client request path.
type LocalPersonal interface {
	BrowseFolder(ctx context.Context, viewer *core.User, lib core.Library, folderKey core.RatingKey, q frontend.ItemQuery) (core.Page, error)
	Item(ctx context.Context, viewer *core.User, key core.RatingKey) (LocalPersonalItem, error)
	ItemsMany(ctx context.Context, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]LocalPersonalItem, error)
	Ancestors(ctx context.Context, viewer *core.User, key core.RatingKey) ([]core.Title, error)
	PlayableChildKeys(ctx context.Context, viewer *core.User, folderKey core.RatingKey) ([]core.RatingKey, error)
	Recent(ctx context.Context, viewer *core.User, lib core.Library, limit int) ([]frontend.LatestItem, error)
	Count(ctx context.Context, viewer *core.User, lib core.Library) (int, error)
}

func (s *Service) localPersonalLibraryAllowed(ctx context.Context, v *core.User, libID core.LibraryID) bool {
	if v == nil || libID <= 0 || !v.AllowsLibrary(libID) {
		return false
	}
	if s.d.PluginLibraries == nil {
		for _, lib := range s.libraries() {
			if lib.ID == int(libID) {
				return true
			}
		}
		return false
	}
	lib, err := s.d.PluginLibraries.Library(ctx, libID)
	if err != nil || lib.Hidden || !lib.HasFolderSources() {
		return false
	}
	_, _, published := s.publishedLibrary(ctx, lib)
	return published
}

func (s *Service) localPersonalItemAllowed(ctx context.Context, v *core.User, item LocalPersonalItem, pubCache map[core.LibraryID]bool) bool {
	if item.Title.Key == 0 || !s.IsLocalPersonalKey(item.Title.Key) {
		return false
	}
	libID := item.Title.LibraryID
	allowedLib, cached := pubCache[libID]
	if !cached {
		allowedLib = s.localPersonalLibraryAllowed(ctx, v, libID)
		if pubCache != nil {
			pubCache[libID] = allowedLib
		}
	}
	if !allowedLib {
		return false
	}
	return TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &item.Title)
}

func (s *Service) localPersonalItem(ctx context.Context, v *core.User, key core.RatingKey) (LocalPersonalItem, error) {
	if !s.IsLocalPersonalKey(key) {
		return LocalPersonalItem{}, core.ErrNotFound
	}
	item, err := s.d.LocalPersonal.Item(ctx, v, key)
	if err != nil {
		return LocalPersonalItem{}, err
	}
	if !s.localPersonalItemAllowed(ctx, v, item, nil) {
		return LocalPersonalItem{}, core.ErrNotFound
	}
	return item, nil
}

func (s *Service) localPersonalStoredDetail(ctx context.Context, v *core.User, key core.RatingKey) (frontend.ItemDetail, error) {
	item, err := s.localPersonalItem(ctx, v, key)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	playable := item.Playable
	return frontend.ItemDetail{
		Title:               item.Title,
		Images:              item.Images,
		ImagesAuthoritative: len(item.Images) > 0,
		CanPlay:             &playable,
	}, nil
}

func (s *Service) localPersonalDetail(ctx context.Context, v *core.User, key core.RatingKey) (frontend.ItemDetail, error) {
	item, err := s.localPersonalItem(ctx, v, key)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	playable := item.Playable
	d := frontend.ItemDetail{
		Title:               item.Title,
		Images:              item.Images,
		ImagesAuthoritative: len(item.Images) > 0,
		Chapters:            append([]core.Chapter(nil), item.Chapters...),
		Tracks:              append([]core.StreamInfo(nil), item.Tracks...),
		TracksEstimated:     false,
		Versions:            append([]frontend.Version(nil), item.Versions...),
		CanPlay:             &playable,
	}
	d.UserData, err = s.d.State.Get(ctx, v.ID, item.Title.Key)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	if s.d.IsFavorite != nil {
		if fav, ferr := s.d.IsFavorite(ctx, v, item.Title.Key); ferr != nil {
			s.logPluginEnrichError("favorites", item.Title.Key, ferr)
		} else {
			d.UserData.IsFavorite = fav
		}
	}
	if s.d.IsNotInterested != nil {
		if ni, nerr := s.d.IsNotInterested(ctx, v, item.Title.Key); nerr != nil {
			s.logPluginEnrichError("not_interested", item.Title.Key, nerr)
		} else {
			d.UserData.IsNotInterested = ni
		}
	}
	if s.d.IsWatchlisted != nil {
		if wl, werr := s.d.IsWatchlisted(ctx, v, item.Title.Key); werr != nil {
			s.logPluginEnrichError("watchlist", item.Title.Key, werr)
		} else {
			d.UserData.InWatchlist = wl
		}
	}
	return d, nil
}

func (s *Service) localPersonalChildren(ctx context.Context, v *core.User, key core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
	if q.FilterByProviderIDs {
		return emptyProviderIDPage(q)
	}
	item, err := s.localPersonalItem(ctx, v, key)
	if err != nil {
		return core.Page{}, err
	}
	if !key.IsLocalFolderKey() {
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	var lib core.Library
	if s.d.PluginLibraries != nil {
		lib, err = s.d.PluginLibraries.Library(ctx, item.Title.LibraryID)
		if err != nil {
			return core.Page{}, core.ErrNotFound
		}
	} else {
		lib = core.Library{ID: item.Title.LibraryID, Source: core.LibraryCatalog}
	}
	return s.pageAndFilterPersonal(ctx, v, lib, key, q)
}

func (s *Service) localPersonalAncestors(ctx context.Context, v *core.User, key core.RatingKey) ([]core.Title, error) {
	if _, err := s.localPersonalItem(ctx, v, key); err != nil {
		return nil, err
	}
	items, err := s.d.LocalPersonal.Ancestors(ctx, v, key)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if !TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &items[i]) {
			return nil, core.ErrNotFound
		}
	}
	return items, nil
}

func wantsPersonalUnservedType(unserved []string) bool {
	for _, kind := range unserved {
		switch strings.ToLower(kind) {
		case "folder", "video":
			return true
		}
	}
	return false
}

func wantsCatalogueUnservedType(unserved []string) bool {
	for _, kind := range unserved {
		switch strings.ToLower(kind) {
		case string(core.TypeMovie), string(core.TypeShow), "series", string(core.TypeSeason), string(core.TypeEpisode):
			return true
		}
	}
	return false
}

// These listings preserve the source order when no catalogue sort row exists.
func personalPassThroughSort(sort core.SortOrder) bool {
	switch sort {
	case "", core.SortPlayed, core.SortLastViewed, core.SortUpdated:
		return true
	}
	return false
}

func canUsePersonalRankSort(q frontend.ItemQuery) bool {
	switch q.Sort {
	case core.SortTitle, core.SortAdded, core.SortReleased, core.SortYear,
		core.SortRating, core.SortPopularity, core.SortDuration, core.SortIndex:
	default:
		return false
	}
	if q.Watched != nil && q.Favorite != nil || q.Role != "" || q.Season != nil ||
		(q.Limit <= 0 && q.AdjacentTo == 0) || q.Limit > 5000 {
		return false
	}
	f := q.Filter
	// These fields govern catalogue membership, not personal folders.
	f.CatalogueSources = nil
	f.ExtraRules = nil
	f.ExtraFallback = ""
	return reflect.DeepEqual(f, core.Filter{})
}

func (s *Service) pageAndFilterPersonal(ctx context.Context, v *core.User, lib core.Library, folderKey core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
	if s.d.LocalPersonal == nil {
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	if core.ExactListingTotal(ctx) {
		// Personal projections have no catalogue metadata beyond their type,
		// name, identity and runtime. Constant predicates reject a whole kind.
		check := q
		check.Level = ""
		check.Filter.Query, check.Filter.TitleFilters, check.Filter.ExcludeKeys = "", nil, nil
		check.Filter.MinRuntime, check.Filter.MaxRuntime, check.Filter.ExcludeRuntimes = 0, 0, nil
		for _, title := range []core.Title{
			{Type: core.TypeShow, KindLevel: "folder", MBItemType: "Folder", MediaRole: core.MediaRoleCollection, MediaClass: core.MediaClassVideo},
			{Type: core.TypeMovie, KindLevel: "video", MBItemType: "Video", MediaRole: core.MediaRoleItem, MediaClass: core.MediaClassVideo},
		} {
			if !matchesStaticItemQuery(title, check) {
				q.ExcludedTypes = append(slices.Clone(q.ExcludedTypes), core.MediaType(title.KindLevel))
			}
		}
		return s.d.LocalPersonal.BrowseFolder(ctx, v, lib, folderKey, q)
	}
	needsPostFilter := (q.Watched != nil && (!personalPassThroughSort(q.Sort) || q.AdjacentTo != 0 || q.StartAt != 0)) || q.Favorite != nil ||
		((q.AdjacentTo != 0 || q.StartAt != 0) && !personalPassThroughSort(q.Sort)) ||
		(!personalPassThroughSort(q.Sort) && q.Sort != core.SortTitle && q.Sort != core.SortAdded) ||
		(q.Sort == core.SortTitle && q.Desc) ||
		(q.Sort == core.SortAdded && !q.Desc) ||
		strings.TrimSpace(q.Filter.Query) != "" || len(q.Filter.TitleFilters) > 0
	if needsPostFilter && canUsePersonalRankSort(q) {
		q.PersonalRankSort = true
		needsPostFilter = false
	}
	if !needsPostFilter {
		anchor := q.StartAt
		if q.AdjacentTo != 0 {
			anchor = q.AdjacentTo
		}
		if anchor != 0 {
			if _, err := s.localPersonalItem(ctx, v, anchor); err != nil {
				return core.Page{}, err
			}
		}
		page, err := s.d.LocalPersonal.BrowseFolder(ctx, v, lib, folderKey, q)
		if err != nil {
			return core.Page{}, err
		}
		kept := page.Items[:0]
		for i := range page.Items {
			if TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &page.Items[i]) {
				kept = append(kept, page.Items[i])
			}
		}
		if len(kept) == len(page.Items) {
			page.Items = kept
			return page, nil
		}
	}
	if q.SeekOnly {
		return core.Page{}, core.ErrLibraryPageUnavailable
	}
	batch := q
	batch.PersonalRankSort = false
	if q.Sort != core.SortAdded || !q.Desc {
		batch.Sort = ""
	}
	batch.StartAt, batch.AdjacentTo = 0, 0
	batch.Offset = 0
	batch.Limit = 200
	check := q
	if q.Favorite != nil && *q.Favorite {
		// A positive favorite filter can start from the viewer's liked keys
		// even when the client also asks for a particular watch status.
		batch.Watched = nil
		check.Favorite = nil
	} else if q.Watched == nil {
		check.Favorite = nil
	} else {
		check.Watched = nil
	}
	if strings.EqualFold(check.Level, "folder") {
		// The Folders view lists root folders alongside root personal videos.
		check.Level = ""
	}
	var kept []core.Title
	// For an order already supplied by the store, stop at the requested
	// page and one lookahead item even when a secondary filter is present.
	early := personalPassThroughSort(q.Sort) && q.AdjacentTo == 0 && q.StartAt == 0 && q.Limit > 0
	startAt := max(q.Offset, 0)
	for {
		page, err := s.d.LocalPersonal.BrowseFolder(ctx, v, lib, folderKey, batch)
		if err != nil {
			return core.Page{}, err
		}
		for _, item := range page.Items {
			if !TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &item) {
				continue
			}
			ok, err := s.matchesUserQuery(ctx, v, item, check)
			if err != nil {
				return core.Page{}, err
			}
			if ok {
				kept = append(kept, item)
				if early && len(kept)-startAt > q.Limit {
					return core.Page{Items: kept[startAt : len(kept)-1], Total: len(kept)}, nil
				}
			}
		}
		if len(page.Items) < batch.Limit {
			break
		}
		batch.After = page.Items[len(page.Items)-1].Key
	}
	if err := s.sortTitles(ctx, kept, q); err != nil {
		return core.Page{}, err
	}
	if q.AdjacentTo != 0 {
		return adjacentTitles(kept, q)
	}
	if q.StartAt != 0 {
		return startingTitles(kept, q)
	}
	total := len(kept)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = min(start+q.Limit, total)
	}
	return core.Page{Items: kept[start:end], Total: total, TotalExact: true}, nil
}

func (s *Service) localPersonalLibraryItems(ctx context.Context, v *core.User, device core.Device, viewID string, lib core.Library, q frontend.ItemQuery) (core.Page, bool, error) {
	if !lib.HasFolderSources() || shouldSkipLocalPersonalMerge(ctx) || isCrossLibraryBrowse(ctx) {
		return core.Page{}, false, nil
	}
	if q.CollectionKey != 0 || wantsCataloguePerson(q.Filter) {
		return core.Page{}, false, nil
	}
	if lib.MediaType == core.TypeHomeVideo {
		if q.CatalogueOnly {
			return core.Page{}, false, nil
		}
		page, err := s.pageAndFilterPersonal(ctx, v, lib, 0, q)
		return page, true, err
	}
	if strings.EqualFold(q.Level, "folder") || strings.EqualFold(q.Level, "video") {
		if q.CatalogueOnly {
			return core.Page{}, false, nil
		}
		page, err := s.pageAndFilterPersonal(ctx, v, lib, 0, q)
		return page, true, err
	}
	wantsPersonal := wantsPersonalUnservedType(q.UnservedTypes)
	wantsCatUnserved := wantsCatalogueUnservedType(q.UnservedTypes)
	if len(q.Types) == 0 && len(q.UnservedTypes) > 0 {
		if !wantsPersonal && !wantsCatUnserved {
			if q.StartAt != 0 || q.AdjacentTo != 0 {
				return core.Page{}, true, core.ErrNotFound
			}
			return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, true, nil
		}
		if wantsPersonal && !wantsCatUnserved && !q.CatalogueOnly {
			page, err := s.pageAndFilterPersonal(ctx, v, lib, 0, q)
			return page, true, err
		}
	}
	includePersonalInMixed := !q.CatalogueOnly && q.MediaBrowserTypes && ((len(q.Types) == 0 && len(q.UnservedTypes) == 0) || wantsPersonal)
	if s.d.LocalPersonal == nil {
		return core.Page{}, false, nil
	}
	if lib.FolderOnly() {
		if indexed, ok := s.d.LocalPersonal.(interface {
			BrowseMixedTitleRank(context.Context, *core.User, core.Library, frontend.ItemQuery) (core.Page, bool, error)
		}); ok {
			ranked := q
			ranked.CatalogueOnly = !includePersonalInMixed
			if page, handled, err := indexed.BrowseMixedTitleRank(ctx, v, lib, ranked); handled || err != nil {
				return page, handled, err
			}
		}
	}
	if !includePersonalInMixed {
		return core.Page{}, false, nil
	}
	if q.SeekOnly {
		return core.Page{}, true, core.ErrLibraryPageUnavailable
	}
	catQ := q
	catQ.UnservedTypes = slices.DeleteFunc(slices.Clone(q.UnservedTypes), func(kind string) bool {
		k := strings.ToLower(kind)
		return k == "folder" || k == "video"
	})
	persQ := q
	persQ.Types = nil
	readCatalogue := func(sourceQ frontend.ItemQuery) (core.Page, error) {
		return s.LibraryItems(withSkipLocalPersonalMerge(ctx), v, device, viewID, sourceQ)
	}
	readPersonal := func(sourceQ frontend.ItemQuery) (core.Page, error) {
		return s.pageAndFilterPersonal(ctx, v, lib, 0, sourceQ)
	}
	if q.Sort == "" && q.StartAt == 0 && q.AdjacentTo == 0 && q.Limit > 0 {
		cat, err := readCatalogue(catQ)
		if err != nil {
			return core.Page{}, true, err
		}
		// The default mixed view concatenates catalogue titles and personal
		// entries. The catalogue boundary lets us translate a numeric start
		// index without reading either source's earlier pages.
		if cat.TotalExact {
			persQ.Offset = max(0, q.Offset-cat.Total)
			remaining := q.Limit - len(cat.Items)
			persQ.Limit = max(1, remaining)
			pers, err := readPersonal(persQ)
			if err != nil {
				return core.Page{}, true, err
			}
			items := append(cat.Items, pers.Items[:min(max(0, remaining), len(pers.Items))]...)
			return core.Page{Items: items, Total: cat.Total + pers.Total, TotalExact: pers.TotalExact}, true, nil
		}
	}
	window := max(q.Offset, 0) + max(q.Limit, 0)
	if q.Limit <= 0 || q.AdjacentTo != 0 || q.StartAt != 0 {
		window = 0
	}
	catPage, err := personalMergeWindow(catQ, window, readCatalogue)
	if err != nil {
		return core.Page{}, true, err
	}
	persPage, err := personalMergeWindow(persQ, window, readPersonal)
	if err != nil {
		return core.Page{}, true, err
	}
	merged := make([]core.Title, 0, len(catPage.Items)+len(persPage.Items))
	merged = append(merged, catPage.Items...)
	merged = append(merged, persPage.Items...)
	if err := s.sortTitles(ctx, merged, q); err != nil {
		return core.Page{}, true, err
	}
	if q.AdjacentTo != 0 {
		page, err := adjacentTitles(merged, q)
		return page, true, err
	}
	if q.StartAt != 0 {
		page, err := startingTitles(merged, q)
		return page, true, err
	}
	total := catPage.Total + persPage.Total
	start := min(max(q.Offset, 0), len(merged))
	end := len(merged)
	if q.Limit > 0 {
		end = min(start+q.Limit, len(merged))
	}
	return core.Page{
		Items:      merged[start:end],
		Total:      total,
		TotalExact: catPage.TotalExact && persPage.TotalExact,
	}, true, nil
}

// The merge needs the requested prefix of each ordered source, or the full
// ordered view for an anchor request. Read the prefix across source pages.
func personalMergeWindow(q frontend.ItemQuery, window int, read func(frontend.ItemQuery) (core.Page, error)) (core.Page, error) {
	q.Offset, q.AdjacentTo, q.StartAt = 0, 0, 0
	var out core.Page
	for {
		q.Limit = 200
		if window > 0 {
			q.Limit = min(q.Limit, window-len(out.Items))
		}
		page, err := read(q)
		if err != nil {
			return core.Page{}, err
		}
		out.Items = append(out.Items, page.Items...)
		out.Total, out.TotalExact = page.Total, page.TotalExact
		if len(page.Items) < q.Limit || (window > 0 && len(out.Items) >= window) ||
			(page.TotalExact && len(out.Items) >= page.Total) {
			return out, nil
		}
		q.Offset += len(page.Items)
	}
}
