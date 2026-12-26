package silo

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

const (
	nowAvailableLibraryID = "1073741824"
)

func nowAvailableExperienceRow(row frontend.Row) bool {
	return frontend.WatchlistHubAvailable(row.ID)
}

func onlyNowAvailable(rows []frontend.Row) []frontend.Row {
	out := make([]frontend.Row, 0, 1)
	for _, row := range rows {
		if nowAvailableExperienceRow(row) {
			out = append(out, row)
		}
	}
	return out
}

func (i *instance) snapshotHome(r *http.Request, v *frontend.Viewer, limit int) ([]frontend.Row, error) {
	return i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: frontend.PlacementHome, Limit: limit})
}

func (i *instance) snapshotRows(r *http.Request, req frontend.RowRequest) ([]frontend.Row, error) {
	return frontend.ReadRowSnapshot(r.Context(), i.host.Experience, req)
}

// nowAvailableRows shares the authorized watchlist shelves with the virtual
// library's discovery, sections and catalogue.
func (i *instance) nowAvailableRows(r *http.Request, v *frontend.Viewer, limit int) ([]frontend.Row, error) {
	rows, err := i.snapshotRows(r, frontend.RowRequest{
		Viewer: v, Device: device(r), Placement: frontend.PlacementHome, Purpose: frontend.RowWatchlist, Limit: limit,
	})
	return onlyNowAvailable(rows), err
}

func (i *instance) nowAvailableName(r *http.Request, v *frontend.Viewer) (string, error) {
	rows, err := i.nowAvailableRows(r, v, 1)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if len(rowTitles(row)) != 0 {
			return row.TitleMessage.Render(rowtext.Locale(device(r).Language), row.Title), nil
		}
	}
	return "", nil
}

// readyShelfTitles interleaves configured shelves in layout order and emits
// each title once. An expanded prefix of a shelf does not jump ahead of
// titles already read from another shelf at the same depth.
func readyShelfTitles(rows []frontend.Row) ([]frontend.Title, bool) {
	shelves := make([][]frontend.Title, 0, len(rows))
	depth := 0
	exact := true
	for _, row := range rows {
		titles := rowTitles(row)
		if row.RankedTop10 {
			titles = titles[:min(10, len(titles))]
		}
		shelves = append(shelves, titles)
		depth = max(depth, len(titles))
		exact = exact && catalogRowExact(row, len(titles))
	}
	seen := make(map[frontend.RatingKey]bool)
	var titles []frontend.Title
	for n := 0; n < depth; n++ {
		for _, shelf := range shelves {
			if n < len(shelf) && !seen[shelf[n].Key] {
				title := shelf[n]
				seen[title.Key] = true
				titles = append(titles, title)
			}
		}
	}
	return titles, exact
}

func rowTitles(row frontend.Row) []frontend.Title {
	if len(row.Entries) == 0 {
		return append([]frontend.Title(nil), row.Items...)
	}
	out := make([]frontend.Title, 0, len(row.Entries))
	for _, entry := range row.Entries {
		if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
			out = append(out, *entry.Title)
		}
	}
	return out
}

func siloSectionType(row frontend.Row, library bool) string {
	if library && siloKeywordRow(row.Title) {
		return "custom_filter"
	}
	if nowAvailableExperienceRow(row) {
		return "new_to_library"
	}
	switch row.Kind {
	case "because-you-watched":
		return "because_you_watched"
	case "trending", "trending-in-your-taste", "trending-with-fans", "popular", "popular-on-server":
		return "trending_on_server"
	case "hidden-gems":
		return "hidden_gems"
	case "fans-also-loved":
		return "similar_users_liked"
	case "favorites":
		return "favorites"
	case "new-releases", "new-this-week", "recently-added":
		return "recently_added"
	}
	kind := map[frontend.RowPurpose]string{
		frontend.RowContinue:         "continue_watching",
		frontend.RowNextUp:           "next_up",
		frontend.RowRecentlyReleased: "recently_added",
		frontend.RowRecentlyAdded:    "recently_added",
		frontend.RowRecommendation:   "recommended_for_you",
		frontend.RowWatchlist:        "watchlist",
		frontend.RowCollection:       "collection",
		frontend.RowLive:             "live",
	}[row.Purpose]
	if kind == "" {
		return "custom"
	}
	return kind
}

func discoverType(row frontend.Row) string {
	if nowAvailableExperienceRow(row) {
		return "recently_added"
	}
	switch row.Kind {
	case "fans-also-loved":
		return "similar_users_liked"
	case "trending", "trending-in-your-taste", "trending-with-fans", "popular", "popular-on-server":
		return "popular"
	case "new-releases", "new-this-week", "recently-added":
		return "recently_added"
	case "top-rated", "top-10", "top-10-today", "top-rated-in-genre":
		return "top_rated"
	case "genre-showcase":
		return "genre_sampler"
	default:
		return "cluster"
	}
}

func discoverRow(row frontend.Row) bool {
	switch row.Purpose {
	case frontend.RowContinue, frontend.RowNextUp, frontend.RowLive:
		return false
	}
	return len(rowTitles(row)) > 0
}

type sectionPrepKey struct{}

type sectionPrep struct {
	states   map[frontend.RatingKey]frontend.WatchStatus
	artwork  map[frontend.RatingKey][]frontend.GrantedImage
	overlays map[frontend.RatingKey]map[string]any
	batched  bool
}

func (i *instance) sectionCards(r *http.Request, v *frontend.Viewer, credential string, row frontend.Row, home bool) ([]any, error) {
	titles := rowTitles(row)
	// A Numbered row is a top ten.
	if row.RankedTop10 && len(titles) > 10 {
		titles = titles[:10]
	}
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, t := range titles {
		keys = append(keys, t.Key)
	}
	var states map[frontend.RatingKey]frontend.WatchStatus
	var artwork map[frontend.RatingKey][]frontend.GrantedImage
	var overlays map[frontend.RatingKey]map[string]any
	var batched bool
	var err error
	if prep, ok := r.Context().Value(sectionPrepKey{}).(sectionPrep); ok {
		states, artwork, overlays, batched = prep.states, prep.artwork, prep.overlays, prep.batched
	} else {
		states, err = i.host.Experience.UserData(r.Context(), v, keys)
		if err != nil {
			return nil, err
		}
		overlays, batched = i.editionOverlays(r, v, keys)
		artwork = i.sectionArtwork(r, v, credential, titles)
		r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), titles, i.host.BrowseClock()))
	}
	badges := make(map[frontend.RatingKey]string)
	for _, entry := range row.Entries {
		if entry.Title != nil && entry.Badge != "" {
			badges[entry.Title.Key] = entry.Badge
		}
	}
	items := make([]any, 0, len(titles))
	for _, t := range titles {
		item := i.titleDTO(r, t, states[t.Key])
		if badge := badges[t.Key]; badge != "" {
			item["badge"] = badge
		}
		if home {
			item["keywords"] = []string{}
		}
		if row.Purpose == frontend.RowNextUp {
			item["item_source"] = "next_up"
		} else if st := states[t.Key]; row.Purpose == frontend.RowContinue && st.ViewOffset > 0 {
			// The reference server's in-progress cards carry the resume point
			// and length beside item_source; without them the app draws no
			// progress bar on Continue Watching.
			item["item_source"] = "in_progress"
			item["position_seconds"] = st.ViewOffset.Seconds()
			duration := st.Duration
			if duration <= st.ViewOffset {
				duration = t.Runtime
			}
			if duration > st.ViewOffset {
				item["duration_seconds"] = duration.Seconds()
			}
			// The app offers "Remove from Continue Watching" only on a card
			// that carries the time of its resume point.
			// Without either time the card carries none: the current time
			// would restamp an old resume point on every refresh.
			if at := progressTime(st); !at.IsZero() {
				item["progress_updated_at"] = at.Format("2006-01-02T15:04:05.000Z")
			}
		}
		i.paintCardArtwork(r, artwork[t.Key], item)
		if row.PreviewOnFocus {
			if art, ok := item["backdrop_url"].(string); ok && art != "" {
				item["poster_url"] = art
				delete(item, "poster_thumbhash")
			}
		}
		if summary := overlays[t.Key]; len(summary) > 0 {
			item["overlay_summary"] = summary
		} else if !batched {
			i.applyEditionOverlay(r, v, t.Key, item)
		}
		items = append(items, item)
	}
	return items, nil
}

func (i *instance) editionOverlays(r *http.Request, v *frontend.Viewer, keys []frontend.RatingKey) (map[frontend.RatingKey]map[string]any, bool) {
	out := map[frontend.RatingKey]map[string]any{}
	if i == nil || i.host.Editions == nil || len(keys) == 0 {
		return out, false
	}
	type many interface {
		EditionsMany(context.Context, *frontend.Viewer, frontend.Device, []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Version, error)
	}
	batch, ok := i.host.Editions.(many)
	if !ok {
		return out, false
	}
	versions, err := batch.EditionsMany(r.Context(), v, device(r), keys)
	if err != nil {
		return out, false
	}
	for key, list := range versions {
		if summary := bestSiloOverlay(list); len(summary) > 0 {
			out[key] = summary
		}
	}
	return out, true
}

func (i *instance) discover(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	rows, err := i.snapshotHome(r, v, 20)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	items := make([]any, 0, len(rows))
	var impressions []frontend.NeutralImpression
	locale := rowtext.Locale(device(r).Language)
	for _, row := range rows {
		if !discoverRow(row) {
			continue
		}
		cards, e := i.sectionCards(r, v, credential, row, true)
		if e != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		if len(cards) == 0 {
			continue
		}
		impressions = append(impressions, deliveredSection(row, "", len(items), len(cards)))
		items = append(items, map[string]any{"type": discoverType(row), "title": row.TitleMessage.Render(locale, row.Title), "items": cards})
	}
	reply(w, 200, map[string]any{"items": items})
	i.recordDeliveredRows(v, impressions)
}

func deliveredSection(row frontend.Row, placement frontend.Placement, rank, count int) frontend.NeutralImpression {
	titles := rowTitles(row)
	imp := frontend.NeutralImpression{RowID: row.ID, Kind: row.Kind, Title: row.Title,
		Purpose: row.Purpose, Placement: string(placement), Rank: rank, Situation: row.Situation}
	for _, title := range titles[:min(count, len(titles))] {
		imp.Items = append(imp.Items, title.Key)
	}
	return imp
}

func (i *instance) recordDeliveredRows(viewer *frontend.Viewer, rows []frontend.NeutralImpression) {
	if recorder, ok := i.host.Experience.(frontend.DeliveredRowRecorder); ok {
		recorder.RecordDeliveredRows(viewer, rows)
	}
}
