package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

type localPersonalAdapter struct {
	app      *App
	protocol core.Protocol
}

func (a *App) newLocalPersonal(protocol core.Protocol) experience.LocalPersonal {
	if a == nil || a.spikeLibrary != nil {
		return nil
	}
	return localPersonalAdapter{app: a, protocol: protocol}
}

func (l localPersonalAdapter) withApp(ctx context.Context) context.Context {
	if l.protocol == "" || l.protocol == designerProtocol {
		return ctx
	}
	return core.WithLiveApp(ctx, string(l.protocol))
}

func personalQueryKinds(q frontend.ItemQuery) (includeFolders, includeVideos bool) {
	folderExcluded := false
	videoExcluded := false
	for _, ex := range q.ExcludedTypes {
		switch strings.ToLower(string(ex)) {
		case "folder":
			folderExcluded = true
		case "video":
			videoExcluded = true
		case string(core.TypeShow):
			if !q.MediaBrowserTypes {
				folderExcluded = true
			}
		case string(core.TypeMovie):
			if !q.MediaBrowserTypes {
				videoExcluded = true
			}
		}
	}
	if strings.EqualFold(q.Level, "video") {
		return false, !videoExcluded
	}
	if strings.EqualFold(q.Level, "folder") {
		return !folderExcluded, !videoExcluded
	}
	if len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
		return !folderExcluded, !videoExcluded
	}
	wantFolder := false
	wantVideo := false
	for _, kind := range q.UnservedTypes {
		switch strings.ToLower(kind) {
		case "folder":
			wantFolder = true
		case "video":
			wantVideo = true
		}
	}
	if !q.MediaBrowserTypes {
		for _, typ := range q.Types {
			switch typ {
			case core.TypeShow:
				wantFolder = true
			case core.TypeMovie:
				wantVideo = true
			}
		}
	}
	return wantFolder && !folderExcluded, wantVideo && !videoExcluded
}

func (l localPersonalAdapter) BrowseFolder(ctx context.Context, viewer *core.User, lib core.Library, folderKey core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
	if l.app == nil || viewer == nil || !lib.HasFolderSources() {
		return core.Page{Items: []core.Title{}, TotalExact: true}, nil
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return core.Page{Items: []core.Title{}, TotalExact: true}, nil
	}
	ctx = l.withApp(ctx)
	active, _, err := l.app.authorizePersonalLibrary(ctx, viewer, lib.ID, false, false)
	if err != nil {
		return core.Page{}, err
	}
	vctx := core.WithCatalogViewer(ctx, active)

	parentPath := ""
	if folderKey != 0 {
		folderID, ok := folderKey.LocalFolderID()
		if !ok {
			return core.Page{}, core.ErrNotFound
		}
		folder, ferr := svc.GetPersonalFolder(vctx, folderID)
		if ferr != nil || folder.LibraryID != lib.ID {
			return core.Page{}, core.ErrNotFound
		}
		parentPath = folder.Path
	}

	incFolders, incVideos := personalQueryKinds(q)
	// Personal titles carry no rating, genre or label. The share policy
	// applies uniformly to the items of each kind, so a denied kind can
	// be excluded before its index is read.
	exact := core.ExactListingTotal(ctx)
	if !exact && incFolders {
		t := personalFolderTitle(localmedia.PersonalFolder{ID: 1, LibraryID: lib.ID})
		incFolders = experience.TitleAllowedContext(ctx, surfaceViewerPolicy{app: l.app}, active, &t)
	}
	if !exact && incVideos {
		t := personalItemTitle(localmedia.PersonalItem{FileID: 1, LibraryID: lib.ID})
		incVideos = experience.TitleAllowedContext(ctx, surfaceViewerPolicy{app: l.app}, active, &t)
	}
	if !incFolders && !incVideos {
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	limit = min(limit, 5000)
	read := localmedia.PersonalBrowse{
		Scope: parentPath, Folders: incFolders, Videos: incVideos, Recursive: q.Recursive,
		ByDate: q.Sort == core.SortAdded, Desc: q.Desc && (q.Sort == core.SortTitle || q.Sort == core.SortAdded), Limit: limit, Offset: q.Offset,
		After: q.After, StartAt: q.StartAt, AdjacentTo: q.AdjacentTo, Watched: q.Watched, ViewerID: active.ID,
	}
	if q.Watched == nil && q.Favorite == nil {
		read.Query = q.Filter.Query
		read.TitleFilters = q.Filter.TitleFilters
	}
	if q.PersonalRankSort {
		read.Secondary = localmedia.PersonalSecondarySort(q.Sort, q.Desc)
	}
	if q.Watched == nil {
		read.Favorite = q.Favorite
	}
	if exact {
		read.Query, read.TitleFilters, read.Favorite = q.Filter.Query, q.Filter.TitleFilters, q.Favorite
		read.Secondary = localmedia.PersonalSecondarySort(q.Sort, q.Desc)
		if q.Sort == core.SortAdded && q.Desc {
			read.Secondary = 0
		}
		read.Resumable = q.Resumable
		for kind, typ := range []core.MediaType{core.TypeShow, core.TypeMovie} {
			base := core.LocalFolderKey(1) - 1
			if kind == 1 {
				base = core.LocalKey(1) - 1
			}
			key := fmt.Sprintf("(%d+r.entry_id)", base)
			predicate, bind := l.personalAccessPredicate(active, typ, key)
			if q.Filter.Type != "" && q.Filter.Type != typ || q.Filter.MaxContentRating != "" || q.Filter.MinContentRating != "" {
				predicate, bind = "0=1", nil
			}
			for _, excluded := range q.Filter.ExcludeKeys {
				predicate += " AND " + key + "<>?"
				bind = append(bind, excluded)
			}
			runtime := "0"
			if kind == 1 {
				runtime = "COALESCE((SELECT f.personal_runtime FROM local_files f WHERE f.id=r.entry_id),0)"
			}
			if q.Filter.MinRuntime > 0 {
				predicate += " AND " + runtime + ">=?"
				bind = append(bind, q.Filter.MinRuntime.Nanoseconds())
			}
			if q.Filter.MaxRuntime > 0 {
				predicate += " AND " + runtime + "<=?"
				bind = append(bind, q.Filter.MaxRuntime.Nanoseconds())
			}
			for _, excluded := range q.Filter.ExcludeRuntimes {
				predicate += " AND " + runtime + "<>?"
				bind = append(bind, excluded.Nanoseconds())
			}
			read.Visibility[kind], read.VisibilityArgs[kind] = predicate, bind
		}
	}
	if q.Watched != nil {
		var keys []core.RatingKey
		for _, key := range l.app.state.PendingKeys(active.ID) {
			if key.IsLocalPersonalKey() {
				keys = append(keys, key)
			}
		}
		if len(keys) > 0 {
			states, err := l.app.state.GetMany(ctx, active.ID, keys)
			if err != nil {
				return core.Page{}, err
			}
			read.Pending = make(map[core.RatingKey]bool, len(keys))
			for _, key := range keys {
				read.Pending[key] = states[key].ViewCount > 0
			}
		}
	}
	dirPage, err := svc.BrowsePersonal(vctx, lib.ID, read)
	if err != nil {
		if errors.Is(err, localmedia.ErrNotFound) {
			return core.Page{}, core.ErrNotFound
		}
		return core.Page{}, err
	}
	out := make([]core.Title, 0, len(dirPage.Folders)+len(dirPage.Items))
	for _, folder := range dirPage.Folders {
		out = append(out, personalFolderTitle(folder))
	}
	for _, item := range dirPage.Items {
		out = append(out, personalItemTitle(item))
	}
	if len(dirPage.Order) > 0 {
		byKey := make(map[core.RatingKey]core.Title, len(out))
		for _, title := range out {
			byKey[title.Key] = title
		}
		out = out[:0]
		for _, key := range dirPage.Order {
			out = append(out, byKey[key])
		}
	}
	return core.Page{Items: out, Total: dirPage.Total, TotalExact: true}, nil
}

func (a *App) personalTitleImages(_ *core.User, title *core.Title) []frontend.Image {
	if title == nil || strings.TrimSpace(title.PosterPath) == "" {
		return nil
	}
	return []frontend.Image{
		{Kind: frontend.ImagePoster, Path: title.PosterPath, Tag: title.PosterPath},
		{Kind: frontend.ImageThumb, Path: title.PosterPath, Tag: title.PosterPath},
	}
}

func (l localPersonalAdapter) Item(ctx context.Context, viewer *core.User, key core.RatingKey) (experience.LocalPersonalItem, error) {
	if l.app == nil || viewer == nil || !l.app.isPersonalLocalKey(key) {
		return experience.LocalPersonalItem{}, core.ErrNotFound
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return experience.LocalPersonalItem{}, core.ErrNotFound
	}
	ctx = l.withApp(ctx)
	active := viewer
	if l.app.users != nil {
		resolved, err := l.app.users.PolicyUser(ctx, viewer.ID)
		if err != nil || resolved == nil || resolved.ID != viewer.ID {
			return experience.LocalPersonalItem{}, core.ErrNotFound
		}
		active = resolved
	}
	vctx := core.WithCatalogViewer(ctx, active)

	if folderID, ok := key.LocalFolderID(); ok {
		folder, err := svc.GetPersonalFolder(vctx, folderID)
		if err != nil {
			return experience.LocalPersonalItem{}, core.ErrNotFound
		}
		if _, _, err := l.app.authorizePersonalLibrary(ctx, active, folder.LibraryID, false, false); err != nil {
			return experience.LocalPersonalItem{}, core.ErrNotFound
		}
		t := personalFolderTitle(folder)
		return experience.LocalPersonalItem{
			Title:    t,
			Images:   l.app.personalTitleImages(active, &t),
			Playable: false,
		}, nil
	}

	fileID, ok := key.LocalFileID()
	if !ok {
		return experience.LocalPersonalItem{}, core.ErrNotFound
	}
	item, file, err := svc.GetPersonalItem(vctx, fileID)
	if err != nil {
		return experience.LocalPersonalItem{}, core.ErrNotFound
	}
	if _, _, err := l.app.authorizePersonalLibrary(ctx, active, item.LibraryID, false, false); err != nil {
		return experience.LocalPersonalItem{}, core.ErrNotFound
	}
	t := personalItemTitle(item)
	playback, err := svc.PersonalRelease(vctx, item, file)
	if err != nil {
		t.Runtime = 0
		return experience.LocalPersonalItem{Title: t, Images: l.app.personalTitleImages(active, &t)}, nil
	}
	rel, info := playback.Release, playback.Media
	if playback.PartCount > 1 {
		t.Runtime = info.Duration
	}
	if sidecars := l.app.localSidecars(vctx, &t, info.Streams); len(sidecars) > 0 {
		nextIdx := 0
		for _, st := range info.Streams {
			nextIdx = max(nextIdx, st.Index+1)
		}
		for _, sc := range sidecars {
			sc.Index = nextIdx
			nextIdx++
			info.Streams = append(info.Streams, sc)
		}
	}
	fv := frontendVersion(&t, core.ReleaseVariant{
		ID:           rel.ID,
		Label:        rel.Name,
		Auto:         true,
		Availability: core.VersionInstant,
		Release:      rel,
		Info:         info,
	})
	if playback.PartCount > 1 {
		fv.PartCount = &playback.PartCount
	}
	return experience.LocalPersonalItem{
		Title:    t,
		Images:   l.app.personalTitleImages(active, &t),
		Playable: true,
		Tracks:   info.Streams,
		Chapters: info.Chapters,
		Versions: []frontend.Version{fv},
	}, nil
}

func (l localPersonalAdapter) ItemsMany(ctx context.Context, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]experience.LocalPersonalItem, error) {
	out := make(map[core.RatingKey]experience.LocalPersonalItem, len(keys))
	for _, key := range keys {
		if !l.app.isPersonalLocalKey(key) {
			continue
		}
		if _, seen := out[key]; seen {
			continue
		}
		if item, err := l.Item(ctx, viewer, key); err == nil {
			out[key] = item
		}
	}
	return out, nil
}

func (l localPersonalAdapter) Ancestors(ctx context.Context, viewer *core.User, key core.RatingKey) ([]core.Title, error) {
	item, err := l.Item(ctx, viewer, key)
	if err != nil {
		return nil, err
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return nil, core.ErrNotFound
	}
	vctx := core.WithCatalogViewer(l.withApp(ctx), viewer)
	var reversed []core.Title
	curParent := item.Title.ParentKey
	for depth := 0; curParent != 0 && depth < 64; depth++ {
		folderID, ok := curParent.LocalFolderID()
		if !ok {
			break
		}
		folder, ferr := svc.GetPersonalFolder(vctx, folderID)
		if ferr != nil || folder.LibraryID != item.Title.LibraryID {
			return nil, core.ErrNotFound
		}
		ft := personalFolderTitle(folder)
		reversed = append(reversed, ft)
		curParent = ft.ParentKey
	}
	slices.Reverse(reversed)
	return reversed, nil
}

func (l localPersonalAdapter) PlayableChildKeys(ctx context.Context, viewer *core.User, folderKey core.RatingKey) ([]core.RatingKey, error) {
	folderID, ok := folderKey.LocalFolderID()
	if !ok || l.app == nil || viewer == nil {
		return nil, core.ErrNotFound
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return nil, core.ErrNotFound
	}
	ctx = l.withApp(ctx)
	vctx := core.WithCatalogViewer(ctx, viewer)
	folder, err := svc.GetPersonalFolder(vctx, folderID)
	if err != nil {
		return nil, core.ErrNotFound
	}
	if _, _, err := l.app.authorizePersonalLibrary(ctx, viewer, folder.LibraryID, false, false); err != nil {
		return nil, err
	}
	var keys []core.RatingKey
	const pageSize = 1000
	for offset := 0; ; offset += pageSize {
		items, total, err := svc.ListPersonalSubtreeVideos(vctx, folder.LibraryID, folder.Path, false, pageSize, offset)
		if err != nil {
			return nil, err
		}
		for i := range items {
			keys = append(keys, core.LocalKey(items[i].FileID))
		}
		if len(items) == 0 || offset+len(items) >= total {
			break
		}
	}
	return keys, nil
}

// PersonalRecentlyAddedRank uses the same personal video membership and
// modification times as Recent, with viewer restrictions before paging.
func (l localPersonalAdapter) PersonalRecentlyAddedRank(ctx context.Context, viewer *core.User, lib core.Library) (core.TitleBrowseRank, error) {
	if l.app.localMediaService() == nil {
		return core.TitleBrowseRank{}, nil
	}
	active, _, err := l.app.authorizePersonalLibrary(l.withApp(ctx), viewer, lib.ID, false, false)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return core.TitleBrowseRank{}, nil
		}
		return core.TitleBrowseRank{}, err
	}
	key := fmt.Sprintf("(%d+p.file_id)", int64(core.LocalKey(1))-1)
	predicate, bind := l.personalAccessPredicate(active, core.TypeMovie, key)
	from := " FROM local_personal p JOIN local_files f ON f.id=p.file_id WHERE p.library_id=? AND (" + predicate + ")"
	args := append([]any{lib.ID}, bind...)
	return core.TitleBrowseRank{
		SQL:  "SELECT " + key + " AS rating_key, NULLIF(p.mtime,0)/1000000000 AS sort_value, lower(p.title) AS sort_title" + from,
		Args: args, CountSQL: "SELECT COUNT(*)" + from, CountArgs: args,
	}, nil
}

func (l localPersonalAdapter) personalAccessPredicate(active *core.User, typ core.MediaType, key string) (string, []any) {
	// A personal projection has no certification, genre, keyword or
	// catalogue collection name. Its key can still carry owner labels.
	if active.MaxContentRating != "" {
		return "0=1", nil
	}
	where := "1=1"
	var args []any
	if s := l.app.safety; s != nil {
		policy := s.ForUser(active)
		useOwnerTags, useCollections := s.LabelSources()
		if !useOwnerTags && len(policy.AllowedTags)+len(policy.ExcludedTags) > 0 {
			return "0=1", nil
		}
		share := s.BrowseShareFilter(active, typ)
		if share.MaxContentRating != "" || share.MinContentRating != "" ||
			len(share.ContentRatings) > 0 && !slices.ContainsFunc(share.ContentRatings, unratedPersonalShare) ||
			slices.ContainsFunc(share.ExcludeContentRatings, unratedPersonalShare) {
			return "0=1", nil
		}
		for _, tags := range []struct {
			values []string
			deny   bool
		}{{policy.AllowedTags, false}, {policy.ExcludedTags, true}} {
			if len(tags.values) == 0 {
				continue
			}
			predicate, bind := sharefilter.OwnerTagMatchSQL([]string{key}, tags.values)
			if tags.deny {
				predicate = "NOT (" + predicate + ")"
			}
			where += " AND (" + predicate + ")"
			args = append(args, bind...)
		}
		for _, labels := range []struct {
			values []string
			deny   bool
		}{{share.IncludeCollectionNames, false}, {share.ExcludeCollectionNames, true}} {
			if len(labels.values) == 0 {
				continue
			}
			ownerKey := ""
			if useCollections {
				ownerKey = key
			}
			var tagKeys []string
			if useOwnerTags {
				tagKeys = []string{key}
			}
			predicate, bind := sharefilter.CollectionLabelPredicateSQL(store.DialectOf(l.app.db), "''", ownerKey, labels.values, labels.deny, tagKeys...)
			where += " AND (" + predicate + ")"
			args = append(args, bind...)
		}
	}
	return where, args
}

func (l localPersonalAdapter) PersonalRecentTitles(ctx context.Context, viewer *core.User, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	svc := l.app.localMediaService()
	if svc == nil {
		return nil, core.ErrNotAvailable
	}
	ctx = l.withApp(ctx)
	active, _, err := l.app.authorizePersonalLibrary(ctx, viewer, lib.ID, false, false)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(keys))
	for _, key := range keys {
		if id, ok := key.LocalFileID(); ok {
			ids = append(ids, id)
		}
	}
	items, err := svc.PersonalRecentByIDs(core.WithCatalogViewer(ctx, active), lib.ID, ids)
	if err != nil {
		return nil, err
	}
	result := make(map[core.RatingKey]core.Title, len(items))
	for _, item := range items {
		title := personalItemTitle(item)
		result[title.Key] = title
	}
	return result, nil
}

func unratedPersonalShare(value string) bool {
	return strings.EqualFold(value, "nr") || strings.EqualFold(value, "none")
}

func (l localPersonalAdapter) Recent(ctx context.Context, viewer *core.User, lib core.Library, limit int) ([]frontend.LatestItem, error) {
	if l.app == nil || viewer == nil || !lib.HasFolderSources() {
		return nil, nil
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return nil, nil
	}
	ctx = l.withApp(ctx)
	active, _, err := l.app.authorizePersonalLibrary(ctx, viewer, lib.ID, false, false)
	if err != nil {
		return nil, nil
	}
	items, err := svc.ListRecentPersonal(core.WithCatalogViewer(ctx, active), lib.ID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.LatestItem, 0, len(items))
	for i := range items {
		t := personalItemTitle(items[i])
		var addedAt *time.Time
		if !items[i].ModTime.IsZero() {
			ts := items[i].ModTime
			addedAt = &ts
		}
		out = append(out, frontend.LatestItem{Title: t, AddedAt: addedAt})
	}
	return out, nil
}

func (l localPersonalAdapter) Count(ctx context.Context, viewer *core.User, lib core.Library) (int, error) {
	if l.app == nil || viewer == nil || !lib.HasFolderSources() {
		return 0, nil
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return 0, nil
	}
	ctx = l.withApp(ctx)
	active, _, err := l.app.authorizePersonalLibrary(ctx, viewer, lib.ID, false, false)
	if err != nil {
		return 0, nil
	}
	return svc.CountPersonalItems(core.WithCatalogViewer(ctx, active), lib.ID)
}

func (a *App) cachedOrLocalPersonalGet(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if a.isPersonalLocalKey(key) {
		return a.personalStoredTitle(ctx, key)
	}
	if a == nil || a.catalog == nil {
		return nil, core.ErrNotAvailable
	}
	if key.Kind() != core.KindMovie {
		return a.catalog.CachedGet(ctx, key)
	}
	viewer, err := a.cachedTitleViewer(ctx)
	if err != nil {
		return nil, err
	}
	return a.cachedViewerTitle(ctx, viewer, key)
}

func (a *App) cachedTitleViewer(ctx context.Context) (*core.User, error) {
	if id := core.CatalogViewerID(ctx); id > 0 && a.users != nil {
		return reqmemo.Do(ctx, fmt.Sprintf("app:cached-title-viewer:%d", id), func() (*core.User, error) {
			return a.experienceViewer(ctx, id)
		})
	}
	return nil, nil
}

func (a *App) cachedOrLocalPersonalGetMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	var personalKeys, catKeys []core.RatingKey
	for _, k := range keys {
		if a.isPersonalLocalKey(k) {
			personalKeys = append(personalKeys, k)
		} else {
			catKeys = append(catKeys, k)
		}
	}
	var out map[core.RatingKey]core.Title
	if len(catKeys) > 0 && a != nil && a.catalog != nil {
		var viewer *core.User
		var err error
		if slices.ContainsFunc(catKeys, func(key core.RatingKey) bool { return key.Kind() == core.KindMovie }) {
			viewer, err = a.cachedTitleViewer(ctx)
			if err != nil {
				return nil, err
			}
		}
		out, err = a.cachedViewerTitles(ctx, viewer, catKeys)
		if err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = make(map[core.RatingKey]core.Title, len(keys))
	}
	for _, k := range personalKeys {
		if _, seen := out[k]; seen {
			continue
		}
		if t, err := a.personalStoredTitle(ctx, k); err == nil && t != nil {
			out[k] = *t
		}
	}
	return out, nil
}

func (a *App) personalRecentTitles(ctx context.Context, viewer *core.User, libID core.LibraryID, limit int) ([]core.Title, error) {
	return a.personalRecentTitlesExcluding(ctx, viewer, libID, limit, nil)
}

func (a *App) personalRecentTitlesExcluding(ctx context.Context, viewer *core.User, libID core.LibraryID, limit int, excluded []core.RatingKey) ([]core.Title, error) {
	if a == nil || viewer == nil || libID <= 0 || a.spikeLibrary != nil {
		return nil, nil
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, nil
	}
	active, _, err := a.authorizePersonalLibrary(ctx, viewer, libID, false, false)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := svc.ListRecentPersonal(core.WithCatalogViewer(ctx, active), libID, limit, excluded...)
	if err != nil {
		return nil, err
	}
	out := make([]core.Title, 0, len(items))
	for i := range items {
		t := personalItemTitle(items[i])
		if experience.TitleAllowedContext(ctx, a.safety, active, &t) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (l localPersonalAdapter) ExportVideos(ctx context.Context, viewer *core.User, lib core.Library, after core.RatingKey, limit int) ([]core.Title, error) {
	svc := l.app.localMediaService()
	if svc == nil {
		return nil, nil
	}
	ctx = l.withApp(ctx)
	active, _, err := l.app.authorizePersonalLibrary(ctx, viewer, lib.ID, false, false)
	if err != nil {
		return nil, err
	}
	sample := personalItemTitle(localmedia.PersonalItem{FileID: 1, LibraryID: lib.ID})
	if !experience.TitleAllowedContext(ctx, surfaceViewerPolicy{app: l.app}, active, &sample) {
		return nil, nil
	}
	fileID, _ := after.LocalFileID()
	items, err := svc.PersonalByFileID(core.WithCatalogViewer(ctx, active), lib.ID, fileID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]core.Title, 0, len(items))
	for _, item := range items {
		out = append(out, personalItemTitle(item))
	}
	return out, nil
}
