package personalize

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	collectionNetworkTrending = "network-trending"
	collectionRecent          = "collection-recent"
	collectionPopular         = "collection-popular"
	collectionRated           = "collection-rated"
	collectionGenre           = "collection-genre"
	collectionRowSize         = 20
)

func collectionPageSources() []core.RowSourceInfo {
	media := core.RowParam{Key: "media", Label: "Titles", Type: core.ParamText, Max: 256}
	return []core.RowSourceInfo{
		{Kind: collectionRecent, Title: "Recent", Group: "new", Params: []core.RowParam{
			{Key: "date", Label: "Date to use", Type: core.ParamChoice, Default: "release", Choices: []core.ParamOption{
				{Value: "release", Label: "Release date"}, {Value: "added", Label: "Date added to Ether"},
			}},
			{Key: "days", Label: "Days", Type: core.ParamCount, Default: "30", Min: 1, Max: 365},
			media,
		}},
		{Kind: collectionPopular, Title: "Popular", Group: "top", Params: []core.RowParam{media}},
		{Kind: collectionRated, Title: "Top rated", Group: "top", Params: []core.RowParam{
			{Key: "rating", Label: "Minimum rating out of 10", Type: core.ParamCount, Default: "7", Min: 1, Max: 10},
			{Key: "votes", Label: "Minimum votes", Type: core.ParamCount, Min: 1, Max: 2147483647}, media,
		}},
		{Kind: collectionGenre, Title: "Genre", Group: "browse", Params: []core.RowParam{
			{Key: "genre", Label: "Genre", Type: core.ParamText, Required: true, Max: 80}, media,
		}},
	}
}

func collectionSource(kind string) (core.RowSourceInfo, bool) {
	for _, source := range collectionPageSources() {
		if source.Kind == kind {
			return source, true
		}
	}
	return core.RowSourceInfo{}, false
}

func normalizeCollectionPage(key core.PageKey, row *core.Row) error {
	page := row.CollectionPage
	if page == nil {
		return nil
	}
	if key != core.PageHome || row.Source.Kind != SourceCollectionCards {
		return errors.New("only Home collection card rows can open a collection page")
	}
	if len(page.Rows) < 1 || len(page.Rows) > 50 {
		return errors.New("a collection page needs 1 to 50 rows")
	}
	seen := make(map[string]bool, len(page.Rows))
	for i := range page.Rows {
		row := &page.Rows[i]
		if row.ID == "" {
			row.ID = NewRowID()
		}
		if !core.ValidRowID(row.ID) || seen[row.ID] || len(row.Name) > 80 {
			return fmt.Errorf("row %d has an invalid or repeated ID or a name over 80 bytes", i+1)
		}
		seen[row.ID] = true
		src, ok := collectionSource(row.Source.Kind)
		if !ok {
			return fmt.Errorf("row %d: choose a collection page source", i+1)
		}
		media := row.Source.Param("media", "all")
		_, _, isPluginKind := core.ParsePluginMediaType(media)
		if _, isLibrary := core.ParseCollectionLibraryScope(media); !isLibrary && !isPluginKind &&
			media != "all" && media != string(core.TypeMovie) && media != string(core.TypeShow) {
			return fmt.Errorf("row %d: choose a library or content type", i+1)
		}
		if err := src.ValidateParams(row.Source.Params); err != nil {
			return fmt.Errorf("row %d: %w", i+1, err)
		}
	}
	return nil
}

// CollectionPageFor resolves the effective Home row that supplied a card.
func (e *Engine) CollectionPageFor(ctx context.Context, user *core.User, hc core.HubContext, rowID string, key core.RatingKey) (*core.CollectionPageLayout, error) {
	if rowID == "" {
		return nil, core.ErrNotFound
	}
	source, ok := e.opts.Collections.(collectionCardSource)
	if !ok {
		return nil, core.ErrNotFound
	}
	rowID = strings.TrimPrefix(rowID, "home.")
	for _, row := range e.planFor(ctx, user.ID, surfHome).rules {
		if row.RowID != rowID || !row.active(user.ID, hc) {
			continue
		}
		if row.Source == SourceNetworks && key.IsHomeNetwork() {
			cards, err := source.CollectionCardHeaders(ctx, user, []core.RatingKey{key})
			if err != nil {
				return nil, err
			}
			if card := cards[key]; card != nil {
				return &core.CollectionPageLayout{Rows: []core.CollectionPageRow{{
					ID: "network-trending", Name: card.Title, Source: core.RowSource{Kind: collectionNetworkTrending},
				}}}, nil
			}
		}
		if row.Source != SourceCollectionCards || row.row.CollectionPage == nil {
			continue
		}
		if prefixSource, ok := source.(collectionCardPrefixSource); ok {
			if match := collectionCardPrefix(row.row.Source); match != "" {
				cards, err := prefixSource.FindCollectionCards(ctx, user, match, core.MaxCollectionCards)
				if err != nil {
					return nil, err
				}
				if slices.ContainsFunc(cards, func(card core.Collection) bool { return card.Key == key }) {
					return row.row.CollectionPage, nil
				}
				continue
			}
		}
		keys, err := collectionCardKeys(ctx, source, row.row.Source)
		if err != nil {
			return nil, err
		}
		if slices.Contains(keys, key) {
			return row.row.CollectionPage, nil
		}
	}
	return nil, core.ErrNotFound
}

// CollectionRows arranges rows from already-authorized members of one card.
func (e *Engine) CollectionRows(ctx context.Context, page *core.CollectionPageLayout, now time.Time, members []core.Title, added map[core.RatingKey]time.Time) []core.HomeRow {
	return e.buildCollectionRows(ctx, page, now.In(e.loc), members, added, false)
}

func (e *Engine) buildCollectionRows(ctx context.Context, page *core.CollectionPageLayout, now time.Time, members []core.Title, added map[core.RatingKey]time.Time, preview bool) []core.HomeRow {
	rows := make([]core.HomeRow, 0, len(page.Rows))
	var libraries []core.PageLibrary
	for _, spec := range page.Rows {
		if spec.Source.Kind == collectionNetworkTrending {
			if len(members) > 0 {
				label := rowtext.Template("Trending on {name}", "name", spec.Name)
				row := core.HomeRow{HubID: spec.ID, RowID: spec.ID, Kind: spec.Source.Kind, Title: "Trending on " + spec.Name,
					Items: members[:min(len(members), collectionRowSize)]}
				row.Hub.TitleMessage = label
				row.Present.Numbered = true
				rows = append(rows, row)
			}
			continue
		}
		info, ok := collectionSource(spec.Source.Kind)
		if !ok {
			continue
		}
		candidates := members
		media := spec.Source.Param("media", "all")
		if library, ok := core.ParseCollectionLibraryScope(media); ok {
			if libraries == nil {
				libraries = e.pageLibraries(ctx)
			}
			candidates = nil
			if i := slices.IndexFunc(libraries, func(lib core.PageLibrary) bool { return lib.ID == library }); i >= 0 {
				candidates = e.collectionRowLibraryMembers(ctx, libraries[i], members)
			}
			media = "all"
		}
		items := collectionRowItems(spec.Source, now, candidates, added, media)
		if len(items) == 0 && !preview {
			continue
		}
		row := core.HomeRow{HubID: spec.ID, RowID: spec.ID, Kind: spec.Source.Kind,
			Title: firstNonEmptyString(spec.Name, info.Title), Items: items}
		row.Present = presentationFor(row, nil, 0, "")
		rows = append(rows, row)
	}
	return rows
}

func (e *Engine) previewCollectionPage(ctx context.Context, viewer *core.User, req core.RowPreviewRequest, rows []core.HomeRow) (*core.CollectionPagePreview, error) {
	if len(rows) == 0 || len(rows[0].Hub.Collections) == 0 {
		return nil, nil
	}
	card := rows[0].Hub.Collections[0]
	source, ok := e.opts.Collections.(core.CollectionLayoutMembers)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	catalog, ok := e.catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok {
		return nil, core.ErrNotAvailable
	}
	ctx, user, hc, err := e.previewContext(ctx, viewer, core.PageHome, nil, req.At)
	if err != nil {
		return nil, err
	}
	if e.opts.UserPolicy != nil {
		user = e.opts.UserPolicy(user)
	}
	ctx = core.WithCatalogViewer(ctx, user)
	_, members, err := source.CollectionLayoutMembers(ctx, user, card.Key)
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(members))
	added := make(map[core.RatingKey]time.Time, len(members))
	for _, member := range members {
		keys = append(keys, member.Key)
		added[member.Key] = member.CatalogAddedAt
	}
	titles := make([]core.Title, 0, len(keys))
	for part := range store.Chunks(keys, 200) {
		found, err := catalog.CachedGetMany(ctx, part)
		if err != nil {
			return nil, err
		}
		batch := make([]core.Title, 0, len(found))
		for _, key := range part {
			if title, ok := found[key]; ok {
				batch = append(batch, title)
			}
		}
		allowed := e.policyFor(ctx, user, batch)
		for _, key := range part {
			if title, ok := found[key]; ok && (allowed == nil || allowed(&title)) {
				titles = append(titles, title)
			}
		}
	}
	return &core.CollectionPagePreview{Name: card.Title, Rows: e.buildCollectionRows(ctx, req.Row.CollectionPage, hc.Now, titles, added, true)}, nil
}

func (e *Engine) collectionRowLibraryMembers(ctx context.Context, lib core.PageLibrary, members []core.Title) []core.Title {
	if lib.Plugin != "" || lib.PluginID != "" {
		var selected []core.Title
		for _, member := range members {
			if member.LibraryID == lib.ID {
				selected = append(selected, member)
			}
		}
		return selected
	}
	keys := make([]core.RatingKey, 0, len(members))
	byKey := make(map[core.RatingKey]core.Title, len(members))
	for _, member := range members {
		keys = append(keys, member.Key)
		byKey[member.Key] = member
	}
	scope := e.rowLibraryScope(lib, 0, func(key core.RatingKey) core.MediaType { return baseType(byKey[key].Type) })
	selected, err := core.WalkRowKeys(ctx, keys, []core.RowKeyScope{scope})
	if err != nil {
		return nil
	}
	result := make([]core.Title, 0, len(selected.Keys))
	for _, key := range selected.Keys {
		result = append(result, byKey[key])
	}
	return result
}

func collectionRowItems(source core.RowSource, now time.Time, members []core.Title, added map[core.RatingKey]time.Time, media string) []core.Title {
	days, _ := strconv.Atoi(source.Param("days", "30"))
	cutoff := now.AddDate(0, 0, -days)
	rating, _ := strconv.Atoi(source.Param("rating", "7"))
	votes, _ := strconv.Atoi(source.Param("votes", "0"))
	useAdded := source.Param("date", "release") == "added"
	genre := strings.TrimSpace(source.Param("genre", ""))
	recentDate := func(t *core.Title) time.Time {
		if useAdded {
			return added[t.Key]
		}
		return t.Released
	}
	matches := make([]*core.Title, 0, len(members))
	for i := range members {
		t := &members[i]
		if media != "all" {
			kind := t.ContentKind
			if kind == "" {
				if pluginID, kindKey, _, ok := t.ItemRef.Parse(); ok {
					kind = core.PluginMediaType(pluginID, kindKey)
				}
			}
			if !core.MatchesCollectionContentKind(media, t.Key, t.Type, kind) {
				continue
			}
		}
		switch source.Kind {
		case collectionRecent:
			date := recentDate(t)
			if date.IsZero() || date.Before(cutoff) || date.After(now) {
				continue
			}
		case collectionRated:
			if t.Rating < float64(rating) || t.VoteCount < votes {
				continue
			}
		case collectionGenre:
			if !genreMatches(t, genre) {
				continue
			}
		}
		matches = append(matches, t)
	}
	slices.SortStableFunc(matches, func(a, b *core.Title) int {
		switch source.Kind {
		case collectionRecent:
			return recentDate(b).Compare(recentDate(a))
		case collectionRated:
			return cmp.Compare(b.Rating, a.Rating)
		default:
			return cmp.Compare(b.Popularity, a.Popularity)
		}
	})
	count := min(len(matches), collectionRowSize)
	out := make([]core.Title, 0, count)
	for _, match := range matches[:count] {
		out = append(out, *match)
	}
	return out
}
