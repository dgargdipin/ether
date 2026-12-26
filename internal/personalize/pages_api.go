package personalize

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Owner API for Recommendations pages (internal/admin serves these, design
// §7). Every method is safe for concurrent use.

// PageDocument returns the page (saved, or the seeded default), the
// library behind it and the viewers with changes.
func (e *Engine) PageDocument(ctx context.Context, key core.PageKey) (core.PageDocument, error) {
	if !key.Valid() {
		return core.PageDocument{}, &ValidationError{Problems: []Problem{{"page", "must be home or library:<id>/<tab>"}}}
	}
	p, saved := e.Page(ctx, key)
	if !saved {
		p = e.editableDefaultPage(ctx, p)
	}
	resolved := e.resolveEtherOptions(ctx, p)
	for i := range p.Rows {
		if p.Rows[i].Source.CollectionID != "" {
			p.Rows[i].Source.Params = resolved.Rows[i].Source.Params
		}
	}
	doc := core.PageDocument{Page: p, Saved: saved, ViewersWithChanges: []core.ViewerChanges{}}
	if id, _, ok := key.Library(); ok {
		libs := e.pageLibraries(ctx)
		for i := range libs {
			if libs[i].ID == id {
				l := libs[i]
				doc.Library = &l
			}
		}
	} else {
		doc.Libraries = e.pageLibraries(ctx)
	}
	for _, v := range p.Variants {
		doc.ViewersWithChanges = append(doc.ViewersWithChanges, core.ViewerChanges{ID: v.Viewer, Changes: len(v.Rows)})
	}
	sort.SliceStable(doc.ViewersWithChanges, func(i, j int) bool {
		return doc.ViewersWithChanges[i].Changes > doc.ViewersWithChanges[j].Changes
	})
	return doc, nil
}

func (e *Engine) pageLibraries(ctx context.Context) []core.PageLibrary {
	if e.opts.PageLibraries == nil {
		return []core.PageLibrary{}
	}
	return e.opts.PageLibraries(ctx)
}

// PageSources lists the row sources for a page: what each needs, which of
// the page's libraries can feed it, and how many rows of it the page has.
func (e *Engine) PageSources(ctx context.Context, key core.PageKey) (core.PageSources, error) {
	if !key.Valid() {
		return core.PageSources{}, &ValidationError{Problems: []Problem{{"page", "must be home or library:<id>/<tab>"}}}
	}
	libs := e.pageLibraries(ctx)
	pageLibs := libs
	if id, _, ok := key.Library(); ok {
		pageLibs = nil
		for _, l := range libs {
			if l.ID == id {
				pageLibs = append(pageLibs, l)
			}
		}
	}
	episodePage := key == core.PageHome || slices.ContainsFunc(pageLibs, func(l core.PageLibrary) bool {
		return l.MediaType == core.TypeShow || slices.Contains(l.Caps, core.CapEpisodes)
	})
	p, _ := e.Page(ctx, key)
	used := map[string]int{}
	for _, r := range p.Rows {
		used[r.Source.Kind]++
	}
	out := core.PageSources{Sources: []core.PageSource{}, Libraries: libs}
	if key == core.PageHome {
		out.SeasonalOptions = core.SeasonalOptions(e.catalogRegion())
	}
	var cardRefs, seasonalRefs []core.ParamOption
	etherNames := map[string]string{}
	for _, sp := range e.collectionSpecs(ctx) {
		if key == core.PageHome {
			seasonalRefs = append(seasonalRefs, core.ParamOption{Value: sp.ID, Label: sp.Name})
		}
		if sp.OwnerUserID == 0 && sp.BrowseInApps && sp.RatingKey != "" {
			cardRefs = append(cardRefs, core.ParamOption{Value: sp.RatingKey, Label: sp.Name})
		}
		if sp.BuiltIn && strings.HasPrefix(sp.ID, etherCollectionPrefix) {
			etherNames[sp.ID] = sp.Name
			continue
		}
		out.Collections = append(out.Collections, core.CollectionRef{
			ID:           sp.ID,
			Name:         sp.Name,
			Count:        sp.ItemCount,
			MediaType:    sp.MediaType,
			ContentScope: sp.ContentScope,
		})
	}
	for _, s := range e.SourceInfos() {
		if s.Kind == KindFeaturedBanner {
			continue
		}
		if key != core.PageHome && (s.HomeOnly || (tvLibrarySource(s.Kind) &&
			!slices.ContainsFunc(pageLibs, func(l core.PageLibrary) bool { return l.Plugin == "" && l.MediaType == core.TypeShow }))) {
			continue
		}
		if key != core.PageHome && len(pageLibs) == 1 {
			s.Description = sourceDescriptionFor(s, pageLibs[0].MediaType)
		}
		ps := core.PageSource{RowSourceInfo: s, Used: used[s.Kind]}
		// The designer needs the usual card even when no viewer's items are loaded.
		// Serving still checks the row for episodes before inheriting landscape.
		if ps.Look.Card == "" && (s.Kind == KindUpNext || s.Kind == KindContinue && episodePage) {
			ps.Look.Card = core.CardLandscape
		}
		if id := etherRowCollectionID(s.Kind); etherNames[id] != "" {
			ps.CollectionID, ps.CollectionName = id, etherNames[id]
		}
		for _, l := range pageLibs {
			if s.Library != 0 && s.Library != l.ID {
				continue
			}
			plexLibraryPlaylists := key != core.PageHome && s.Kind == KindLibraryPlaylists && l.Plugin == "" &&
				(l.MediaType == core.TypeMovie || l.MediaType == core.TypeShow)
			if plexLibraryPlaylists || hasCaps(l.Caps, s.Needs) {
				ps.Libraries = append(ps.Libraries, l.ID)
			}
		}
		ps.Available = len(ps.Libraries) > 0 || len(s.Needs) == 0
		if key == core.PageHome && slices.Contains(s.Needs, core.CapLive) {
			// Live TV is its own section, not a library: Home can always
			// show what's on (the row is empty without channels).
			ps.Available = true
		}
		if !ps.Available {
			ps.Unavailable = "No library here has what this row needs"
		}
		if ps.Available && metadataRowList(s.Kind) != "" {
			eligible := ps.Libraries[:0]
			for _, lib := range pageLibs {
				if slices.Contains(ps.Libraries, lib.ID) && e.metadataRowAvailable(s.Kind, lib.MediaType) {
					eligible = append(eligible, lib.ID)
				}
			}
			ps.Libraries = eligible
			if len(eligible) == 0 {
				ps.Available = false
				ps.Unavailable = "metadata_source_unavailable"
			}
		}
		e.pluginSourceRefs(ctx, &ps, pageLibs)
		if s.Kind == SourceShelf {
			ps.CollectionIDs = map[string]string{}
			for _, lib := range pageLibs {
				for _, shelf := range lib.Shelves {
					id := shelfCollectionID(lib.PluginID, shelf.Value)
					if etherNames[id] != "" && ps.CollectionIDs[shelf.Value] == "" {
						ps.CollectionIDs[shelf.Value] = id
					}
				}
			}
		}
		for id, name := range etherNames {
			if strings.HasPrefix(id, etherRowCollectionID(s.Kind)+"--") {
				if ps.CollectionNames == nil {
					ps.CollectionNames = map[string]string{}
				}
				ps.CollectionNames[id] = name
			}
		}
		if s.Kind == core.RowSourceSeasonal {
			ps.Refs = seasonalRefs
		}
		if s.Kind == SourceCollectionCards {
			ps.Refs = cardRefs
		}
		if s.Kind == SourceCollection {
			// The picker lists each collection by its name.
			for _, c := range out.Collections {
				name := c.Name
				if name == "" {
					name = "Untitled collection"
				}
				ps.Refs = append(ps.Refs, core.ParamOption{Value: c.ID, Label: name})
			}
		}
		out.Sources = append(out.Sources, ps)
	}
	return out, nil
}

func hasCaps(have, need []string) bool {
	for _, n := range need {
		if !slices.Contains(have, n) {
			return false
		}
	}
	return true
}

// CollectionUsage lists where a collection is a row ("Used on" in
// Collection Studio). pageName names a page for the owner.
func (e *Engine) CollectionUsage(ctx context.Context, collectionID string, pageName func(core.PageKey) string) []core.PageUsage {
	usesCollection := func(src core.RowSource) bool {
		if src.Seasonal != nil && slices.ContainsFunc(src.Seasonal.Holidays, func(h core.SeasonalHoliday) bool {
			return h.CollectionID == collectionID
		}) {
			return true
		}
		return src.ReferencesCollection(func(id string) bool { return id == collectionID }) ||
			editableEtherSource(src.Kind) && etherCollectionForSource(src) == collectionID
	}
	pages := e.Pages(ctx)
	seen := make(map[core.PageKey]bool, len(pages))
	for _, p := range pages {
		seen[p.Key] = true
	}
	addDefault := func(key core.PageKey) {
		if !seen[key] {
			page, _ := e.Page(ctx, key)
			pages = append(pages, e.editableDefaultPage(ctx, page))
			seen[key] = true
		}
	}
	if strings.HasPrefix(collectionID, etherCollectionPrefix) {
		addDefault(core.PageHome)
		for _, lib := range e.pageLibraries(ctx) {
			for _, tab := range lib.RowsTabs {
				addDefault(core.LibraryPage(lib.ID, tab.Key))
			}
		}
	}
	kind := strings.TrimPrefix(collectionID, etherCollectionPrefix)
	info, known := e.sourceInfo(kind)
	automatic := known && collectionID == etherRowCollectionID(kind) && suggestionKind(kind)
	out := []core.PageUsage{}
	for _, p := range pages {
		if automatic && e.pageCanPickCollection(ctx, p, info) {
			use := core.PageUsage{Page: p.Key, PickedByEther: true}
			if pageName != nil {
				use.PageName = pageName(p.Key)
			}
			out = append(out, use)
		}
		for _, r := range p.Rows {
			usage := core.PageUsage{Page: p.Key, RowID: r.ID, RowName: r.Name, Placement: r.Placement.Mode, Position: r.Placement.Position,
				Schedule: ScheduleSummary(r.Placement.When)}
			if pageName != nil {
				usage.PageName = pageName(p.Key)
			}
			if usesCollection(r.Source) {
				out = append(out, usage)
			}
			if r.CollectionPage != nil {
				for _, child := range r.CollectionPage.Rows {
					if usesCollection(child.Source) {
						childUse := usage
						childUse.RowID, childUse.RowName, childUse.ParentRowID = child.ID, child.Name, r.ID
						out = append(out, childUse)
					}
				}
			}
		}
	}
	return out
}

// A suggestion can use the default built-in collection on a compatible
// page with an open slot for at least one viewer.
func (e *Engine) pageCanPickCollection(ctx context.Context, p core.RowPage, info core.RowSourceInfo) bool {
	if !p.ListOrder {
		return false
	}
	if library, _, ok := p.Key.Library(); ok {
		lib, found := e.pageLibraryFor(ctx, library)
		if !found || lib.Plugin != "" || info.HomeOnly || !hasCaps(lib.Caps, info.Needs) {
			return false
		}
	}
	eligible := func(viewer int64) bool {
		pl := e.compilePlan(ctx, p, true, viewer)
		if pl.onlyFixed() {
			return false
		}
		return !slices.ContainsFunc(pl.rules, func(r *rule) bool {
			return r.Source == info.Kind && r.Gate != "audience"
		}) && slices.ContainsFunc(pl.rules, func(r *rule) bool {
			return r.Source == KindPickedByEther && r.Status != "off" && r.Gate != "audience"
		})
	}
	if eligible(0) {
		return true
	}
	for _, variant := range p.Variants {
		if eligible(variant.Viewer) {
			return true
		}
	}
	// A pick can be available to a viewer when an explicit row of the same
	// kind suppresses that pick for Everyone but excludes that viewer.
	for _, row := range p.Rows {
		if row.Source.Kind != KindPickedByEther && row.Source.Kind != info.Kind {
			continue
		}
		for _, viewer := range row.Placement.Audience.Viewers {
			if eligible(viewer) {
				return true
			}
		}
	}
	return false
}

// ScheduleSummary describes a row's schedule in plain words
// ("Fri–Sat evenings"); "" is any time.
func ScheduleSummary(s *core.Schedule) string {
	var parts []string
	if !s.IsZero() {
		if len(s.Holidays) > 0 {
			names := []string{}
			for _, h := range s.Holidays {
				for _, info := range core.Holidays {
					if info.ID == h {
						names = append(names, info.Label)
					}
				}
			}
			parts = append(parts, strings.Join(names, ", "))
		}
		if len(s.Days) > 0 {
			short := []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
			days := []string{}
			for _, d := range s.Days {
				if d >= 0 && d < 7 {
					days = append(days, short[d])
				}
			}
			parts = append(parts, strings.Join(days, ", "))
		}
		if len(s.Dayparts) > 0 {
			parts = append(parts, strings.Join(s.Dayparts, ", "))
		}
		if s.FromHour != nil || s.ToHour != nil {
			from, to := 0, 24
			if s.FromHour != nil {
				from = *s.FromHour
			}
			if s.ToHour != nil {
				to = *s.ToHour
			}
			parts = append(parts, fmt.Sprintf("%02d:00–%02d:00", from, to))
		}
		if len(s.Months) > 0 {
			months := []string{}
			for _, m := range s.Months {
				if m >= 1 && m <= 12 {
					months = append(months, time.Month(m).String()[:3])
				}
			}
			parts = append(parts, strings.Join(months, ", "))
		}
		for _, d := range s.Dates {
			parts = append(parts, d.From+"–"+d.To)
		}
	}
	return strings.Join(parts, " · ")
}
