package personalize

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const etherCollectionPrefix = "ether-row-"
const etherSourcePrefix = "ether-row:"

type etherCollections interface {
	RegisterEtherRow(core.RowSourceInfo, func(context.Context, *core.User, core.RowSource, string, core.CollectionSpec) ([][]core.Title, error)) error
	EnsureEtherRow(context.Context, string, string, core.CollectionSource, string, string) error
	EtherRowSpec(context.Context, string) *core.CollectionSpec
	FilterEtherRow(context.Context, core.CollectionSpec, *core.User, time.Time, []core.Title) ([]core.Title, error)
}

// etherRowSnapshots batches EnsureEtherRow's reads (collections
// WithEtherRowSnapshot).
type etherRowSnapshots interface {
	WithEtherRowSnapshot(context.Context) context.Context
}

func withEtherRowSnapshot(ctx context.Context, cs etherCollections) context.Context {
	if snap, ok := cs.(etherRowSnapshots); ok {
		return snap.WithEtherRowSnapshot(ctx)
	}
	return ctx
}

type rawEtherRowsKey struct{}

func editableEtherSource(kind string) bool {
	if core.IsLiveHomeSource(kind) {
		return false
	}
	switch kind {
	case core.RowSourceSeasonal, SourceSurface, SourceCollection, SourceCollectionCards, KindPickedByEther, KindLive, KindPlaylists, KindLibraryPlaylists:
		return false
	}
	return !strings.HasPrefix(kind, "surface:")
}

func etherRowCollectionID(kind string) string {
	if strings.ContainsAny(kind, ":/") {
		sum := sha256.Sum256([]byte(kind))
		return fmt.Sprintf("%splugin-%x", etherCollectionPrefix, sum[:12])
	}
	return etherCollectionPrefix + kind
}

// InitializeEtherCollections installs the shipped title sources before the
// console registers their descriptors.
func (e *Engine) InitializeEtherCollections(ctx context.Context) error {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return nil
	}
	// One read of the saved rows; an unchanged row writes nothing.
	ctx = withEtherRowSnapshot(ctx, cs)
	for _, info := range e.SourceInfos() {
		if err := e.registerEtherCollection(ctx, info); err != nil {
			return err
		}
	}
	return nil
}

// MigrateEtherRowOptions runs once the built-in and plugin sources are
// available. Row, placement and viewer override IDs stay the same.
func (e *Engine) MigrateEtherRowOptions(ctx context.Context) error {
	if _, ok := e.opts.Collections.(etherCollections); !ok {
		return nil
	}
	if err := e.EnsurePluginShelfCollections(ctx); err != nil {
		return err
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.Lock()
	pages := maps.Clone(e.pages)
	e.mu.Unlock()
	for _, p := range pages {
		p, split := splitAvailabilityRows(clonePage(p))
		changed, err := e.bindEtherCollections(ctx, &p)
		if err != nil {
			return err
		}
		if !changed && !split {
			continue
		}
		p.NormalizePins()
		p.Revision++
		if err := e.store.savePage(ctx, p); err != nil {
			return err
		}
		e.mu.Lock()
		e.pages[p.Key] = p
		e.layoutVer++
		e.mu.Unlock()
	}
	return nil
}

func (e *Engine) registerEtherCollection(ctx context.Context, info core.RowSourceInfo) error {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || !editableEtherSource(info.Kind) {
		return nil
	}
	if err := cs.RegisterEtherRow(info, e.rawEtherTitles); err != nil {
		return err
	}
	params := map[string]string{}
	for _, p := range info.Params {
		if !p.Required {
			continue
		}
		if p.Default != "" {
			params[p.Key] = p.Default
		} else if len(p.Choices) > 0 {
			params[p.Key] = p.Choices[0].Value
		} else {
			return nil // shelves get one collection for each declared shelf
		}
	}
	return cs.EnsureEtherRow(ctx, etherRowCollectionID(info.Kind), info.Title, core.CollectionSource{Kind: etherSourcePrefix + info.Kind, Params: params}, info.Description, "")
}

func etherVariantID(kind string, params map[string]string) string {
	raw, _ := json.Marshal(params) // string maps always marshal
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s--%x", etherRowCollectionID(kind), sum[:12])
}

func etherCollectionForSource(src core.RowSource) string {
	if src.CollectionID != "" {
		return src.CollectionID
	}
	if src.Kind == SourceShelf && src.Param("shelf", "") != "" {
		return etherVariantID(src.Kind, map[string]string{"shelf": src.Params["shelf"]})
	}
	return etherRowCollectionID(src.Kind)
}

func shelfCollectionID(plugin, shelf string) string {
	params := map[string]string{"shelf": shelf}
	if plugin != "" {
		params["plugin"] = plugin
	}
	return etherVariantID(SourceShelf, params)
}

// EnsurePluginShelfCollections updates generated collections for declared shelves.
func (e *Engine) EnsurePluginShelfCollections(ctx context.Context) error {

	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return nil
	}
	snapshot := false
	for _, lib := range e.pageLibraries(ctx) {
		if lib.PluginID == "" {
			continue
		}
		for _, shelf := range lib.Shelves {
			if !snapshot {
				// One read of the saved rows; an unchanged shelf writes nothing.
				ctx, snapshot = withEtherRowSnapshot(ctx, cs), true
			}
			id := shelfCollectionID(lib.PluginID, shelf.Value)
			src := core.CollectionSource{Kind: etherSourcePrefix + SourceShelf, List: lib.PluginID, Params: map[string]string{"shelf": shelf.Value}}
			if err := cs.EnsureEtherRow(ctx, id, shelf.Label, src, "", shelfCollectionID("", shelf.Value)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) shelfPlugin(ctx context.Context, key core.PageKey, libs []core.LibraryID, shelf string) string {
	if id, _, ok := key.Library(); ok {
		libs = []core.LibraryID{id}
	}
	libraries, _ := reqmemo.Do(ctx, "ether-shelf-libraries", func() ([]core.PageLibrary, error) {
		return e.pageLibraries(ctx), nil
	})
	for _, lib := range libraries {
		if (len(libs) == 0 || slices.Contains(libs, lib.ID)) &&
			slices.ContainsFunc(lib.Shelves, func(p core.ParamOption) bool { return p.Value == shelf }) {
			return lib.PluginID
		}
	}
	return ""
}

func (e *Engine) bindEtherCollections(ctx context.Context, p *core.RowPage) (bool, error) {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return false, nil
	}
	var changed bool
	for i := range p.Rows {
		src := &p.Rows[i].Source
		if src.Kind == SourceShelf {
			shelf := src.Params["shelf"]
			plugin := e.shelfPlugin(ctx, p.Key, p.Rows[i].Scope.Libraries, shelf)
			if src.CollectionID == shelfCollectionID("", shelf) {
				src.CollectionID = ""
				changed = true
			}
			if plugin != "" {
				id := shelfCollectionID(plugin, shelf)
				if src.CollectionID != id && cs.EtherRowSpec(ctx, id) != nil {
					src.CollectionID = id
					changed = true
				}
			}
			continue
		}
		info, known := e.sourceInfo(src.Kind)
		if !known || !editableEtherSource(src.Kind) {
			if src.CollectionID != "" && known {
				return false, &ValidationError{Problems: []Problem{{"source.collectionId", "This row does not use an Ether collection"}}}
			}
			continue
		}
		if src.CollectionID != "" {
			sp := cs.EtherRowSpec(ctx, src.CollectionID)
			if sp == nil && strings.HasPrefix(src.Kind, "plugin:") &&
				strings.HasPrefix(src.CollectionID, etherRowCollectionID(src.Kind)+"--") {
				// An uninstalled plugin's generated variants were removed.
				// A reinstalled plugin can fill the saved row with its defaults.
				src.CollectionID = ""
				changed = true
			} else {
				if sp == nil || len(sp.Sources) != 1 || sp.Sources[0].Kind != etherSourcePrefix+src.Kind {
					return false, &ValidationError{Problems: []Problem{{"source.collectionId", "Choose a collection for this row type"}}}
				}
				continue
			}
		}
		bound, err := bindEtherVariant(ctx, cs, src, info, false, false)
		if err != nil {
			return false, err
		}
		changed = changed || bound
	}
	return changed, nil
}

// rebindEtherOptionEdits handles edits submitted with an existing collection
// ID. A page read from storage and a hydrated editor document can both carry
// copies of collection options. Only an edit should select a different variant.
func (e *Engine) rebindEtherOptionEdits(ctx context.Context, p *core.RowPage, previous core.RowPage, preview bool) error {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	oldSources := make(map[string]core.RowSource, len(previous.Rows))
	for _, row := range previous.Rows {
		oldSources[row.ID] = row.Source
	}
	for i := range p.Rows {
		src := &p.Rows[i].Source
		if src.CollectionID == "" || !editableEtherSource(src.Kind) {
			continue
		}
		info, known := e.sourceInfo(src.Kind)
		sp := cs.EtherRowSpec(ctx, src.CollectionID)
		if !known || sp == nil || len(sp.Sources) != 1 || sp.Sources[0].Kind != etherSourcePrefix+src.Kind {
			continue
		}
		old := oldSources[p.Rows[i].ID]
		sameBinding := old.Kind == src.Kind && old.CollectionID == src.CollectionID
		if sameBinding && maps.Equal(src.Params, old.Params) {
			continue
		}
		effective := info.WithRequiredParamDefaults(sp.Sources[0].Params)
		params := make(map[string]string, len(effective))
		maps.Copy(params, effective)
		for key, value := range src.Params {
			params[key] = value
		}
		if sameBinding {
			for _, param := range info.Params {
				if _, supplied := src.Params[param.Key]; !supplied && !param.Required && old.Params[param.Key] != "" {
					delete(params, param.Key)
				}
			}
		}
		count := ""
		if rowCountOption(info) {
			// The number of rows is a layout choice. Older variants may
			// still carry the count, which remains the fallback.
			count = src.Param("count", effective["count"])
			delete(params, "count")
			effective = maps.Clone(effective)
			delete(effective, "count")
		}
		if maps.Equal(params, effective) {
			continue
		}
		if err := info.ValidateParams(params); err != nil {
			return &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].source", i), err.Error()}}}
		}
		if src.Kind == SourceShelf {
			src.Params = params
			src.CollectionID = ""
			plugin := e.shelfPlugin(ctx, p.Key, p.Rows[i].Scope.Libraries, params["shelf"])
			if id := shelfCollectionID(plugin, params["shelf"]); plugin != "" && cs.EtherRowSpec(ctx, id) != nil {
				src.CollectionID = id
			}
			continue
		}
		if count != "" {
			params["count"] = count
		}
		src.Params = params
		if _, err := bindEtherVariant(ctx, cs, src, info, true, preview); err != nil {
			return err
		}
	}
	return nil
}

func rowCountOption(info core.RowSourceInfo) bool {
	return !strings.HasPrefix(info.Kind, "plugin:") && slices.ContainsFunc(info.Params, func(p core.RowParam) bool {
		return p.Key == "count"
	})
}

// bindEtherVariant gives previews and saves the same variant ID. A preview
// can use the submitted options directly when that variant does not yet exist.
func bindEtherVariant(ctx context.Context, cs etherCollections, src *core.RowSource, info core.RowSourceInfo, force, preview bool) (bool, error) {
	params := map[string]string{}
	var variants []string
	for _, p := range info.Params {
		v := src.Params[p.Key]
		if v == "" || v == p.Default || p.Key == "count" && rowCountOption(info) {
			continue
		}
		params[p.Key] = v
		label := v
		for _, c := range p.Choices {
			if c.Value == v {
				label = c.Label
				break
			}
		}
		variants = append(variants, label)
	}
	if len(params) == 0 && !force {
		return false, nil
	}
	id := etherVariantID(src.Kind, params)
	params = info.WithRequiredParamDefaults(params)
	if err := info.ValidateParams(params); err != nil {
		return false, &ValidationError{Problems: []Problem{{"rows.source", err.Error()}}}
	}
	if preview {
		src.CollectionID = id
		return true, nil
	}
	title := info.Title
	if len(variants) > 0 {
		title += " · " + strings.Join(variants, " · ")
	}
	if err := cs.EnsureEtherRow(ctx, id, title, core.CollectionSource{Kind: etherSourcePrefix + src.Kind, Params: params}, info.Description, ""); err != nil {
		return false, err
	}
	rowParams := map[string]string{}
	for _, param := range info.Params {
		if param.Required {
			rowParams[param.Key] = params[param.Key]
		}
	}
	if rowCountOption(info) && src.Params["count"] != "" {
		rowParams["count"] = src.Params["count"]
	}
	src.CollectionID, src.Params = id, rowParams
	return true, nil
}

func (e *Engine) resolveEtherOptions(ctx context.Context, p core.RowPage) core.RowPage {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || ctx.Value(rawEtherRowsKey{}) != nil {
		return p
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	p.Rows = slices.Clone(p.Rows)
	for i := range p.Rows {
		src := &p.Rows[i].Source
		if !editableEtherSource(src.Kind) {
			continue
		}
		sp := cs.EtherRowSpec(ctx, etherCollectionForSource(*src))
		if sp == nil || len(sp.Sources) != 1 || sp.Sources[0].Kind != etherSourcePrefix+src.Kind {
			continue
		}
		if len(sp.Sources[0].Params) > 0 || src.CollectionID != "" {
			info, _ := e.sourceInfo(src.Kind)
			params := make(map[string]string, len(sp.Sources[0].Params))
			maps.Copy(params, sp.Sources[0].Params)
			if src.CollectionID != "" {
				// Bound rows take their options from the collection. Older
				// variants may have omitted a required default.
				params = info.WithRequiredParamDefaults(params)
				if rowCountOption(info) && src.Params["count"] != "" {
					params["count"] = src.Params["count"]
				}
			} else {
				for _, param := range info.Params {
					if value := src.Params[param.Key]; value != "" && value != param.Default {
						params[param.Key] = value
					}
				}
			}
			src.Params = params
		}
	}
	return p
}

// rawEtherTitles runs the normal row producers against a one-row draft. A
// context marker prevents the draft from applying its own saved collection.
func (e *Engine) rawEtherTitles(ctx context.Context, viewer *core.User, src core.RowSource, plugin string, spec core.CollectionSpec) ([][]core.Title, error) {
	ctx = context.WithValue(ctx, rawEtherRowsKey{}, &spec)
	if src.Kind == KindFeaturedBanner {
		src.Kind = KindTrending
	}
	if viewer == nil {
		viewer = &core.User{}
	}
	key := core.PageHome
	if src.Kind == SourceShelf {
		shelf := src.Params["shelf"]
		for _, lib := range e.pageLibraries(ctx) {
			if (plugin != "" && lib.PluginID != plugin) || !slices.ContainsFunc(lib.Shelves, func(p core.ParamOption) bool { return p.Value == shelf }) {
				continue
			}
			if tab := lib.ShelfTabs[shelf]; tab != "" {
				key = core.LibraryPage(lib.ID, tab)
			} else {
				key = e.pageKeyFor(ctx, "library:"+strconv.Itoa(int(lib.ID)))
			}
			break
		}
	}
	row := core.Row{
		ID: stableRowID(key, src.Kind), Source: src,
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1},
	}
	if src.Kind == KindWatchlist && e.opts.WatchlistHubs != nil {
		if viewer.ID <= 0 {
			return nil, nil
		}
		if e.opts.UserPolicy != nil {
			viewer = e.opts.UserPolicy(viewer)
		}
		hubs, err := e.opts.WatchlistHubs(ctx, viewer, []core.Row{row}, 200)
		if err != nil {
			return nil, err
		}
		now := e.now().In(e.loc)
		var out [][]core.Title
		for _, hub := range hubs {
			items := hub.Items
			if allowed := e.policyFor(ctx, viewer, items); allowed != nil {
				filtered := make([]core.Title, 0, len(items))
				for _, title := range items {
					if allowed(&title) {
						filtered = append(filtered, title)
					}
				}
				items = filtered
			}
			if len(items) == 0 {
				continue
			}
			if cs, ok := e.opts.Collections.(etherCollections); ok {
				items, err = cs.FilterEtherRow(ctx, spec, viewer, now, items)
				if err != nil {
					return nil, err
				}
			}
			if len(items) > 0 {
				out = append(out, items)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}
	draft := core.RowPage{Key: key, Rows: []core.Row{row}}
	hc := core.HubContext{Device: core.DeviceWeb, Now: e.now().In(e.loc)}
	hc.Daypart, hc.Weekend = core.DaypartAt(hc.Now), core.IsWeekend(hc.Now)
	rows, err := e.previewRows(withDraftPage(ctx, draft), viewer, hc, key, 200)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out [][]core.Title
	for _, r := range rows {
		if r.Hidden || len(r.Items) == 0 || src.Kind == KindTop10Today && r.Kind != src.Kind {
			continue
		}
		items := r.Items
		if cs, ok := e.opts.Collections.(etherCollections); ok && !r.Hub.CollectionEdited {
			items, err = cs.FilterEtherRow(ctx, spec, viewer, hc.Now, items)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, items)
	}
	return out, nil
}

// editedEtherSpec finds the configured collection for a specific generated
// shelf. A plain built-in has the same pipeline as Ether's original row.
func (e *Engine) editedEtherSpec(ctx context.Context, cs etherCollections, pl *pagePlan, row core.HomeRow) *core.CollectionSpec {
	kind, shelf := sourceOf(row.HubID, row.Kind)
	src := core.RowSource{Kind: kind}
	if p := pl.match(row); p != nil && p.row != nil {
		src = p.row.Source
	}
	if !editableEtherSource(src.Kind) {
		return nil
	}
	id := etherCollectionForSource(src)
	if src.Kind == SourceShelf {
		shelf = src.Param("shelf", shelf)
		library := row.Library
		if library == 0 {
			view, _, _ := strings.Cut(strings.TrimPrefix(row.HubID, "plugin:"), ":")
			id, _ := strconv.ParseInt(view, 10, 64)
			library = core.LibraryID(id)
		}
		var libraries []core.LibraryID
		if library != 0 {
			libraries = []core.LibraryID{library}
		}
		id = shelfCollectionID(e.shelfPlugin(ctx, pl.page.Key, libraries, shelf), shelf)
	}
	sp := cs.EtherRowSpec(ctx, id)
	if sp == nil || sp.HasUnrestrictedRowContent() && len(sp.Rules)+len(sp.Exclude)+len(sp.ExcludeKeys) == 0 && sp.Sort == "source" && sp.Limit == 0 &&
		sp.Rotate == nil {
		return nil
	}
	out := *sp
	out.ID = id
	return &out
}

func (e *Engine) applyEtherCollections(ctx context.Context, pl *pagePlan, user *core.User, hc core.HubContext, rows []core.HomeRow) []core.HomeRow {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || ctx.Value(rawEtherRowsKey{}) != nil {
		return rows
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	for i := range rows {
		r := &rows[i]
		if len(r.Items) == 0 || r.Hub.CollectionEdited {
			continue
		}
		sp := e.editedEtherSpec(ctx, cs, pl, *r)
		if sp == nil {
			continue
		}
		items, err := cs.FilterEtherRow(ctx, *sp, user, hc.Now, r.Items)
		if err != nil {
			e.log.Warn("recommendations: could not evaluate row collection", "id", sp.ID, "err", err)
			items = nil
		}
		r.Items, r.Hub.Items, r.Hub.Backfill = items, items, nil
		r.Hub.ItemCount = len(items)
		r.Hub.CollectionEdited = true
		r.Hub.More = false
	}
	return rows
}

// etherCandidateFilters only resolves specs for the candidate rows that
// already exist. A nil result leaves the normal assembly and memo untouched.
func (e *Engine) etherCandidateFilters(ctx context.Context, a *assembly, rows ...[]*candRow) map[string]*core.CollectionSpec {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return nil
	}
	if spec, raw := ctx.Value(rawEtherRowsKey{}).(*core.CollectionSpec); raw {
		// A studio draft starts with the whole chart so Contains, sort and
		// limit are applied in the same order as on the live page.
		if len(spec.Sources) == 1 && spec.Sources[0].Kind == etherSourcePrefix+KindTop10Today {
			for _, group := range rows {
				for _, c := range group {
					if c.kind == KindTop10Today {
						return map[string]*core.CollectionSpec{a.hubID(c): spec}
					}
				}
			}
		}
		return nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	var out map[string]*core.CollectionSpec
	for _, group := range rows {
		for _, c := range group {
			id := a.hubID(c)
			sp := e.editedEtherSpec(ctx, cs, a.plan, core.HomeRow{HubID: id, Kind: c.kind})
			if sp != nil {
				if out == nil {
					out = map[string]*core.CollectionSpec{}
				}
				out[id] = sp
			}
		}
	}
	return out
}

func (e *Engine) filterEtherCandidates(ctx context.Context, sp *core.CollectionSpec, user *core.User, hc core.HubContext, ordered []candItem) []candItem {
	cs := e.opts.Collections.(etherCollections)
	if len(ordered) == 0 {
		return ordered
	}
	titles := make([]core.Title, len(ordered))
	byKey := make(map[core.RatingKey]candItem, len(ordered))
	for i, item := range ordered {
		titles[i] = item.t
		byKey[item.t.Key] = item
	}
	items, err := cs.FilterEtherRow(ctx, *sp, user, hc.Now, titles)
	if err != nil {
		e.log.Warn("recommendations: could not evaluate row collection", "id", sp.ID, "err", err)
		return nil
	}
	out := make([]candItem, 0, len(items))
	for _, item := range items {
		out = append(out, byKey[item.Key])
	}
	return out
}

// ApplyEtherHubCollection filters Plex's already scoped hub before it creates
// the paging snapshot. Hub identity and wire metadata stay with the producer.
func (e *Engine) ApplyEtherHubCollection(ctx context.Context, user *core.User, hc core.HubContext, hub core.Hub) core.Hub {
	if len(hub.Items) == 0 || hub.CollectionEdited {
		return hub
	}
	pl, row := e.etherHubCollectionRow(ctx, user, hc, hub)
	return e.applyEtherCollections(ctx, pl, user, hc, []core.HomeRow{row})[0].Hub
}

// HasEtherHubCollectionEdit lets a bounded producer select a page when the
// configured collection leaves the source row intact.
func (e *Engine) HasEtherHubCollectionEdit(ctx context.Context, user *core.User, hc core.HubContext, hub core.Hub) bool {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || ctx.Value(rawEtherRowsKey{}) != nil || hub.CollectionEdited {
		return false
	}
	pl, row := e.etherHubCollectionRow(ctx, user, hc, hub)
	return e.editedEtherSpec(ctx, cs, pl, row) != nil
}

func (e *Engine) etherHubCollectionRow(ctx context.Context, user *core.User, hc core.HubContext, hub core.Hub) (*pagePlan, core.HomeRow) {
	section := e.pageSection("", hc.SectionID)
	if hc.SectionID != 0 && !hc.HomeScoped {
		section = fmt.Sprintf("library:%d", hc.SectionID)
	}
	pl := e.planFor(ctx, userID(user), section)
	row := rowsFromHubs([]core.Hub{hub})[0]
	e.hubMu.RLock()
	kind := e.hubKinds[hub.ID]
	e.hubMu.RUnlock()
	if kind != "" {
		row.Kind = kind
	}
	return pl, row
}

var _ core.HomeCollectionSource = (*Engine)(nil)
