package app

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

// lateClosers stops services an App builds on first use, after its
// startup closers are fixed. App.Close runs them before the database
// closes; a service built after Close is closed at once instead.
type lateClosers struct {
	mu     sync.Mutex
	closed bool
	fns    []func()
}

// add registers fn, or reports false when the App has already closed.
func (l *lateClosers) add(fn func()) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.fns = append(l.fns, fn)
	return true
}

func (l *lateClosers) close() {
	l.mu.Lock()
	l.closed = true
	fns := l.fns
	l.fns = nil
	l.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

func (a *App) pluginItemsStore() *pluginitems.Service {
	if a == nil || a.db == nil {
		return nil
	}
	if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil {
		return a.pluginsRT.pluginitems
	}
	a.fallbackItemsOnce.Do(func() {
		svc, err := pluginitems.New(context.Background(), a.db, pluginitems.Options{Logger: a.log})
		if err != nil {
			return
		}
		if !a.lateClosers.add(svc.Close) {
			svc.Close()
			return
		}
		a.fallbackItems = svc
	})
	return a.fallbackItems
}

func (a *App) isPluginLibraryActiveForCollections(ctx context.Context, lib core.Library) bool {
	if !lib.IsPluginBacked() {
		return false
	}
	if a.pluginsRT != nil && a.pluginsRT.kindCatalog != nil {
		return a.pluginsRT.kindCatalog.IsPluginLibraryActive(ctx, lib)
	}
	items := a.pluginItemsStore()
	if items == nil {
		return false
	}
	_, err := items.GetKind(ctx, lib.PluginID, lib.KindKey)
	return err == nil
}

type appPluginCatalog struct{ app *App }

var _ collections.PluginCatalog = appPluginCatalog{}

func (p appPluginCatalog) LegacyKindSections(ctx context.Context) (map[int]core.MediaType, error) {
	if p.app.libraries != nil {
		return p.app.libraries.LegacyPluginSections(ctx)
	}
	return nil, nil
}

func (p appPluginCatalog) ReplaceCollectionPicksTx(ctx context.Context, tx *sql.Tx, id int64, picks []core.CollectionItemPick) error {
	if items := p.app.pluginItemsStore(); items != nil {
		return items.StageCollectionPicksTx(ctx, tx, id, picks)
	}
	return nil
}

func (p appPluginCatalog) ResolveTokens(ctx context.Context, tokens []string) (map[string]core.RatingKey, error) {
	out := make(map[string]core.RatingKey, len(tokens))
	items := p.app.pluginItemsStore()
	if items == nil || len(tokens) == 0 {
		return out, nil
	}
	type partToken struct {
		token string
		part  core.RatingKey
	}
	refTokens := make(map[core.ItemRef][]string)
	var refs []core.ItemRef
	keyTokens := make(map[core.RatingKey][]string)
	partTokens := make(map[core.RatingKey][]partToken)
	var keys []core.RatingKey
	seenKey := make(map[core.RatingKey]bool)

	for _, raw := range tokens {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if ref, err := core.ParseItemRef(trimmed); err == nil && ref.Valid() {
			if _, seen := refTokens[ref]; !seen {
				refs = append(refs, ref)
			}
			refTokens[ref] = append(refTokens[ref], raw)
			if trimmed != raw {
				refTokens[ref] = append(refTokens[ref], trimmed)
			}
			continue
		}
		rk, err := core.ParseRatingKey(trimmed)
		if err != nil || !rk.IsPluginKey() {
			continue
		}
		if parentKey, _, isPart := rk.PluginPart(); isPart {
			if !seenKey[parentKey] {
				seenKey[parentKey] = true
				keys = append(keys, parentKey)
			}
			partTokens[parentKey] = append(partTokens[parentKey], partToken{token: raw, part: rk})
			if trimmed != raw {
				partTokens[parentKey] = append(partTokens[parentKey], partToken{token: trimmed, part: rk})
			}
			continue
		}
		if !seenKey[rk] {
			seenKey[rk] = true
			keys = append(keys, rk)
		}
		keyTokens[rk] = append(keyTokens[rk], raw)
		if trimmed != raw {
			keyTokens[rk] = append(keyTokens[rk], trimmed)
		}
	}

	// Token resolution reads only each item's key, never its artwork.
	if len(refs) > 0 {
		byRef, err := items.GetByRefsWithoutArt(ctx, refs)
		if err != nil {
			return nil, err
		}
		for ref, ki := range byRef {
			if ki.Item.Key == 0 {
				continue
			}
			for _, tok := range refTokens[ref] {
				out[tok] = ki.Item.Key
			}
		}
	}

	if len(keys) > 0 {
		byKey, err := items.GetByKeysWithoutArt(ctx, keys)
		if err != nil {
			return nil, err
		}
		var missing []core.RatingKey
		for _, rk := range keys {
			ki, ok := byKey[rk]
			if !ok {
				if len(keyTokens[rk]) > 0 {
					missing = append(missing, rk)
				}
				continue
			}
			for _, tok := range keyTokens[rk] {
				out[tok] = ki.Item.Key
			}
			for _, pt := range partTokens[rk] {
				out[pt.token] = pt.part
			}
		}
		if len(missing) > 0 {
			if parts, perr := items.GetPartsByKeys(ctx, missing); perr == nil {
				for rk, part := range parts {
					for _, tok := range keyTokens[rk] {
						out[tok] = part.Key
					}
				}
			}
		}
	}

	return out, nil
}

func (p appPluginCatalog) Identities(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]collections.PluginItemIdentity, error) {
	out := make(map[core.RatingKey]collections.PluginItemIdentity, len(keys))
	items := p.app.pluginItemsStore()
	if items == nil || len(keys) == 0 {
		return out, nil
	}
	var fetchKeys []core.RatingKey
	seen := make(map[core.RatingKey]bool, len(keys))
	partToParent := make(map[core.RatingKey]core.RatingKey)
	for _, rk := range keys {
		if !rk.IsPluginKey() {
			continue
		}
		if parentKey, _, isPart := rk.PluginPart(); isPart {
			partToParent[rk] = parentKey
			if !seen[parentKey] {
				seen[parentKey] = true
				fetchKeys = append(fetchKeys, parentKey)
			}
			continue
		}
		if !seen[rk] {
			seen[rk] = true
			fetchKeys = append(fetchKeys, rk)
		}
	}
	if len(fetchKeys) == 0 {
		return out, nil
	}
	// Identities describe where an item lives (plugin, kind, library and
	// part), never how it looks: skip the artwork read.
	byKey, err := items.GetByKeysWithoutArt(ctx, fetchKeys)
	if err != nil {
		return nil, err
	}
	var missing []core.RatingKey
	for _, rk := range fetchKeys {
		ki, ok := byKey[rk]
		if !ok {
			missing = append(missing, rk)
			continue
		}
		pluginID, kindKey, _, valid := ki.Item.Ref.Parse()
		if !valid {
			continue
		}
		out[rk] = collections.PluginItemIdentity{
			PluginID:  pluginID,
			KindKey:   kindKey,
			ItemRef:   ki.Item.Ref,
			LibraryID: ki.LibraryID,
		}
	}
	for partRK, parentRK := range partToParent {
		if id, ok := out[parentRK]; ok {
			id.Part = true
			_, idx, _ := partRK.PluginPart()
			id.PartIndex = idx + 1
			for _, part := range core.ExtractKindItemPartsFromItem(byKey[parentRK].Item) {
				if part.Index == idx {
					id.PartTitle = part.Name
					break
				}
			}
			out[partRK] = id
		}
	}
	if len(missing) > 0 {
		if parts, perr := items.GetPartsByKeys(ctx, missing); perr == nil && len(parts) > 0 {
			var refs []core.ItemRef
			for _, part := range parts {
				refs = append(refs, part.ItemRef)
			}
			if parents, rerr := items.GetByRefsWithoutArt(ctx, refs); rerr == nil {
				for rk, part := range parts {
					parent, ok := parents[part.ItemRef]
					if !ok {
						continue
					}
					pluginID, kindKey, _, valid := parent.Item.Ref.Parse()
					if !valid {
						continue
					}
					out[rk] = collections.PluginItemIdentity{
						PluginID:  pluginID,
						KindKey:   kindKey,
						ItemRef:   parent.Item.Ref,
						LibraryID: parent.LibraryID,
						Part:      true,
						PartTitle: part.Name,
						PartIndex: part.PartIndex + 1,
					}
				}
			}
		}
	}
	return out, nil
}

func normalizePluginCollectionView(piv experience.PluginItemView) core.Title {
	title := piv.Title
	poster, backdrop := pluginItemArtwork(piv)
	if title.Type == core.TypeEpisode && pluginHTTPURL(title.StillPath) == "" {
		title.StillPath = ""
	}
	if pluginHTTPURL(title.PosterPath) == "" {
		title.PosterPath = poster
	}
	if pluginHTTPURL(title.BackdropPath) == "" {
		title.BackdropPath = backdrop
	}
	if title.ContentKind == "" && piv.Library.PluginID != "" && piv.Library.KindKey != "" {
		title.ContentKind = core.PluginMediaType(piv.Library.PluginID, piv.Library.KindKey)
	}
	if title.KindLabel == "" && piv.Library.Name != "" {
		title.KindLabel = piv.Library.Name
	}
	return title
}

func normalizePluginTitleDirect(t core.Title, art []core.KindArtRef, lib core.Library) core.Title {
	var poster, backdrop, thumb, fallback string
	if t.Type == core.TypeEpisode {
		poster = pluginHTTPURL(t.StillPath)
	}
	if poster == "" {
		poster = pluginHTTPURL(t.PosterPath)
	}
	backdrop = pluginHTTPURL(t.BackdropPath)
	for _, a := range art {
		u := pluginHTTPURL(a.URL)
		if u == "" {
			continue
		}
		switch a.Role {
		case "poster":
			if poster == "" {
				poster = u
			}
		case "thumb":
			if thumb == "" {
				thumb = u
			}
		case "backdrop":
			if backdrop == "" {
				backdrop = u
			}
		case "logo", "banner":
		default:
			if fallback == "" {
				fallback = u
			}
		}
	}
	if poster == "" {
		if thumb != "" {
			poster = thumb
		} else {
			poster = fallback
		}
	}
	if t.Type == core.TypeEpisode && pluginHTTPURL(t.StillPath) == "" {
		t.StillPath = ""
	}
	t.PosterPath = poster
	t.BackdropPath = backdrop
	t.LibraryID = lib.ID
	if t.ContentKind == "" && lib.PluginID != "" && lib.KindKey != "" {
		t.ContentKind = core.PluginMediaType(lib.PluginID, lib.KindKey)
	}
	if t.KindLabel == "" && lib.Name != "" {
		t.KindLabel = lib.Name
	}
	return t
}

func (p appPluginCatalog) Titles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	if p.app == nil || len(keys) == 0 {
		return []core.Title{}, nil
	}
	lookupCtx := core.WithNoContainerExpand(ctx)
	if p.app.pluginsRT != nil && p.app.pluginsRT.kindCatalog != nil {
		views, err := p.app.pluginsRT.kindCatalog.ItemsMany(lookupCtx, keys)
		if err != nil {
			return nil, err
		}
		// Batch-resolve immediate ancestor artwork for child items without their own poster.
		var ancKeys []core.RatingKey
		seenAnc := make(map[core.RatingKey]bool)
		for _, piv := range views {
			poster, backdrop := pluginItemArtwork(piv)
			if poster != "" && backdrop != "" {
				continue
			}
			for _, candidate := range []core.RatingKey{piv.Title.ParentKey, piv.Title.ShowKey} {
				if candidate.IsPluginKey() && !seenAnc[candidate] {
					if _, already := views[candidate]; !already {
						seenAnc[candidate] = true
						ancKeys = append(ancKeys, candidate)
					}
				}
			}
		}
		var ancViews map[core.RatingKey]experience.PluginItemView
		if len(ancKeys) > 0 {
			ancViews, _ = p.app.pluginsRT.kindCatalog.ItemsMany(lookupCtx, ancKeys)
		}
		lookupView := func(k core.RatingKey) (experience.PluginItemView, bool) {
			if v, ok := views[k]; ok {
				return v, true
			}
			if ancViews != nil {
				v, ok := ancViews[k]
				return v, ok
			}
			return experience.PluginItemView{}, false
		}
		out := make([]core.Title, 0, len(keys))
		seen := make(map[core.RatingKey]bool, len(keys))
		for _, k := range keys {
			if seen[k] {
				continue
			}
			piv, ok := views[k]
			if !ok {
				continue
			}
			seen[k] = true
			t := normalizePluginCollectionView(piv)
			if t.PosterPath == "" || t.BackdropPath == "" {
				for _, candidate := range []core.RatingKey{t.ParentKey, t.ShowKey} {
					if !candidate.IsPluginKey() {
						continue
					}
					if anc, aok := lookupView(candidate); aok {
						ap, ab := pluginItemArtwork(anc)
						if t.PosterPath == "" && ap != "" {
							t.PosterPath = ap
						}
						if t.BackdropPath == "" && ab != "" {
							t.BackdropPath = ab
						}
					}
				}
			}
			out = append(out, t)
		}
		return out, nil
	}

	items := p.app.pluginItemsStore()
	if items == nil || p.app.libraries == nil {
		return []core.Title{}, nil
	}
	byKey, err := items.GetByKeys(lookupCtx, keys)
	if err != nil {
		return nil, err
	}
	libsCache := make(map[core.LibraryID]core.Library)
	kindsCache := make(map[core.LibraryID]pluginitems.KindRecord)
	out := make([]core.Title, 0, len(keys))
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, k := range keys {
		if seen[k] {
			continue
		}
		ki, ok := byKey[k]
		if !ok {
			continue
		}
		lib, lok := libsCache[ki.LibraryID]
		if !lok {
			var lerr error
			lib, lerr = p.app.libraries.Get(lookupCtx, ki.LibraryID)
			if lerr != nil {
				continue
			}
			libsCache[ki.LibraryID] = lib
		}
		rec, rok := kindsCache[ki.LibraryID]
		if !rok {
			var kerr error
			rec, kerr = items.GetKind(lookupCtx, lib.PluginID, lib.KindKey)
			if kerr != nil {
				continue
			}
			kindsCache[ki.LibraryID] = rec
		}
		hidden, herr := items.ItemHidden(core.WithExplicitSearch(lookupCtx), lib, ki.Item.Ref)
		if herr != nil || hidden {
			continue
		}
		seen[k] = true
		proj := pluginitems.Project(ki.Item, rec.Decl, lib.Present, lib.CardShape)
		out = append(out, normalizePluginTitleDirect(proj, ki.Item.Art, lib))
	}
	return out, nil
}

func (p appPluginCatalog) selectLibrariesForScopes(ctx context.Context, scopes []string) ([]core.Library, error) {
	if p.app == nil || p.app.libraries == nil {
		return nil, nil
	}
	listed, err := p.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	wantAll := slices.Contains(scopes, "all")
	wantKinds := make(map[string]bool)
	wantLibs := make(map[core.LibraryID]bool)
	for _, scope := range scopes {
		if pluginID, kindKey, ok := core.ParsePluginMediaType(scope); ok {
			wantKinds[string(core.PluginMediaType(pluginID, kindKey))] = true
			continue
		}
		if id, ok := core.ParseCollectionLibraryScope(scope); ok {
			wantLibs[id] = true
		}
	}
	var selected []core.Library
	for _, lib := range listed {
		if !lib.IsPluginBacked() {
			continue
		}
		if wantLibs[lib.ID] {
			if p.app.isPluginLibraryActiveForCollections(ctx, lib) {
				selected = append(selected, lib)
			}
			continue
		}
		if lib.Source != core.LibraryPlugin {
			continue
		}
		if wantAll || wantKinds[string(lib.ContentKind())] {
			if p.app.isPluginLibraryActiveForCollections(ctx, lib) {
				selected = append(selected, lib)
			}
		}
	}
	return selected, nil
}

func (p appPluginCatalog) CandidateTitles(ctx context.Context, scopes []string) ([]core.Title, error) {
	libs, err := p.selectLibrariesForScopes(ctx, scopes)
	if err != nil || len(libs) == 0 {
		return nil, err
	}
	lookupCtx := core.WithNoContainerExpand(ctx)
	const pageSize = 500
	var out []core.Title
	seen := make(map[core.RatingKey]bool)

	if p.app.pluginsRT != nil && p.app.pluginsRT.kindCatalog != nil {
		kc := p.app.pluginsRT.kindCatalog
		for _, lib := range libs {
			cursor := ""
			for {
				page, err := kc.Browse(lookupCtx, lib, frontend.ItemQuery{NoTotal: true}, cursor, pageSize)
				if err != nil {
					return nil, err
				}
				if len(page.Items) == 0 {
					break
				}
				for _, t := range page.Items {
					if t.Key == 0 || seen[t.Key] {
						continue
					}
					seen[t.Key] = true
					if t.ContentKind == "" {
						t.ContentKind = core.PluginMediaType(lib.PluginID, lib.KindKey)
					}
					if t.KindLabel == "" && lib.Name != "" {
						t.KindLabel = lib.Name
					}
					t.PosterPath = pluginHTTPURL(t.PosterPath)
					t.BackdropPath = pluginHTTPURL(t.BackdropPath)
					out = append(out, t)
				}
				if page.NextCursor == "" || page.NextCursor == cursor {
					break
				}
				cursor = page.NextCursor
			}
		}
		return out, nil
	}

	items := p.app.pluginItemsStore()
	if items == nil {
		return nil, nil
	}
	for _, lib := range libs {
		rec, kerr := items.GetKind(lookupCtx, lib.PluginID, lib.KindKey)
		if kerr != nil {
			continue
		}
		effectiveLib := lib
		effectiveLib.ID = rec.LibraryID
		policy, perr := items.LibraryPolicy(lookupCtx, effectiveLib)
		if perr != nil {
			continue
		}
		level := ""
		if len(rec.Decl.Levels) > 0 {
			level = rec.Decl.Levels[0].Key
		}
		cursor := ""
		for {
			page, err := items.Browse(lookupCtx, pluginitems.BrowseQuery{
				NoTotal: true, Policy: policy, LibraryID: rec.LibraryID, Level: level,
				CollectionID: lib.CollectionID, Cursor: cursor, Limit: pageSize,
			})
			if err != nil {
				return nil, err
			}
			if len(page.Items) == 0 {
				break
			}
			for _, it := range page.Items {
				if it.Key == 0 || seen[it.Key] {
					continue
				}
				seen[it.Key] = true
				proj := pluginitems.Project(it, rec.Decl, lib.Present, lib.CardShape)
				out = append(out, normalizePluginTitleDirect(proj, it.Art, lib))
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}
	return out, nil
}

func (p appPluginCatalog) SearchTitles(ctx context.Context, query string, mediaType core.MediaType, limit int) ([]core.Title, error) {
	query = strings.TrimSpace(query)
	if p.app == nil || p.app.libraries == nil || query == "" {
		return []core.Title{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	listed, err := p.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	wantKind := ""
	if pluginID, kindKey, ok := core.ParsePluginMediaType(string(mediaType)); ok {
		wantKind = string(core.PluginMediaType(pluginID, kindKey))
	}
	var libs []core.Library
	for _, lib := range listed {
		if lib.Source != core.LibraryPlugin || !lib.IsPluginBacked() {
			continue
		}
		if wantKind != "" && string(lib.ContentKind()) != wantKind {
			continue
		}
		if p.app.isPluginLibraryActiveForCollections(ctx, lib) {
			libs = append(libs, lib)
		}
	}
	if len(libs) == 0 {
		return []core.Title{}, nil
	}
	lookupCtx := core.WithNoContainerExpand(ctx)
	var out []core.Title
	seen := make(map[core.RatingKey]bool)

	if p.app.pluginsRT != nil && p.app.pluginsRT.kindCatalog != nil {
		kc := p.app.pluginsRT.kindCatalog
		reads := make([]<-chan []core.Title, len(libs))
		for i, lib := range libs {
			reads[i] = frontend.StartSearchRead(lookupCtx, func(ctx context.Context) []core.Title {
				items, _ := kc.Search(ctx, lib, query, frontend.ItemQuery{}, limit)
				return items
			})
		}
		for i, lib := range libs {
			hits := frontend.ReadSearchResult(lookupCtx, reads[i])
			for _, t := range hits {
				if t.Key == 0 || seen[t.Key] {
					continue
				}
				seen[t.Key] = true
				if t.ContentKind == "" {
					t.ContentKind = core.PluginMediaType(lib.PluginID, lib.KindKey)
				}
				if t.KindLabel == "" && lib.Name != "" {
					t.KindLabel = lib.Name
				}
				t.PosterPath = pluginHTTPURL(t.PosterPath)
				t.BackdropPath = pluginHTTPURL(t.BackdropPath)
				out = append(out, t)
				if len(out) >= limit {
					return out, nil
				}
			}
		}
		return out, nil
	}

	items := p.app.pluginItemsStore()
	if items == nil {
		return []core.Title{}, nil
	}
	for _, lib := range libs {
		rec, kerr := items.GetKind(lookupCtx, lib.PluginID, lib.KindKey)
		if kerr != nil {
			continue
		}
		policy, perr := items.LibraryPolicy(core.WithExplicitSearch(lookupCtx), lib)
		if perr != nil {
			continue
		}
		page, serr := items.Search(lookupCtx, pluginitems.SearchQuery{
			NoTotal:   true,
			Policy:    policy,
			LibraryID: rec.LibraryID,
			Query:     query,
			Limit:     limit,
		})
		if serr != nil {
			continue
		}
		for _, it := range page.Items {
			if it.Key == 0 || seen[it.Key] {
				continue
			}
			seen[it.Key] = true
			proj := pluginitems.Project(it, rec.Decl, lib.Present, lib.CardShape)
			out = append(out, normalizePluginTitleDirect(proj, it.Art, lib))
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	return out, nil
}

// pluginTitlesInLibrary reports which plugin RatingKeys belong to lib (applying
// the home plugin library's visibility rules, lib's own visibility rules, and
// for a plugin-backed LibraryCollection, membership in lib.CollectionID). When
// includeDescendants is true, child items (tracks, episodes, chapters, parts)
// inherit membership from an admitted ancestor container in lib.CollectionID.
func (a *App) pluginTitlesInLibrary(ctx context.Context, lib core.Library, keys []core.RatingKey, includeDescendants bool) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool)
	if a == nil || !lib.IsPluginBacked() || len(keys) == 0 {
		return out, nil
	}
	if lib.Source != core.LibraryPlugin && lib.Source != core.LibraryCollection {
		return out, nil
	}
	if lib.Source == core.LibraryCollection && (lib.CollectionID <= 0 || a.collections == nil || lib.Hidden) {
		return out, nil
	}
	items := a.pluginItemsStore()
	if items == nil {
		return out, nil
	}
	rec, err := items.GetKind(ctx, lib.PluginID, lib.KindKey)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return out, nil
		}
		return nil, err
	}

	var fetchKeys []core.RatingKey
	seenFetch := make(map[core.RatingKey]bool, len(keys))
	reqBase := make(map[core.RatingKey]core.RatingKey, len(keys))
	for _, rk := range keys {
		if !rk.IsPluginKey() {
			continue
		}
		base := rk
		if parentKey, _, isPart := rk.PluginPart(); isPart {
			base = parentKey
		}
		reqBase[rk] = base
		if !seenFetch[base] {
			seenFetch[base] = true
			fetchKeys = append(fetchKeys, base)
		}
	}
	if len(fetchKeys) == 0 {
		return out, nil
	}

	byKey, err := items.GetByKeys(ctx, fetchKeys)
	if err != nil {
		return nil, err
	}
	var missing []core.RatingKey
	for _, base := range fetchKeys {
		if _, ok := byKey[base]; !ok {
			missing = append(missing, base)
		}
	}
	if len(missing) > 0 {
		if parts, perr := items.GetPartsByKeys(ctx, missing); perr == nil && len(parts) > 0 {
			var partRefs []core.ItemRef
			for _, part := range parts {
				partRefs = append(partRefs, part.ItemRef)
			}
			if parents, rerr := items.GetByRefs(ctx, partRefs); rerr == nil {
				for base, part := range parts {
					if parent, ok := parents[part.ItemRef]; ok {
						byKey[base] = parent
					}
				}
			}
		}
	}

	candidates := make(map[core.RatingKey]core.KindItem, len(keys))
	var refs []core.ItemRef
	seenRef := make(map[core.ItemRef]bool, len(keys))
	for rk, base := range reqBase {
		ki, ok := byKey[base]
		if !ok || ki.LibraryID != rec.LibraryID {
			continue
		}
		if ki.Item.Ref.Plugin() != lib.PluginID || ki.Item.Ref.Kind() != lib.KindKey {
			continue
		}
		candidates[rk] = ki.Item
		if !seenRef[ki.Item.Ref] {
			seenRef[ki.Item.Ref] = true
			refs = append(refs, ki.Item.Ref)
		}
	}
	if len(candidates) == 0 {
		return out, nil
	}

	// Check home plugin library visibility when separate from lib.
	if a.libraries != nil && rec.LibraryID != lib.ID {
		homeLib, herr := a.libraries.Get(ctx, rec.LibraryID)
		if herr != nil || homeLib.Hidden || !a.isPluginLibraryActiveForCollections(ctx, homeLib) {
			return out, nil
		}
		{
			homeVis, verr := items.FilterVisibleRefs(ctx, homeLib, refs)
			if verr != nil {
				return nil, verr
			}
			refs = append(refs[:0], seenRefKeys(homeVis)...)
			for rk, it := range candidates {
				if !homeVis[it.Ref] {
					delete(candidates, rk)
				}
			}
		}
	}
	if len(candidates) == 0 {
		return out, nil
	}

	effectiveLib := lib
	effectiveLib.ID = rec.LibraryID
	policyCtx := ctx
	if lib.Source == core.LibraryCollection {
		policyCtx = core.WithDiscoverabilityRules(ctx)
	}
	libVis, err := items.FilterVisibleRefs(policyCtx, effectiveLib, refs)
	if err != nil {
		return nil, err
	}
	for rk, it := range candidates {
		if !libVis[it.Ref] {
			delete(candidates, rk)
		}
	}
	if len(candidates) == 0 {
		return out, nil
	}

	if lib.Source == core.LibraryPlugin {
		for rk := range candidates {
			out[rk] = true
		}
		return out, nil
	}

	// Plugin-backed LibraryCollection: check collections_members (directly, and
	// optionally up the ParentID chain for child tracks/episodes/chapters).
	refChain := make(map[core.RatingKey][]string, len(candidates))
	probeRefs := make([]string, 0, len(candidates))
	seenProbe := make(map[string]bool, len(candidates))
	addProbe := func(r string) {
		if r != "" && !seenProbe[r] {
			seenProbe[r] = true
			probeRefs = append(probeRefs, r)
		}
	}
	if !includeDescendants {
		for rk, it := range candidates {
			refChain[rk] = []string{rk.String()}
			addProbe(rk.String())
			if byKey[reqBase[rk]].Item.Key == rk {
				refChain[rk] = append(refChain[rk], string(it.Ref))
				addProbe(string(it.Ref))
			}
		}
	} else {
		curItems := make(map[core.RatingKey]core.KindItem, len(candidates))
		for rk, it := range candidates {
			refChain[rk] = []string{rk.String(), string(it.Ref)}
			addProbe(rk.String())
			addProbe(string(it.Ref))
			if it.ParentID != "" {
				curItems[rk] = it
			}
		}
		for depth := 0; depth < 5 && len(curItems) > 0; depth++ {
			var parentRefs []core.ItemRef
			seenParent := make(map[core.ItemRef]bool)
			for _, it := range curItems {
				pr := core.NewItemRef(lib.PluginID, lib.KindKey, it.ParentID)
				if pr.Valid() && !seenParent[pr] {
					seenParent[pr] = true
					parentRefs = append(parentRefs, pr)
				}
			}
			if len(parentRefs) == 0 {
				break
			}
			parents, perr := items.GetByRefs(ctx, parentRefs)
			if perr != nil || len(parents) == 0 {
				break
			}
			nextCur := make(map[core.RatingKey]core.KindItem)
			for rk, it := range curItems {
				pr := core.NewItemRef(lib.PluginID, lib.KindKey, it.ParentID)
				parent, ok := parents[pr]
				if !ok || parent.LibraryID != rec.LibraryID {
					continue
				}
				refChain[rk] = append(refChain[rk], string(parent.Item.Ref))
				addProbe(string(parent.Item.Ref))
				if parent.Item.ParentID != "" {
					nextCur[rk] = parent.Item
				}
			}
			curItems = nextCur
		}
	}

	admitted, err := a.collections.MatchSharedPluginTokens(ctx, lib.CollectionID, lib.PluginID, lib.KindKey, probeRefs)
	if err != nil {
		return nil, err
	}
	for rk, chain := range refChain {
		for _, r := range chain {
			if admitted[r] {
				out[rk] = true
				break
			}
		}
	}
	return out, nil
}

func seenRefKeys(m map[core.ItemRef]bool) []core.ItemRef {
	out := make([]core.ItemRef, 0, len(m))
	for k, ok := range m {
		if ok {
			out = append(out, k)
		}
	}
	return out
}
