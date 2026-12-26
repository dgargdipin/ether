package experience

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// RowInteractionPolicy rechecks persisted impressions against current scope
// before recording personalization events.
type RowInteractionPolicy struct {
	Libraries            []Library
	LiveLibraries        func() []Library
	PluginLibraryAllowed func(context.Context, *core.User, core.LibraryID) bool
	ScopeLibrary         func(context.Context, *core.User, string) context.Context
	Visibility           Visibility
	Get                  func(context.Context, core.RatingKey) (*core.Title, error)
	// GetMany supplies the same stored catalogue titles used by AllowEntry.
	GetScopeTitles      func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	GetMany             func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	PluginTitlesAllowed func(context.Context, *core.User, []core.RatingKey) map[core.RatingKey]bool
	AllowEntry          func(context.Context, *core.User, string, string) bool
	// AllowTitles is AllowEntry for a batch of title entries, read at once.
	// It decides the keys it returns; AllowEntry checks any it leaves out.
	AllowTitles         func(context.Context, *core.User, []core.RatingKey) map[core.RatingKey]bool
	CollectionMembers   func(context.Context, *core.User, core.RatingKey, []core.NeutralEntryRef) bool
	Collections         core.Collections
	ChannelPermissions  func(context.Context, *core.User, []string) (map[string]bool, error)
	PlaylistExistsBatch func(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
	Impression          func(*core.User, core.NeutralImpression)
	EntryImpression     func(*core.User, core.NeutralImpression, core.NeutralEntryRef)
	DetailOpen          func(context.Context, *core.User, *core.Title)
}

// Detail collection rows are built under the detail-collection policy:
// franchise membership is shown without the discovery release and
// availability gates. Rechecks must use the same policy, or one gated
// member (unreleased, undated, or not yet available) rejects the whole row.
func detailCollectionImpression(imp *core.NeutralImpression) bool {
	return imp != nil && frontend.Placement(imp.Placement) == frontend.PlacementDetail && core.IsDetailCollectionRow(imp.RowID)
}

func (p RowInteractionPolicy) libraries() []Library {
	if p.LiveLibraries != nil {
		return p.LiveLibraries()
	}
	return p.Libraries
}

func (p RowInteractionPolicy) Allowed(ctx context.Context, u *core.User, subject ReceiptSubject) bool {
	imp := subject.Impression
	if imp == nil {
		return false
	}
	if cache, ok := ctx.Value(rowInteractionBatchKey{}).(map[*core.NeutralImpression]bool); ok {
		allowed, checked := cache[imp]
		if !checked {
			allowed = p.allowedImpression(ctx, u, imp)
			cache[imp] = allowed
		}
		if !allowed {
			return false
		}
	} else if !p.allowedImpression(ctx, u, imp) {
		return false
	}
	if subject.Kind == "row" {
		return true
	}
	_, ok := receiptEntry(subject)
	return ok
}

// This memo exists only during one issuance policy pass, fenced by the
// shared epoch. Every subject in a page references the same trusted impression;
// checking its full membership for each card otherwise costs N squared reads.
type rowInteractionBatchKey struct{}

type rowInteractionPrefetchKey struct{}
type rowInteractionPrefetch struct {
	viewer          *core.User
	cols            map[core.RatingKey]*core.Collection
	cards           map[core.RatingKey]*core.Collection
	cardsChecked    bool
	matched         map[core.RatingKey]bool
	want            map[core.RatingKey][]core.RatingKey
	checkedCols     map[core.RatingKey]bool
	channels        map[string]bool
	playlists       map[core.RatingKey]bool
	checkedPls      map[core.RatingKey]bool
	catalogueTitles map[string]map[core.RatingKey]bool
	pluginTitles    map[core.RatingKey]bool
	// entryTitles holds AllowTitles' decisions by the library view each
	// impression scopes its entries to ("" for none).
	entryTitles map[string]map[core.RatingKey]bool
}

// catalogueBatchView names the view the catalogue batch checks a title
// entry of imp under, and reports whether it checks it at all.
func catalogueBatchView(imp *core.NeutralImpression, key core.RatingKey) (string, bool) {
	if key.Allocated() {
		return "", false
	}
	switch frontend.Placement(imp.Placement) {
	case frontend.PlacementHome:
		return "", key.Kind() == core.KindMovie || key.Kind() == core.KindShow
	case frontend.PlacementLibrary:
		return imp.ViewID, imp.ViewID != "" && key.Kind() == core.KindShow
	}
	return "", false
}

// entryScopeView is the library view allowedImpression scopes an
// impression's entry checks to ("" for none).
func entryScopeView(imp *core.NeutralImpression) string {
	if frontend.Placement(imp.Placement) == frontend.PlacementLibrary {
		return imp.ViewID
	}
	return ""
}

// PrepareBatch runs at the start of one fenced IssueBatch pass to batch
// collection visibility/membership and playlist ownership checks across all
// subjects in the pass. It is never shared across retries or requests.
func (p RowInteractionPolicy) PrepareBatch(ctx context.Context, u *core.User, subjects []ReceiptSubject) context.Context {
	if u == nil || len(subjects) == 0 {
		return ctx
	}
	seenImp := map[*core.NeutralImpression]bool{}
	var colKeys, detailColKeys, plKeys, cardKeys, scopedKeys []core.RatingKey
	scoped := p.Visibility.PrepareTitleScope != nil && p.GetScopeTitles != nil && frontend.LibraryRestricted(u)
	var channelIDs []string
	titlesByView := map[string]map[core.RatingKey]bool{}
	entriesByView := map[string]map[core.RatingKey]bool{}
	pluginKeys := map[core.RatingKey]bool{}
	batchCatalogue := p.GetMany != nil && (p.Visibility.TitleScope == nil || p.Visibility.PrepareTitleScope != nil && !frontend.LibraryRestricted(u))
	checkedCols := map[core.RatingKey]bool{}
	want := map[core.RatingKey][]core.RatingKey{}
	checkedPls := map[core.RatingKey]bool{}
	addCol := func(k core.RatingKey) {
		if k != 0 && !checkedCols[k] {
			checkedCols[k] = true
			colKeys = append(colKeys, k)
		}
	}
	addDetailCol := func(k core.RatingKey) {
		if k != 0 && !checkedCols[k] {
			checkedCols[k] = true
			detailColKeys = append(detailColKeys, k)
		}
	}
	for _, subject := range subjects {
		imp := subject.Impression
		if imp == nil || seenImp[imp] {
			continue
		}
		seenImp[imp] = true
		if scoped && imp.Item != 0 {
			scopedKeys = append(scopedKeys, imp.Item)
		}
		if imp.Collection != 0 {
			if detailCollectionImpression(imp) {
				addDetailCol(imp.Collection)
			} else {
				addCol(imp.Collection)
			}
			if _, ok := want[imp.Collection]; !ok {
				if w, valid := rowViewMemberKeys(imp.Entries); valid {
					want[imp.Collection] = w
				}
			}
		}
		for _, entry := range imp.Entries {
			switch frontend.RowEntryKind(entry.Kind) {
			case frontend.RowEntryTitle:
				key, err := core.ParseRatingKey(entry.ID)
				if err != nil {
					continue
				}
				if scoped {
					scopedKeys = append(scopedKeys, key)
				}
				if entry.Watchlist || entry.DetailCollectionMember {
					continue
				}
				if p.PluginTitlesAllowed != nil && key.IsPluginKey() {
					pluginKeys[key] = true
					continue
				}
				if view, ok := catalogueBatchView(imp, key); batchCatalogue && ok {
					if titlesByView[view] == nil {
						titlesByView[view] = map[core.RatingKey]bool{}
					}
					titlesByView[view][key] = true
				} else if p.AllowTitles != nil {
					// Every other title entry is checked by AllowEntry; the
					// page reads those checks together instead of one by one.
					view := entryScopeView(imp)
					if entriesByView[view] == nil {
						entriesByView[view] = map[core.RatingKey]bool{}
					}
					entriesByView[view][key] = true
				}
			case frontend.RowEntryCollection:
				if k, err := core.ParseRatingKey(entry.ID); err == nil {
					cardKeys = append(cardKeys, k)
				}
			case frontend.RowEntryLiveChannel:
				channelIDs = append(channelIDs, entry.ID)
			case frontend.RowEntryPlaylist:
				if k, err := core.ParseRatingKey(entry.ID); err == nil && !checkedPls[k] {
					checkedPls[k] = true
					plKeys = append(plKeys, k)
				}
			}
		}
	}
	evidence, prepareEvidence := p.Visibility.Policy.(frontend.VisibilityEvidencePreparer)
	prepareEvidence = prepareEvidence && p.GetScopeTitles != nil && len(entriesByView) > 1
	prefetchKeys := scopedKeys
	if prepareEvidence && !scoped {
		for _, keys := range entriesByView {
			for key := range keys {
				prefetchKeys = append(prefetchKeys, key)
			}
		}
	}
	if len(prefetchKeys) > 0 {
		titles, _ := p.GetScopeTitles(core.WithCatalogViewer(ctx, u), prefetchKeys)
		items := make([]core.Title, 0, len(titles))
		for _, title := range titles {
			items = append(items, title)
		}
		if scoped {
			ctx = p.Visibility.PrepareTitleScope(ctx, u, items)
		}
		if prepareEvidence {
			// Each view uses the page's title evidence and checks membership
			// using its own library scope.
			ctx = evidence.PrepareVisibilityEvidence(ctx, u, items)
		}
	}
	pf := rowInteractionPrefetch{viewer: u}
	if len(pluginKeys) > 0 {
		keys := make([]core.RatingKey, 0, len(pluginKeys))
		for key := range pluginKeys {
			keys = append(keys, key)
		}
		pf.pluginTitles = p.PluginTitlesAllowed(ctx, u, keys)
	}
	if len(titlesByView) > 0 {
		pf.catalogueTitles = make(map[string]map[core.RatingKey]bool, len(titlesByView))
		for view, keys := range titlesByView {
			if view != "" {
				id, err := strconv.Atoi(view)
				if err != nil || !SectionAllowed(u, id) {
					continue
				}
			}
			pf.catalogueTitles[view] = p.prepareCatalogueTitles(ctx, u, view, keys)
		}
	}
	if len(entriesByView) > 0 {
		pf.entryTitles = make(map[string]map[core.RatingKey]bool, len(entriesByView))
		for view, keys := range entriesByView {
			scoped := ctx
			if view != "" && p.ScopeLibrary != nil {
				scoped = p.ScopeLibrary(ctx, u, view)
			}
			list := make([]core.RatingKey, 0, len(keys))
			for key := range keys {
				list = append(list, key)
			}
			pf.entryTitles[view] = p.AllowTitles(scoped, u, list)
		}
	}
	if p.ChannelPermissions != nil && len(channelIDs) > 0 {
		pf.channels, _ = p.ChannelPermissions(ctx, u, channelIDs)
	}
	if checker, ok := p.Collections.(collectionCardHeaders); ok {
		if len(cardKeys) > 0 {
			pf.cards, _ = checker.CollectionCardHeaders(ctx, u, cardKeys)
			pf.cardsChecked = true
		}
	} else {
		for _, key := range cardKeys {
			addCol(key)
		}
	}
	if checker, ok := p.Collections.(RowViewCollectionBatchChecker); ok && len(colKeys)+len(detailColKeys) > 0 {
		cols := make(map[core.RatingKey]*core.Collection, len(colKeys)+len(detailColKeys))
		matched := make(map[core.RatingKey]bool, len(colKeys)+len(detailColKeys))
		checked := true
		for _, batch := range []struct {
			ctx  context.Context
			keys []core.RatingKey
		}{{ctx, colKeys}, {core.WithDetailCollectionPolicy(ctx), detailColKeys}} {
			if len(batch.keys) == 0 {
				continue
			}
			c, m, err := checker.CheckMembersBatch(batch.ctx, u, batch.keys, want, rowViewMemberScanLimit)
			if err != nil {
				checked = false
				break
			}
			for k, v := range c {
				cols[k] = v
			}
			for k, v := range m {
				matched[k] = v
			}
		}
		if checked {
			pf.cols = cols
			pf.matched = matched
			pf.want = want
			pf.checkedCols = checkedCols
		}
	}
	if p.PlaylistExistsBatch != nil && len(plKeys) > 0 {
		if pls, err := p.PlaylistExistsBatch(ctx, u.ID, plKeys); err == nil {
			pf.playlists = pls
			pf.checkedPls = checkedPls
		}
	}
	if pf.checkedCols == nil && pf.checkedPls == nil && pf.channels == nil && !pf.cardsChecked && len(pf.catalogueTitles) == 0 && len(pf.pluginTitles) == 0 && len(pf.entryTitles) == 0 {
		return ctx
	}
	return context.WithValue(ctx, rowInteractionPrefetchKey{}, pf)
}

// Issuing a page's receipts still applies the current visibility policy.
// Check canonical titles under the same placement and batch their availability.
func (p RowInteractionPolicy) prepareCatalogueTitles(ctx context.Context, u *core.User, view string, keys map[core.RatingKey]bool) map[core.RatingKey]bool {
	ctx = core.WithCatalogViewer(ctx, u)
	if view != "" && p.ScopeLibrary != nil {
		ctx = p.ScopeLibrary(ctx, u, view)
	}
	list := make([]core.RatingKey, 0, len(keys))
	for key := range keys {
		list = append(list, key)
	}
	titles, err := p.GetMany(ctx, list)
	if err != nil {
		return nil
	}
	movies := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if t.Type == core.TypeMovie {
			movies = append(movies, t)
		}
	}
	ctx = p.Visibility.PrepareLocalMovies(ctx, u, movies)
	var eligible []core.Title
	result := make(map[core.RatingKey]bool, len(titles))
	for _, key := range list {
		t, ok := titles[key]
		if ok && t.Key == key && (t.Type == core.TypeShow || t.Type == core.TypeMovie) && t.ShowKey == 0 {
			result[key] = false
			if p.Visibility.Playable(ctx, u, &t) {
				eligible = append(eligible, t)
			}
		}
	}
	for _, t := range p.Visibility.Available(ctx, u, eligible) {
		result[t.Key] = true
	}
	return result
}

func (p RowInteractionPolicy) allowedImpression(ctx context.Context, u *core.User, imp *core.NeutralImpression) bool {
	if len(imp.Entries) == 0 || imp.Kind == "" {
		return false
	}
	pf, hasPF := ctx.Value(rowInteractionPrefetchKey{}).(rowInteractionPrefetch)
	if hasPF && pf.viewer != u {
		hasPF = false
	}
	if imp.Collection != 0 {
		checked := false
		if hasPF && pf.checkedCols[imp.Collection] {
			if want, valid := rowViewMemberKeys(imp.Entries); valid {
				if preWant, ok := pf.want[imp.Collection]; ok && slices.Equal(preWant, want) {
					c := pf.cols[imp.Collection]
					if c == nil || !pf.matched[imp.Collection] || !p.Visibility.CollectionAllowed(u, c) {
						return false
					}
					checked = true
				}
			}
		}
		if !checked {
			checkCtx := ctx
			if detailCollectionImpression(imp) {
				checkCtx = core.WithDetailCollectionPolicy(ctx)
			}
			if !p.AllowEntry(checkCtx, u, string(frontend.RowEntryCollection), imp.Collection.String()) {
				return false
			}
			if !p.CollectionMembers(checkCtx, u, imp.Collection, imp.Entries) {
				return false
			}
		}
	}
	switch frontend.Placement(imp.Placement) {
	case frontend.PlacementHome:
	case frontend.PlacementLibrary:
		id, err := strconv.Atoi(imp.ViewID)
		valid := false
		for _, lib := range p.libraries() {
			if lib.ID == id {
				valid = true
				break
			}
		}
		if err != nil || !SectionAllowed(u, id) {
			return false
		}
		if !valid && (p.PluginLibraryAllowed == nil || !p.PluginLibraryAllowed(ctx, u, core.LibraryID(id))) {
			return false
		}
		if p.ScopeLibrary != nil {
			ctx = p.ScopeLibrary(ctx, u, imp.ViewID)
		}
	case frontend.PlacementDetail:
		if imp.Item == 0 {
			return false
		}
		t, err := p.Get(core.WithCatalogViewer(ctx, u), imp.Item)
		if err != nil || !p.Visibility.Visible(ctx, u, t) {
			return false
		}
	default:
		return false
	}
	for _, entry := range imp.Entries {
		if entry.Kind == string(frontend.RowEntryTitle) && entry.DetailCollectionMember && p.Get != nil {
			key, err := core.ParseRatingKey(entry.ID)
			if err != nil {
				return false
			}
			policyCtx := core.WithDetailCollectionPolicy(core.WithCatalogViewer(ctx, u))
			title, err := p.Get(policyCtx, key)
			if err != nil || title == nil || title.Key != key || !p.Visibility.Playable(policyCtx, u, title) {
				return false
			}
			continue
		}
		if entry.Kind == string(frontend.RowEntryTitle) && entry.Watchlist {
			key, err := core.ParseRatingKey(entry.ID)
			if err != nil {
				return false
			}
			title, err := p.Get(core.WithCatalogViewer(ctx, u), key)
			if err != nil || title == nil || title.Key != key || !p.Visibility.RowTitle(ctx, u, title, entry.Watchlist) {
				return false
			}
			continue
		}
		if entry.Kind == string(frontend.RowEntryCollection) {
			if checker, ok := p.Collections.(collectionCardHeaders); ok {
				key, err := core.ParseRatingKey(entry.ID)
				if err != nil {
					return false
				}
				var card *core.Collection
				if hasPF && pf.cardsChecked {
					card = pf.cards[key]
				} else {
					card = readCollectionCard(ctx, checker, u, key)
				}
				if card == nil || !p.Visibility.CollectionAllowed(u, card) {
					return false
				}
				continue
			}
		}
		if hasPF {
			switch frontend.RowEntryKind(entry.Kind) {
			case frontend.RowEntryTitle:
				if k, err := core.ParseRatingKey(entry.ID); err == nil {
					allowed, checked := pf.pluginTitles[k]
					if !checked {
						switch frontend.Placement(imp.Placement) {
						case frontend.PlacementHome:
							allowed, checked = pf.catalogueTitles[""][k]
						case frontend.PlacementLibrary:
							allowed, checked = pf.catalogueTitles[imp.ViewID][k]
						}
					}
					if !checked {
						allowed, checked = pf.entryTitles[entryScopeView(imp)][k]
					}
					if checked {
						if !allowed {
							return false
						}
						continue
					}
				}
			case frontend.RowEntryLiveChannel:
				if pf.channels != nil {
					if !pf.channels[entry.ID] {
						return false
					}
					continue
				}
			case frontend.RowEntryPlaylist:
				if k, err := core.ParseRatingKey(entry.ID); err == nil && pf.checkedPls[k] {
					if !pf.playlists[k] {
						return false
					}
					continue
				}
			case frontend.RowEntryCollection:
				if k, err := core.ParseRatingKey(entry.ID); err == nil && pf.checkedCols[k] {
					c := pf.cols[k]
					if c == nil || !p.Visibility.CollectionAllowed(u, c) {
						return false
					}
					continue
				}
			}
		}
		if !p.AllowEntry(ctx, u, entry.Kind, entry.ID) {
			return false
		}
	}
	return true
}

// AllowedAction distinguishes a row exposure from one actually visible entry.
// An entry's own receipt carries its scope even when the card is shown outside
// the source row. Reporting the row is a separate action.
func (p RowInteractionPolicy) AllowedAction(subject ReceiptSubject, kind frontend.RowInteractionKind) bool {
	if subject.Impression == nil {
		return false
	}
	if subject.Kind == "row" {
		return kind == frontend.RowPlay || (kind == frontend.RowImpression && p.Impression != nil)
	}
	if _, ok := receiptEntry(subject); !ok {
		return false
	}
	switch kind {
	case frontend.RowImpression:
		return p.EntryImpression != nil
	case frontend.RowClick, frontend.RowPlay:
		return true
	}
	return false
}

func receiptEntry(subject ReceiptSubject) (core.NeutralEntryRef, bool) {
	if subject.Impression != nil {
		for _, entry := range subject.Impression.Entries {
			if subject.Kind == entry.Kind && subject.ID == subject.Impression.RowID+"/"+entry.Kind+"/"+entry.ID {
				return entry, true
			}
		}
	}
	return core.NeutralEntryRef{}, false
}

func (p RowInteractionPolicy) Record(ctx context.Context, u *core.User, subject ReceiptSubject, kind frontend.RowInteractionKind) error {
	// The playback watch event already supplies the play reward. A row play
	// receipt acknowledges its validated attribution without counting another
	// impression (which would inflate the number of times this shelf was seen).
	if kind == frontend.RowPlay && subject.Impression != nil && (subject.Kind == "row" || p.AllowedAction(subject, kind)) {
		return nil
	}
	if kind == frontend.RowImpression && subject.Impression != nil {
		if subject.Kind == "row" && p.Impression != nil {
			p.Impression(u, *subject.Impression)
			return nil
		}
		if entry, ok := receiptEntry(subject); ok && p.EntryImpression != nil {
			p.EntryImpression(u, *subject.Impression, entry)
			return nil
		}
		return ErrReceipt
	}
	if kind == frontend.RowClick && subject.Kind == string(frontend.RowEntryTitle) {
		entry, ok := receiptEntry(subject)
		if !ok {
			return ErrReceipt
		}
		key, err := core.ParseRatingKey(entry.ID)
		if err != nil {
			return err
		}
		title, err := p.Get(core.WithCatalogViewer(ctx, u), key)
		if err != nil || !p.Visibility.Visible(ctx, u, title) {
			return ErrReceipt
		}
		p.DetailOpen(ctx, u, title)
		return nil
	}
	// Non-title destinations have no title-detail reward. Their validated
	// selection still remains deduplicated in the receipt action ledger.
	if kind == frontend.RowClick && subject.Kind != "row" {
		if _, ok := receiptEntry(subject); ok {
			return nil
		}
	}
	return errors.New("experience: unsupported row interaction")
}
