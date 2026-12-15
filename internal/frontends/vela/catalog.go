package vela

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ratings"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

func hashJSON(v any) string { b, _ := json.Marshal(v); return hash(string(b)) }
func limit(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n <= 0 {
		n = 50
		if strings.HasSuffix(r.URL.Path, "/bootstrap") {
			n = 100
		}
	}
	if n > 100 {
		n = 100
	}
	return n
}
func noCursor(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("cursor") != "" {
		problem(w, 409, "conflict", "cursor_expired")
		return false
	}
	return true
}
func key(r *http.Request) (frontend.RatingKey, error) {
	return ids.ParseRatingKeyGUID(r.PathValue("id"))
}
func titleWire(t frontend.Title) object {
	return titleWireForRegions(t, []string{"US"})
}
func titleWireForRegions(t frontend.Title, regions []string) object {
	return titleWireForShow(t, regions, videoShowKey(t))
}

func titleWireForShow(t frontend.Title, regions []string, showKey frontend.RatingKey) object {
	kind := "movie"
	switch t.Key.Kind() {
	case frontend.KindShow:
		kind = "show"
	case frontend.KindSeason:
		kind = "season"
	case frontend.KindEpisode:
		kind = "episode"
	default:
		switch t.Type {
		case frontend.TypeShow:
			kind = "show"
		case frontend.TypeSeason:
			kind = "season"
		case frontend.TypeEpisode:
			kind = "episode"
		}
	}
	if t.KindLaunchable {
		kind = "movie"
	}
	genres := t.Genres
	if genres == nil {
		genres = []string{}
	}
	out := object{"id": ids.RatingKeyGUID(t.Key), "kind": kind, "name": t.Title, "summary": t.Summary, "genres": genres, "artwork": []object{}}
	if t.Year > 0 {
		out["year"] = t.Year
	}
	if date := cmp.Or(t.EpisodeAirDate, t.Released); !date.IsZero() {
		out["airDate"] = date.UTC().Format("2006-01-02")
	}
	if t.DateDisplay == "date" {
		out["dateDisplay"] = "date"
	}
	if t.Runtime > 0 {
		out["durationSeconds"] = t.Runtime.Seconds()
	}
	if label, country := contentrating.Display(t.ContentRating, t.ContentRatings, regions...); label != "" {
		out["rating"] = label
		if country != "" {
			out["ratingCountry"] = country
		}
	}
	if kind == "episode" {
		if season := episodeSeasonKey(t); season != 0 {
			out["seasonId"] = ids.RatingKeyGUID(season)
		}
	}
	if !nonVideoMedia(t) {
		if showKey != 0 {
			out["showId"] = ids.RatingKeyGUID(showKey)
			if kind == "season" || kind == "episode" {
				out["seasonNumber"] = t.Season
			}
			if kind == "episode" {
				out["episodeNumber"] = t.Episode
			}
		}
		if name := videoShowName(t); name != "" && (showKey != 0 || kind == "season" || kind == "episode") {
			out["showName"] = name
		}
	}
	if t.KindLaunchable {
		out["clientLaunch"] = object{"version": 1}
	}
	if t.KindLevel != "" {
		out["level"] = t.KindLevel
		if t.LibraryID > 0 {
			out["libraryId"] = strconv.FormatInt(int64(t.LibraryID), 10)
		}
	}
	if t.KindPresentation != nil {
		out["presentation"] = t.KindPresentation
	}
	if media := titleMediaWire(t); media != nil {
		out["media"] = media
	}
	return out
}

func episodeSeasonKey(t frontend.Title) frontend.RatingKey {
	if t.ParentKey.Kind() == frontend.KindSeason {
		return t.ParentKey
	}
	if t.Key.Kind() == frontend.KindEpisode {
		return t.Key.Parent()
	}
	return 0
}

func (i *instance) titleWithRelease(r *http.Request, t frontend.Title, regions []string, showKey frontend.RatingKey) object {
	item := titleWireForShow(t, regions, showKey)
	summary, future := i.host.ReleaseSummary(r.Context(), t, i.serverNow(), requestDevice(r).Language)
	item["summary"] = summary
	if !future.IsZero() {
		item["airDate"] = future.Format("2006-01-02")
	}
	return item
}

func watchWire(s frontend.WatchStatus) object {
	out := object{
		"positionSeconds": s.ViewOffset.Seconds(),
		"played":          s.ViewCount > 0,
		"favorite":        s.IsFavorite,
		"watchlisted":     s.InWatchlist,
		"notInterested":   s.IsNotInterested,
		"thumbsUp":        thumbsUp(s),
	}
	if s.Duration > 0 {
		out["durationSeconds"] = s.Duration.Seconds()
	}
	if !s.LastViewedAt.IsZero() {
		out["lastViewedAt"] = s.LastViewedAt.UTC().Format(time.RFC3339)
	}
	if reading := readingProgressWire(s.Reading); reading != nil {
		out["reading"] = reading
	}
	return out
}

func thumbsUp(s frontend.WatchStatus) bool {
	return s.UserRating >= 7
}

type homeTitlesKey struct{}
type showNamesKey struct{}

func (i *instance) titles(r *http.Request, v *frontend.Viewer, token string, ts []frontend.Title) ([]object, error) {
	if len(ts) == 0 {
		return []object{}, nil
	}
	if cached, ok := r.Context().Value(homeTitlesKey{}).(map[frontend.RatingKey]object); ok {
		out := make([]object, 0, len(ts))
		complete := true
		for _, title := range ts {
			wire, found := cached[title.Key]
			if !found {
				complete = false
				break
			}
			out = append(out, wire)
		}
		if complete {
			return out, nil
		}
	}
	keys := make([]frontend.RatingKey, 0, len(ts))
	for _, t := range ts {
		keys = append(keys, t.Key)
	}
	states, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		return nil, err
	}
	return i.titlesWithUserData(r, v, token, ts, states, false)
}

func (i *instance) titleArtworkBatch(r *http.Request, v *frontend.Viewer, token string, ts []frontend.Title) (map[frontend.RatingKey][]object, error) {
	return i.titleArtworkForShows(r, v, token, ts, pageShowKeys(ts))
}

func (i *instance) titleArtworkForShows(r *http.Request, v *frontend.Viewer, token string, ts []frontend.Title, showKeys map[frontend.RatingKey]frontend.RatingKey) (map[frontend.RatingKey][]object, error) {
	art := map[frontend.RatingKey][]object{}
	if len(ts) == 0 || i.host.ImageGrants == nil {
		return art, nil
	}
	kinds := []string{frontend.ImagePoster, frontend.ImageBackdrop, frontend.ImageStill}
	page := make([]frontend.Title, 0, len(ts))
	seen := make(map[frontend.RatingKey]bool, len(ts))
	hasLandscape := false
	for _, title := range ts {
		if !seen[title.Key] {
			seen[title.Key] = true
			page = append(page, title)
		}
		hasLandscape = hasLandscape || title.LandscapeCard && (title.Key.IsPluginKey() || title.Key.IsLocalPersonalKey())
	}
	if hasLandscape {
		kinds = append(kinds, frontend.ImageThumb)
	}
	titles := page
	// The fallback poster keeps its series scope for authorization and signing.
	for _, title := range titles {
		if show := cardCoverParent(title, showKeys[title.Key]); show != 0 && !seen[show] {
			seen[show] = true
			page = append(page, frontend.Title{Key: show})
		}
	}

	byKey := make(map[frontend.RatingKey][]frontend.GrantedImage, len(page))
	if signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner); ok {
		images, err := signer.SignPage(r.Context(), frontend.ImagePageRequest{Credential: token, Device: requestDevice(r), Titles: page, Kinds: kinds})
		if err != nil {
			return nil, err
		}
		for _, item := range images {
			byKey[item.Item] = item.Images
		}
	} else if artReader, ok := i.host.Experience.(frontend.ItemArtwork); ok {
		wanted := make(map[string]bool, len(kinds))
		for _, kind := range kinds {
			wanted[kind] = true
		}
		ctx := frontend.WithPrimaryArtworkOnly(frontend.WithArtworkKinds(r.Context(), wanted))
		for _, title := range page {
			images, ok, err := artReader.ItemArtwork(ctx, v, requestDevice(r), title.Key)
			if err != nil || !ok {
				continue
			}
			for _, im := range images {
				if im.Path == "" || !wanted[im.Kind] {
					continue
				}
				secret, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{
					Credential: token,
					Device:     requestDevice(r),
					Item:       title.Key,
					Image:      im,
				})
				if err == nil && secret != "" {
					byKey[title.Key] = append(byKey[title.Key], frontend.GrantedImage{Image: im, Secret: secret})
				}
			}
		}
	}
	heroBackdrops, _ := r.Context().Value(heroBackdropsKey{}).(map[string]object)
	for _, title := range titles {
		images := byKey[title.Key]
		series := byKey[cardCoverParent(title, showKeys[title.Key])]
		for _, image := range titleCardArtwork(title, images, series) {
			art[title.Key] = append(art[title.Key], grantedArtworkWire(image))
		}
		if heroBackdrops != nil {
			for _, image := range images {
				if image.Secret != "" && heroBackdropImage(image.Image) {
					heroBackdrops[ids.RatingKeyGUID(title.Key)] = grantedArtworkWire(image)
					break
				}
			}
		}
	}
	return art, nil
}

func grantedArtworkWire(g frontend.GrantedImage) object {
	im := g.Image
	return object{"id": hash(im.Path), "kind": im.Kind, "tag": im.Tag, "sizes": []object{imageSize(im, g.Secret)}, "blurHash": im.BlurHash, "thumbHash": im.ThumbHash}
}

// Detail already owns the watch/favorite/watchlist state.
func (i *instance) titlesWithUserData(r *http.Request, v *frontend.Viewer, token string, ts []frontend.Title, states map[frontend.RatingKey]frontend.WatchStatus, detail bool) ([]object, error) {
	showKeys := pageShowKeys(ts)
	art, err := i.titleArtworkForShows(r, v, token, ts, showKeys)
	if err != nil {
		return nil, err
	}
	pageScores := map[frontend.RatingKey][]frontend.RatingScore{}
	if source, ok := i.host.Experience.(frontend.CachedRatings); ok {
		pageScores = source.PageCachedRatings(r.Context(), v, ts, detail)
	}
	showNames := i.resolveShowNames(r, v, ts, showKeys)
	regions := i.preferredRatingRegions(r)
	loud := i.pageLoudness(r, ts)
	r, resumes := i.pageClientResumes(r, v, ts)
	out := []object{}
	showFavorites := i.offersFavorites()
	for _, t := range ts {
		showKey := showKeys[t.Key]
		if showKey != 0 && videoShowName(t) == "" {
			if name := showNames[showKey]; name != "" {
				t.ShowTitle = name
			}
		}
		item := i.titleWithRelease(r, t, regions, showKey)
		if resume, ok := resumes[t.Key]; ok {
			i.projectClientResume(r, token, t.Key, item, resume)
		}
		if detail {
			i.projectDiscVersion(r, item, v, t, true)
		} else {
			i.projectCachedDisc(r, item, v, t)
		}
		if l, ok := loud[t.Key]; ok {
			if media, ok := item["media"].(object); ok {
				media["loudness"] = loudnessWire(l)
			}
		}
		scores := append([]frontend.RatingScore(nil), pageScores[t.Key]...)
		hasTMDB := false
		for _, score := range scores {
			if score.Source == "tmdb" {
				hasTMDB = true
				break
			}
		}
		if catalogue := ratings.CatalogueBadge(&t); !hasTMDB && catalogue != nil {
			scores = append(scores, frontend.RatingScore{Source: catalogue.Source, Kind: "audience", Value: catalogue.Value, Scale: catalogue.Scale, Votes: catalogue.Votes})
		}
		if len(scores) > 0 {
			item["ratings"] = scores
		}
		state := states[t.Key]
		state.IsFavorite = state.IsFavorite && showFavorites
		item["watch"] = watchWire(state)
		if a := art[t.Key]; a != nil {
			item["artwork"] = a
		}
		out = append(out, item)
	}
	return out, nil
}

// videoShowKey resolves the parent show key for a video season or episode.
// Non-video media classes never emit showId/showName/seasonNumber/episodeNumber.
func videoShowKey(t frontend.Title) frontend.RatingKey {
	if nonVideoMedia(t) || t.KindLaunchable {
		return 0
	}
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	if t.Type == frontend.TypeEpisode || t.Type == frontend.TypeSeason || t.Key.Kind() == frontend.KindEpisode || t.Key.Kind() == frontend.KindSeason {
		for _, p := range t.MediaParents {
			if p.Key != 0 && (p.Role == frontend.MediaRoleShow || p.Role == frontend.MediaRoleSeries) {
				return p.Key
			}
		}
	}
	return 0
}

func pageShowKeys(titles []frontend.Title) map[frontend.RatingKey]frontend.RatingKey {
	keys := make(map[frontend.RatingKey]frontend.RatingKey, len(titles))
	for _, title := range titles {
		if _, seen := keys[title.Key]; !seen {
			keys[title.Key] = videoShowKey(title)
		}
	}
	return keys
}

func videoShowName(t frontend.Title) string {
	if nonVideoMedia(t) || t.KindLaunchable {
		return ""
	}
	if name := strings.TrimSpace(t.ShowTitle); name != "" {
		return name
	}
	if t.Type == frontend.TypeEpisode || t.Type == frontend.TypeSeason || t.Key.Kind() == frontend.KindEpisode || t.Key.Kind() == frontend.KindSeason {
		for _, p := range t.MediaParents {
			if p.Role == frontend.MediaRoleShow || p.Role == frontend.MediaRoleSeries {
				if name := strings.TrimSpace(p.Title); name != "" {
					return name
				}
			}
		}
		if t.ShowKey != 0 {
			for _, p := range t.MediaParents {
				if p.Key == t.ShowKey {
					if name := strings.TrimSpace(p.Title); name != "" {
						return name
					}
				}
			}
		}
	}
	return ""
}

// resolveShowNames batch-loads missing parent show names for any video episodes
// or seasons in ts using at most one TitleBatchReader lookup per response.
// Shows already present in ts are reused without a lookup.
func (i *instance) resolveShowNames(r *http.Request, v *frontend.Viewer, ts []frontend.Title, showKeys map[frontend.RatingKey]frontend.RatingKey) map[frontend.RatingKey]string {
	names, _ := r.Context().Value(showNamesKey{}).(map[frontend.RatingKey]string)
	if names == nil {
		names = make(map[frontend.RatingKey]string)
	}
	// A show card or another episode can already carry the parent name.
	for _, t := range ts {
		if key := showKeys[t.Key]; key != 0 {
			if name := videoShowName(t); name != "" {
				names[key] = name
			}
		}
		if t.Type == frontend.TypeShow && !nonVideoMedia(t) {
			if name := strings.TrimSpace(t.Title); name != "" {
				names[t.Key] = name
			}
		}
	}
	var need []frontend.RatingKey
	for _, t := range ts {
		key := showKeys[t.Key]
		if _, known := names[key]; key != 0 && !known {
			need = append(need, key)
			names[key] = ""
		}
	}
	if len(need) == 0 || v == nil {
		return names
	}
	if batch, ok := i.host.Experience.(frontend.TitleBatchReader); ok {
		if shows, err := batch.BatchTitles(r.Context(), v, need); err == nil {
			for _, show := range shows {
				names[show.Key] = strings.TrimSpace(show.Title)
			}
		}
	}
	return names
}

// cardCoverParent adds the fallback cover owner to the artwork signing batch.
func cardCoverParent(title frontend.Title, showKey frontend.RatingKey) frontend.RatingKey {
	if track, ok := title.MusicTrack(); ok {
		if track.CoverOwner != title.Key {
			return track.CoverOwner
		}
		return 0
	}
	if title.LandscapeCard || title.Key.Kind() != frontend.KindEpisode && title.Type != frontend.TypeEpisode {
		return 0
	}
	return showKey
}

func titleCardArtwork(title frontend.Title, images, series []frontend.GrantedImage) []frontend.GrantedImage {
	if track, ok := title.MusicTrack(); ok && track.CoverOwner != title.Key {
		if cover := firstGrantedImage(series, frontend.ImagePoster, false); cover.Secret != "" {
			images = append(append([]frontend.GrantedImage(nil), images...), cover)
		}
	}
	if title.LandscapeCard {
		return selectLandscapeCardArtwork(images)
	}
	if nonVideoMedia(title) || title.Key.Kind() != frontend.KindEpisode && title.Type != frontend.TypeEpisode {
		return images
	}
	return selectEpisodeArtwork(images, series)
}

// nonVideoMedia reports a plugin title of a non-video media class (music,
// audiobook, book, podcast, photo), whose artwork is not episode artwork.
func nonVideoMedia(title frontend.Title) bool {
	return title.MediaClass != "" && title.MediaClass != frontend.MediaClassVideo
}

func selectLandscapeCardArtwork(images []frontend.GrantedImage) []frontend.GrantedImage {
	if len(images) == 0 {
		return nil
	}
	out := make([]frontend.GrantedImage, 0, len(images))
	for _, kind := range []string{frontend.ImageThumb, frontend.ImageStill, frontend.ImageBackdrop} {
		for _, image := range images {
			if image.Image.Kind == kind && image.Image.Path != "" && image.Secret != "" {
				out = append(out, image)
			}
		}
	}
	for _, image := range images {
		if image.Image.Kind != frontend.ImageThumb && image.Image.Kind != frontend.ImageStill && image.Image.Kind != frontend.ImageBackdrop && image.Image.Path != "" && image.Secret != "" {
			out = append(out, image)
		}
	}
	return out
}

func firstGrantedImage(images []frontend.GrantedImage, kind string, portrait bool) frontend.GrantedImage {
	for _, image := range images {
		im := image.Image
		if im.Kind == kind && im.Path != "" && image.Secret != "" &&
			(!portrait || im.Width > 0 && im.Height > im.Width) {
			return image
		}
	}
	return frontend.GrantedImage{}
}

func selectEpisodeArtwork(images, series []frontend.GrantedImage) []frontend.GrantedImage {
	landscape := firstGrantedImage(images, frontend.ImageStill, false)
	if landscape.Secret == "" {
		landscape = firstGrantedImage(images, frontend.ImageBackdrop, false)
	}
	if landscape.Secret != "" {
		portrait := firstGrantedImage(images, frontend.ImagePoster, true)
		if portrait.Secret == "" {
			portrait = firstGrantedImage(series, frontend.ImagePoster, false)
		}
		if portrait.Secret != "" {
			return []frontend.GrantedImage{landscape, portrait}
		}
		return []frontend.GrantedImage{landscape}
	}

	// When slot zero has no still or backdrop, prefer the series poster
	// over an episode poster, including a measured portrait.
	if poster := firstGrantedImage(series, frontend.ImagePoster, false); poster.Secret != "" {
		return []frontend.GrantedImage{poster}
	}
	if poster := firstGrantedImage(images, frontend.ImagePoster, false); poster.Secret != "" {
		return []frontend.GrantedImage{poster}
	}
	return nil
}

func (i *instance) home(r *http.Request, v *frontend.Viewer, token string, sources ...map[string]heroSource) ([]object, bool, error) {
	rows, more, err := i.homeVisit(r, v, token, false, sources...)
	if retryBootstrap(err) && r.Context().Err() == nil && r.PathValue("id") == "" && r.URL.Query().Get("cursor") == "" {
		// A first page can start a fresh visit. Continuations retain their
		// original authorization and snapshot contract.
		ctx := frontend.WithFreshRequestMemo(reqmemo.With(r.Context()))
		return i.homeVisit(r.WithContext(ctx), v, token, true, sources...)
	}
	return rows, more, err
}

func (i *instance) homeVisit(r *http.Request, v *frontend.Viewer, token string, refresh bool, sources ...map[string]heroSource) ([]object, bool, error) {
	placement := frontend.Placement(r.URL.Query().Get("placement"))
	if placement == "" {
		placement = frontend.PlacementHome
	}
	if placement != frontend.PlacementHome && placement != frontend.PlacementDetail && placement != frontend.PlacementLibrary {
		return nil, false, frontend.ErrNotFound
	}
	if rawLib, exists := r.URL.Query()["libraryId"]; exists {
		if len(rawLib) != 1 || (rawLib[0] != "" && placement != frontend.PlacementLibrary) {
			return nil, false, frontend.ErrInvalidPreferences
		}
	}
	libraryID := r.URL.Query().Get("libraryId")
	tab := strings.TrimSpace(r.URL.Query().Get("tab"))
	if tab != "" && (placement != frontend.PlacementLibrary || libraryID == "") {
		return nil, false, frontend.ErrInvalidPreferences
	}
	var matched *frontend.View
	if placement == frontend.PlacementLibrary && libraryID != "" {
		var err error
		matched, err = i.rowLibraryView(r, v, libraryID, tab)
		if err != nil {
			return nil, false, err
		}
		if matched != nil {
			if activeTab, _ := libraryRowsTab(*matched, tab); activeTab != nil {
				tab = activeTab.ID
			}
		}
		if r.PathValue("id") == "" {
			if matched == nil {
				return nil, false, frontend.ErrNotFound
			}
			if matched.PluginID != "" || matched.KindKey != "" {
				return []object{}, false, nil
			}
		}
	}
	var item frontend.RatingKey
	if s := r.URL.Query().Get("titleId"); s != "" {
		var err error
		item, err = ids.ParseRatingKeyGUID(s)
		if err != nil {
			return nil, false, err
		}
	}
	rows := []frontend.Row{}
	if placement == frontend.PlacementHome && r.PathValue("id") == clientResumeRow {
		r, row, err := i.clientResumePage(r, v)
		if err != nil {
			return nil, false, err
		}
		out, err := i.rowsToWire(r, v, token, []frontend.Row{row}, nil, nil, true, rowItemLimit(r))
		return out, false, err
	}
	type rowLease struct {
		id      string
		expires time.Time
	}
	var rowLeases map[string]rowLease
	var excludedHeroes []string
	outerMore := false
	// Home and library row lists have no default cap. An explicit wire
	// limit still bounds the response a client requested.
	rowLimit := 0
	requestedLimit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if placement == frontend.PlacementDetail || requestedLimit > 0 {
		rowLimit = limit(r)
	}
	settings, _ := i.velaSettings()
	showFavorites, showPlaylists := offersFavorites(settings), offersPlaylists(settings)
	hideRow := func(kind string, purpose frontend.RowPurpose) bool {
		return !RowOffered(settings, kind, purpose)
	}
	views, hasViews := i.host.Experience.(frontend.RowViews)
	useRowViews := hasViews && !(placement == frontend.PlacementDetail && (item.IsPluginKey() || item.IsLocalPersonalKey()))
	viewRequest := frontend.RowViewRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", Placement: placement, ViewID: libraryID, Tab: tab, Item: item, Refresh: refresh}
	if id := r.PathValue("id"); id != "" && useRowViews {
		cursor := rowCursor{Row: id}
		if token := r.URL.Query().Get("cursor"); token != "" {
			c, err := i.readRowToken(r, v, token)
			if err != nil || c.Row != id {
				return nil, false, frontend.ErrRowViewStale
			}
			cursor = c
		}
		excludedHeroes = cursor.Exclude
		page, err := i.resolveRowPage(r, frontend.RowViewPageRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", ID: id, Offset: cursor.Offset, Limit: rowItemLimit(r)})
		if errors.Is(err, frontend.ErrNotFound) {
			err = frontend.ErrRowViewStale
		}
		if err != nil {
			return nil, false, err
		}
		if description := page.Description; description != nil {
			viewRequest.Placement, viewRequest.ViewID, viewRequest.Tab, viewRequest.Item = description.Placement, description.ViewID, description.Tab, description.Item
			if viewRequest.Placement != frontend.PlacementLibrary {
				matched = nil
			}
			if viewRequest.Placement == frontend.PlacementLibrary && viewRequest.ViewID != "" && (matched == nil || libraryID != viewRequest.ViewID || tab != viewRequest.Tab) {
				matched, err = i.rowLibraryView(r, v, viewRequest.ViewID, viewRequest.Tab)
				if err != nil {
					return nil, false, err
				}
			}
		}
		row := rowFromPage(frontend.RowView{ID: id}, page)
		if page.Description == nil || cursor.Key == "" && row.Layout.Present.RowID != "" {
			// Resolve legacy metadata or the assigned key for a cursorless
			// request from the same visit and the same offered row order.
			listed, err := views.ListRowViews(r.Context(), viewRequest)
			if err != nil {
				return nil, false, err
			}
			var offered []frontend.Row
			for _, view := range listed {
				if view.ID == id && hideRow(view.Kind, view.Purpose) {
					return []object{}, false, nil
				}
				if !hideRow(view.Kind, view.Purpose) {
					offered = append(offered, rowFromPage(view, frontend.RowViewPage{}))
				}
			}
			assignRowKeys(offered)
			for _, candidate := range offered {
				if candidate.ID == id {
					if page.Description == nil {
						row = rowFromPage(frontend.RowView{ID: id, Title: candidate.Title, Kind: candidate.Kind, Purpose: candidate.Purpose, Layout: candidate.Layout}, page)
					}
					row.Key = candidate.Key
					break
				}
			}
		}
		if cursor.Key != "" {
			row.Key = cursor.Key
		}
		if hideRow(row.Kind, row.Purpose) {
			return []object{}, false, nil
		}
		rows = append(rows, row)
	} else if useRowViews {
		vv, e := views.ListRowViews(r.Context(), viewRequest)
		if e != nil {
			return nil, false, e
		}
		if !showFavorites || !showPlaylists {
			vv = slices.DeleteFunc(slices.Clone(vv), func(view frontend.RowView) bool {
				return hideRow(view.Kind, view.Purpose)
			})
		}
		if rowLimit > 0 && len(vv) > rowLimit {
			outerMore = true
			vv = vv[:rowLimit]
		}
		var pages []frontend.RowViewPage
		if batch, ok := i.host.Experience.(frontend.RowViewPages); ok && len(vv) > 1 {
			reqs := make([]frontend.RowViewPageRequest, len(vv))
			for n, view := range vv {
				reqs[n] = frontend.RowViewPageRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", ID: view.ID, Limit: rowItemLimit(r)}
			}
			// The row-view service accepts at most 100 requests per batch.
			for chunk := range slices.Chunk(reqs, 100) {
				resolved, err := batch.ResolveRowViews(r.Context(), chunk)
				if retryBootstrap(err) {
					return nil, false, err
				}
				if err != nil || len(resolved) != len(chunk) {
					if r.Context().Err() != nil {
						return nil, false, r.Context().Err()
					}
					// Resolve these rows individually to recover the healthy ones.
					pages = nil
					break
				}
				pages = append(pages, resolved...)
			}
		}
		rowLeases = make(map[string]rowLease, len(vv))
		for n, view := range vv {
			var page frontend.RowViewPage
			var e error
			if pages != nil {
				page = pages[n]
			} else {
				page, e = i.resolveRowPage(r, frontend.RowViewPageRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", ID: view.ID, Limit: rowItemLimit(r)})
			}
			if e != nil {
				if r.Context().Err() != nil {
					return nil, false, r.Context().Err()
				}
				if retryBootstrap(e) || (!refresh && errors.Is(e, frontend.ErrNotFound)) {
					return nil, false, frontend.ErrRowViewStale
				}
				logDroppedHomeRow(r, cmp.Or(view.Layout.Present.RowID, view.Key, view.ID), "resolve", e)
				continue
			}
			row := rowFromPage(view, page)
			expiry := earlierRowExpiry(view.ExpiresAt, page.ExpiresAt)
			wireID := row.ID
			if row.Layout.Present.Surface != nil {
				wireID = surfaceRowWire(row)["id"].(string)
			}
			rowLeases[wireID] = rowLease{id: view.ID, expires: expiry}
			rows = append(rows, row)
		}
	} else {
		var e error
		rows, e = i.host.Experience.Rows(r.Context(), frontend.RowRequest{Viewer: v, Device: requestDevice(r), Placement: placement, ViewID: libraryID, Tab: tab, Item: item, Limit: rowItemLimit(r)})
		if e != nil {
			return nil, false, e
		}
	}
	if !useRowViews && (!showFavorites || !showPlaylists) {
		rows = slices.DeleteFunc(slices.Clone(rows), func(row frontend.Row) bool {
			return hideRow(row.Kind, row.Purpose)
		})
	}
	designerHome := i.host.ProfileRowPages != nil && i.host.ProfileRowPages.ViewerHomeLayoutStamp() != ""
	if placement == frontend.PlacementHome && r.PathValue("id") == "" && !designerHome {
		var row frontend.Row
		var err error
		r, row, err = i.clientResumePage(r, v)
		if err == nil {
			insert := 0
			for index := range rows {
				if rows[index].Purpose == frontend.RowContinue {
					insert = index + 1
					break
				}
			}
			rows = slices.Insert(rows, insert, row)
		}
	}
	if r.PathValue("id") == "" && rowLimit > 0 && len(rows) > rowLimit {
		outerMore = true
		rows = rows[:rowLimit]
	}
	if r.PathValue("id") == "" || !useRowViews {
		assignRowKeys(rows)
	}
	if matched != nil {
		markLandscapeRows(rows, *matched)
	}
	out, err := i.rowsToWire(r, v, token, rows, matched, excludedHeroes, useRowViews, rowItemLimit(r), sources...)
	if err != nil {
		return nil, false, err
	}
	for _, row := range out {
		id, _ := row["id"].(string)
		if lease, ok := rowLeases[id]; ok {
			noteBootstrapDeadline(r, lease.expires)
			noteBootstrapRow(r, frontend.RowViewPageRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", ID: lease.id, Limit: rowItemLimit(r)})
			delete(rowLeases, id)
		}
	}
	return out, outerMore, nil
}

func (i *instance) rowLibraryView(r *http.Request, v *frontend.Viewer, id, tab string) (*frontend.View, error) {
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return nil, err
	}
	for _, view := range views {
		if view.ID == id {
			activeTab, err := libraryRowsTab(view, tab)
			if err != nil {
				return nil, err
			}
			effective := rowsTabView(view, activeTab)
			return &effective, nil
		}
	}
	return nil, nil
}

func earlierRowExpiry(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

func (i *instance) rowsToWire(r *http.Request, v *frontend.Viewer, token string, rows []frontend.Row, view *frontend.View, excludedHeroes []string, hasViews bool, itemLimit int, sources ...map[string]heroSource) ([]object, error) {
	var heroBackdrops map[string]object
	if len(sources) > 0 {
		heroBackdrops = make(map[string]object)
		r = r.WithContext(context.WithValue(r.Context(), heroBackdropsKey{}, heroBackdrops))
	}
	if _, ok := r.Context().Value(showNamesKey{}).(map[frontend.RatingKey]string); !ok {
		r = r.WithContext(context.WithValue(r.Context(), showNamesKey{}, map[frontend.RatingKey]string{}))
	}
	// Share card state, ratings and artwork across all shelves in this page.
	var pageTitles []frontend.Title
	seenTitles := map[frontend.RatingKey]bool{}
	for _, row := range rows {
		ts := row.Items
		if len(row.Entries) > 0 {
			ts = nil
			for _, entry := range row.Entries {
				if entry.Title != nil {
					ts = append(ts, *entry.Title)
				}
			}
		}
		for _, title := range ts {
			if !seenTitles[title.Key] {
				seenTitles[title.Key] = true
				pageTitles = append(pageTitles, title)
			}
		}
	}
	converted, err := i.titles(r, v, token, pageTitles)
	if err != nil && (retryBootstrap(err) || r.PathValue("id") != "" || r.Context().Err() != nil) {
		return nil, err
	}
	if err == nil {
		cardCache := make(map[frontend.RatingKey]object, len(converted))
		for n, title := range pageTitles {
			cardCache[title.Key] = converted[n]
		}
		r = r.WithContext(context.WithValue(r.Context(), homeTitlesKey{}, cardCache))
	}
	out := []object{}
	var surfaces map[string]bool
	wireSources := make([]frontend.Row, 0, len(rows))
	for _, row := range rows {
		if s := row.Layout.Present.Surface; s != nil {
			// A plugin surface row sits at its page position; the client
			// draws it from the plugin's document when it may.
			if surfaces == nil {
				surfaces = i.surfaceGate(r, v)
			}
			if surfaces[s.Surface] {
				out = append(out, surfaceRowWire(row))
				wireSources = append(wireSources, row)
			}
			continue
		}
		if len(sources) > 0 {
			sources[0][row.ID] = heroSource{kind: row.Kind, pinned: row.Layout.Always, hero: row.Layout.Present.Layout == "hero", previewDefault: i.previewAvailable(), previewPolicy: row.Layout.PreviewOnFocusPolicy, backdrops: heroBackdrops}
		}
		offset := 0
		if old := r.URL.Query().Get("cursor"); old != "" {
			c, _ := i.readRowToken(r, v, old)
			offset = c.Offset
		}
		wire, e := i.rowWire(r, v, token, row, offset, excludedHeroes, hasViews)
		if e != nil {
			if retryBootstrap(e) || r.PathValue("id") != "" || r.Context().Err() != nil {
				return nil, e
			}
			logDroppedHomeRow(r, cmp.Or(row.Key, row.ID), "render", e)
			continue
		}
		if row.Collection != 0 && (row.Collection.Kind() == frontend.KindSmart || row.Collection.Kind() == frontend.KindCollection) {
			id := ids.RatingKeyGUID(row.Collection)
			wire["collectionId"] = id
			if view != nil && view.PluginID == "" && view.KindKey == "" {
				wire["seeAll"] = object{"href": "/vela/v0/libraries/" + url.PathEscape(view.ID) + "/items?collectionId=" + url.QueryEscape(id)}
			}
		}
		libraryDefaults(wire, view)
		out = append(out, wire)
		wireSources = append(wireSources, row)
	}
	errorsByShelf := i.backfillShelves(r, v, token, out, itemLimit, view)
	kept := out[:0]
	for n, wire := range out {
		if err := errorsByShelf[n]; err != nil {
			if retryBootstrap(err) || r.PathValue("id") != "" || r.Context().Err() != nil {
				return nil, err
			}
			row := wireSources[n]
			logDroppedHomeRow(r, cmp.Or(row.Key, row.ID), "render", err)
			continue
		}
		kept = append(kept, wire)
	}
	return kept, nil
}

// rowWire retains source entry receipts while converting one authorized page.
func (i *instance) rowWire(r *http.Request, v *frontend.Viewer, token string, row frontend.Row, sourceOffset int, excludedHeroes []string, hasViews bool) (object, error) {
	row.RankedTop10 = sourceOffset < frontend.RankedRowSize && (row.RankedTop10 || row.Layout.Present.Numbered)
	row.Layout.Present.Numbered = row.RankedTop10
	if row.RankedTop10 && hasViews {
		remaining := frontend.RankedRowSize - sourceOffset
		row.More = row.More || len(row.Entries) > remaining
		row.Entries = row.Entries[:min(len(row.Entries), remaining)]
		row.Items = row.Items[:min(len(row.Items), remaining)]
	}
	sourceEntries := len(row.Entries)
	row = tracksEntries(row)
	ts := []frontend.Title{}
	cols := []frontend.Collection{}
	var playlists []frontend.Playlist
	for _, e := range row.Entries {
		if e.Kind == frontend.RowEntryTitle && e.Title != nil {
			ts = append(ts, *e.Title)
		} else if e.Kind == frontend.RowEntryCollection && e.Collection != nil {
			cols = append(cols, *e.Collection)
		} else if e.Kind == frontend.RowEntryPlaylist && e.Playlist != nil {
			playlists = append(playlists, *e.Playlist)
		}
	}
	if len(row.Entries) == 0 {
		ts = row.Items
	}
	converted, e := i.titles(r, v, token, ts)
	if e != nil {
		return nil, e
	}
	byID := map[string]object{}
	for _, t := range converted {
		if !rowTitleExcluded(t) {
			byID[t["id"].(string)] = t
		}
	}
	colByID := map[string]object{}
	if len(cols) > 0 {
		convertedCols, err := i.collectionsWire(r.WithContext(frontend.WithCollectionCardArtwork(r.Context())), v, token, cols)
		if err != nil {
			return nil, err
		}
		for _, c := range convertedCols {
			colByID[c["id"].(string)] = c
		}
	}
	var playlistArt map[frontend.RatingKey][]object
	if len(playlists) > 0 {
		// Sign the covers without loading per-image metadata on Home.
		artRequest := r.WithContext(frontend.WithoutArtworkMetadata(r.Context()))
		var err error
		playlistArt, err = i.playlistArtwork(artRequest, v, token, playlists)
		if err != nil {
			return nil, err
		}
	}
	entries := []object{}
	for _, e := range row.Entries {
		base := object{"receiptToken": e.Handle}
		switch {
		case e.Title != nil:
			id := ids.RatingKeyGUID(e.Title.Key)
			title := byID[id]
			if title == nil {
				continue
			}
			base["id"] = id
			base["kind"] = "title"
			base["title"] = rowTitleWire(row.Layout.Present, title, *e.Title)
			if e.Badge != "" {
				base["badge"] = e.Badge
			}
		case e.Collection != nil:
			colID := ids.RatingKeyGUID(e.Collection.Key)
			base["id"] = colID
			base["kind"] = "collection"
			base["targetId"] = colID
			base["name"] = e.Collection.Title
			// Only the owner's card count is the collection's size; for
			// other viewers it only proves one visible member, so leave
			// the optional count out rather than show "1 item".
			if v != nil && v.IsOwner && e.Collection.ChildCount > 0 {
				base["itemCount"] = e.Collection.ChildCount
			}
			base["artwork"] = colByID[colID]["artwork"]
		case e.Playlist != nil:
			pl := e.Playlist
			id := ids.RatingKeyGUID(pl.Key)
			art := playlistArt[pl.Key]
			if art == nil {
				art = []object{}
			}
			base["id"] = id
			base["kind"] = "playlist"
			base["targetId"] = id
			base["name"] = pl.Title
			base["artwork"] = art
		case e.LiveChannel != nil:
			c := e.LiveChannel
			base["id"] = c.ID
			base["kind"] = "channel"
			channel := object{"id": c.ID, "number": c.Number, "name": c.Name, "kind": "", "favorite": false, "artwork": []object{}}
			var art []object
			if c.Current != nil {
				for _, img := range c.Current.Images {
					if granted, err := i.liveArtworkCached(r, token, 0, c.ID, []frontend.Image{img}, nil); err == nil {
						art = append(art, granted...)
					}
				}
			}
			if len(art) == 0 {
				art, _ = i.liveArtworkCached(r, token, 0, c.ID, c.Images, nil)
				for _, image := range art {
					// Keep the backdrop slot for older clients and identify
					// the logo so shelves can fit it without cropping.
					image["kind"] = "backdrop"
					image["fit"] = "contain"
				}
			}
			if len(art) > 0 {
				channel["artwork"] = art
			}
			base["channel"] = channel
		default:
			continue
		}
		entries = append(entries, base)
	}
	if len(row.Entries) == 0 {
		for n, t := range converted {
			if rowTitleExcluded(t) {
				continue
			}
			entries = append(entries, object{"id": t["id"], "kind": "title", "title": rowTitleWire(row.Layout.Present, t, ts[n]), "receiptToken": ""})
		}
	}

	if len(excludedHeroes) > 0 {
		omitted := map[string]bool{}
		for _, id := range excludedHeroes {
			omitted[id] = true
		}
		filtered := entries[:0]
		for _, entry := range entries {
			if entry["kind"] == "title" {
				if title, ok := entry["title"].(object); ok {
					if omitted[heroFamily(title)] {
						continue
					}
				}
			}
			filtered = append(filtered, entry)
		}
		entries = filtered
	}
	continuation := "exhausted"
	if row.More || row.ScanTruncated {
		continuation = "unknown"
	}
	wire := object{"id": row.ID, "name": row.Title, "purpose": row.Purpose, "receiptToken": row.Handle, "items": entries, "continuation": continuation}
	if row.Key != "" {
		wire["key"] = row.Key
	}
	presentRow(wire, row)
	if wire["role"] == "collection" && wire["card"] == nil {
		wire["card"] = "poster"
	}
	if row.PreviewOnFocus {
		wire["previewOnFocus"] = true
	}
	if row.More && (hasViews || row.ID == clientResumeRow) {
		cursor := rowCursor{Row: row.ID, Scope: i.cursorScope(r, v), Key: row.Key, Offset: sourceOffset + sourceEntries, Exclude: excludedHeroes, Expires: cursorExpiry(time.Now())}
		if row.ID == clientResumeRow {
			snapshot, _ := r.Context().Value(resumeSnapshotKey{}).(*resumeSnapshot)
			cursor.Offset += len(row.Items)
			cursor.Resume = snapshot.identity
		}
		if sourceEntries > 0 || row.ID == clientResumeRow && len(row.Items) > 0 {
			wire["nextCursor"] = i.sealRowCursor(cursor)
			wire["continuation"] = "more"
		}
	}
	return wire, nil
}

// Row occurrences share fetched card data but own their presentation.
func rowTitleWire(presentation frontend.RowPresentation, card object, title frontend.Title) object {
	wire := maps.Clone(card)
	wire["name"] = title.Title
	applyRowEpisodeCount(presentation, wire, title)
	return wire
}

func applyRowEpisodeCount(presentation frontend.RowPresentation, wire object, title frontend.Title) {
	if title.MediaClass != "" && title.MediaClass != frontend.MediaClassVideo {
		return
	}
	kind, _ := wire["kind"].(string)
	if presentation.HidesEpisodeCount(frontend.MediaType(kind)) {
		delete(wire, "episodeCount")
		if media, ok := wire["media"].(object); ok {
			media = maps.Clone(media)
			wire["media"] = media
			delete(media, "childCount")
			if counts, ok := media["childCounts"].(map[string]int); ok {
				counts = maps.Clone(counts)
				delete(counts, string(frontend.MediaRoleEpisode))
				if len(counts) == 0 {
					delete(media, "childCounts")
				} else {
					media["childCounts"] = counts
				}
			}
		}
		return
	}
	count := title.LeafCount
	switch frontend.MediaType(kind) {
	case frontend.TypeSeason:
		if count == 0 {
			count = title.ChildCount
		}
	case frontend.TypeShow:
	default:
		return
	}
	if count > 0 {
		wire["episodeCount"] = count
	}
}

func (i *instance) buildBootstrap(r *http.Request, v *frontend.Viewer, t string, avatar object, spoilerFree, refresh, plexHomeSwitchAllowed bool) (object, error) {
	r = r.WithContext(context.WithValue(r.Context(), showNamesKey{}, map[frontend.RatingKey]string{}))
	sources := map[string]heroSource{}
	rows, _, e := i.homeVisit(r, v, t, refresh, sources)
	if e != nil {
		return nil, e
	}
	var heroes []object
	settings, _ := i.velaSettings()
	if offersFeaturedBanner(settings) {
		heroes = heroesFromRows(rows, sources)
	}
	viewer, err := i.viewerPolicyWire(r, v, requestDevice(r), avatar)
	if err != nil {
		return nil, err
	}
	viewer["spoilerFree"] = spoilerFree
	appDoc := i.appearanceDocument()
	navigation, err := i.screenNavigation(r.Context(), v, screenClient(r))
	if err != nil {
		return nil, err
	}
	surfaces, err := i.screenSurfaces(r, v)
	if err != nil {
		return nil, err
	}
	out := object{
		"viewer":        viewer,
		"capabilities":  i.requestCapabilitiesFor(r, v, plexHomeSwitchAllowed),
		"navigation":    navigation,
		"surfaces":      surfaces,
		"defaultSkinId": appDoc.skinID,
		"branding":      appDoc.branding,
		"force":         appDoc.force,
		"packs":         appDoc.packs,
		"documents":     appDoc.documents,
		"appearance":    json.RawMessage(appDoc.payload),
		"rows":          rows,
	}
	if len(heroes) > 0 {
		out["heroes"] = heroes
	}
	return out, nil
}
func (i *instance) rows(w http.ResponseWriter, r *http.Request) {
	varyLanguage(w)
	r = r.WithContext(i.host.Experience.NoProviderWait(r.Context()))
	v, t, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	if r.PathValue("id") == "" && !noCursor(w, r) {
		return
	}
	rows, more, e := i.home(r, v, t)
	if e != nil {
		fail(w, e, r)
		return
	}
	if id := r.PathValue("id"); id != "" {
		for _, row := range rows {
			if row["id"] == id {
				varyLanguage(w)
				cache(w, r, row)
				return
			}
		}
		problem(w, 404, "not-found", "not_found")
		return
	}
	continuation := "exhausted"
	if more {
		continuation = "unknown"
	}
	varyLanguage(w)
	cache(w, r, object{"items": rows, "continuation": continuation})
}

var youtubeVideoID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

func (i *instance) detail(w http.ResponseWriter, r *http.Request) {
	v, t, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	if rawID := r.PathValue("id"); strings.HasPrefix(rawID, "facet:") {
		i.facetSeriesDetail(w, r, v, t, rawID)
		return
	}
	k, e := key(r)
	if e != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	ctx, pending := frontend.WithDetailPending(frontend.WithColdDetail(r.Context(), k), k)
	r = r.WithContext(ctx)
	clientTrailers := i.trailerPlaybackMode() == trailerPlaybackClient
	d, e := i.host.Experience.Item(i.host.Experience.NoProviderWait(r.Context()), frontend.ItemRequest{Viewer: v, Device: requestDevice(r), Key: k, IncludeClientYouTube: clientTrailers})
	if e != nil {
		fail(w, e, r)
		return
	}
	extras := []object{}
	serverPlayback := i.extraPlaybackAvailable()
	for _, x := range d.Extras {
		availability := "unavailable"
		if serverPlayback && !x.ClientOnly && (x.Kind == "trailer" || x.Kind == "teaser") {
			availability = "unresolved"
		}
		kind := x.Kind
		if kind == "teaser" {
			kind = "trailer"
		}
		extra := object{"id": ids.RatingKeyGUID(x.Key), "parentId": ids.RatingKeyGUID(x.ParentKey), "kind": kind, "name": x.Title, "durationSeconds": x.Duration.Seconds(), "availability": availability}
		if x.ActivePicture != nil {
			extra["activePicture"] = x.ActivePicture
		}
		if strings.EqualFold(x.Source, "youtube") {
			extra["source"] = "youtube"
			if clientTrailers && kind == "trailer" && youtubeVideoID.MatchString(x.SourceID) {
				extra["clientPlayback"] = object{
					"provider": "youtube",
					"videoId":  x.SourceID,
					"embedUrl": "https://www.youtube-nocookie.com/embed/" + x.SourceID,
				}
			}
		}
		extras = append(extras, extra)
	}
	if strings.HasSuffix(r.URL.Path, "/extras") {
		cacheDetail(w, r, object{"items": extras}, pending)
		return
	}
	ts, e := i.titlesWithUserData(r, v, t, []frontend.Title{d.Title}, map[frontend.RatingKey]frontend.WatchStatus{d.Title.Key: d.UserData}, true)
	if e != nil {
		fail(w, e, r)
		return
	}
	if theme := i.detailTheme(r, t, d.Title); theme != nil {
		ts[0]["themeMusic"] = theme
	}
	cast, crew, e := i.credits(r, v, t, d)
	if e != nil {
		fail(w, e, r)
		return
	}
	out := object{"title": ts[0], "extras": extras, "chapters": detailChapters(d), "cast": cast, "crew": crew}
	if i.host.TitleDetails != nil {
		if details := i.host.TitleDetails.TitleDetails(r.Context(), v, d.Title); len(details) > 0 {
			out["titleDetails"] = details
		}
	}
	if frontend.MixedNextUp(r) {
		if next, handled := frontend.WatchOrderNext(r.Context(), i.host.Experience, v, k, true); handled {
			out["nextUp"] = nil
			if next != nil {
				nextRequest := r.WithContext(i.host.Experience.NoProviderWait(r.Context()))
				states, err := i.host.Experience.UserData(nextRequest.Context(), v, []frontend.RatingKey{next.Key})
				if err == nil {
					if cards, err := i.titlesWithUserData(nextRequest, v, t, []frontend.Title{*next}, states, false); err == nil && len(cards) != 0 {
						out["nextUp"] = cards[0]
					}
				}
			}
		}
	}
	if reading.IsBookTitle(d.Title) {
		out["canPlay"] = false
		out["canRead"] = i.host.KindStreams != nil && reading.CanOpen(d)
	} else if d.CanPlay != nil {
		out["canPlay"] = *d.CanPlay
	}
	if summary := mediaSummary(d); summary != nil {
		out["mediaSummary"] = summary
	}
	if err := i.detailChildren(r, v, t, d, out); err != nil {
		fail(w, err, r)
		return
	}
	// If detailChildren hydrated a previously unhydrated plugin container,
	// refresh its media counts (childCount / childCounts) in one O(1) read.
	if d.Title.Key.IsPluginKey() && len(d.Title.ChildCounts) == 0 &&
		(d.Title.Type == frontend.TypeShow || d.Title.Type == frontend.TypeSeason) &&
		(d.Title.ChildCount > 0 || out["seasons"] != nil || out["episodes"] != nil) {
		if refreshed, rErr := i.host.Experience.Item(frontend.WithNoContainerExpand(r.Context()), frontend.ItemRequest{Viewer: v, Device: requestDevice(r), Key: k}); rErr == nil {
			if media := titleMediaWire(refreshed.Title); media != nil {
				ts[0]["media"] = media
			}
		}
	}
	if d.CanPlay == nil || *d.CanPlay {
		frontend.RefillDetailSearch(i.host.Editions, v.ID, requestDevice(r).ID, d.Title)
	}
	i.warmDetail(r, v, d)
	varyLanguage(w)
	cacheDetail(w, r, out, pending)
}
func (i *instance) children(w http.ResponseWriter, r *http.Request) {
	v, t, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	rawID := r.PathValue("id")
	if strings.HasPrefix(rawID, "facet:") {
		i.facetSeriesChildren(w, r, v, t, rawID)
		return
	}
	role := strings.TrimSpace(r.URL.Query().Get("role"))
	level := strings.TrimSpace(r.URL.Query().Get("level"))
	if len(role) > 64 || len(level) > 64 {
		problem(w, 400, "request", "invalid_request")
		return
	}
	lim := limit(r)
	var cur liveCursor
	if i.seal != nil {
		scope, err := i.livePageScope(r, v, t)
		if err != nil {
			fail(w, err, r)
			return
		}
		cur, err = i.readLiveCursor(r, scope, hashJSON([]any{"children", rawID, role, level, lim}))
		if err != nil {
			fail(w, err, r)
			return
		}
	} else if !noCursor(w, r) {
		return
	}
	k, e := key(r)
	if e != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	ctx, pending := frontend.WithDetailPending(frontend.WithColdDetail(r.Context(), k), k)
	r = r.WithContext(ctx)
	query := frontend.ItemQuery{Offset: cur.Offset, Limit: lim + 1, Level: level, Role: role, NoTotal: true}
	if k.IsLocalFolderKey() && cur.PersonalAfter != 0 {
		query.After = cur.PersonalAfter
		query.Offset = 0
	}
	p, e := i.host.Experience.Children(r.Context(), v, requestDevice(r), k, query)
	if e != nil {
		fail(w, e, r)
		return
	}
	hasMore := len(p.Items) > lim
	items := p.Items
	if hasMore {
		items = items[:lim]
	}
	ts, e := i.titles(r, v, t, items)
	if e != nil {
		fail(w, e, r)
		return
	}
	resp := object{"items": ts, "continuation": "exhausted"}
	if hasMore {
		if i.seal != nil {
			if k.IsLocalFolderKey() {
				cur.PersonalAfter = items[len(items)-1].Key
			}
			next, err := i.nextLiveCursor(cur, cur.Offset+len(items), "children")
			if err != nil {
				fail(w, err, r)
				return
			}
			resp["continuation"] = "more"
			resp["nextCursor"] = next
		} else {
			resp["continuation"] = "unknown"
		}
	}
	varyLanguage(w)
	cacheDetail(w, r, resp, pending)
}

type searchRequest struct {
	Query, Mode, Cursor    string
	Intent, IdempotencyKey string
	Generation, Limit      int
	// Sort orders the results (searchSorts); "relevance" or empty keeps
	// the search's own order. Kind limits results to movies, shows, or a
	// plugin kind; Library scopes results to one visible Vela library.
	Sort, Direction, Kind string
	Library               string
}

func (i *instance) search(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(frontend.WithSearchMemo(r.Context()))
	v, t, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	var b searchRequest
	if body(r, &b) != nil || b.Query == "" {
		problem(w, 400, "request", "invalid_request")
		return
	}
	// The next keystroke from this device cancels this search, scoped or
	// not, and drops the remote lookups only it wanted.
	sctx, leave := frontend.EnterSearchGeneration(r.Context(), v.ID, requestDevice(r).ID, b.Query, int64(b.Generation))
	defer leave()
	r = r.WithContext(sctx)
	var targetView *frontend.View
	if b.Library != "" {
		views, err := i.host.Experience.Views(r.Context(), v)
		if err != nil {
			fail(w, err, r)
			return
		}
		for idx := range views {
			if views[idx].ID == b.Library {
				targetView = &views[idx]
				break
			}
		}
		if targetView == nil {
			problem(w, 400, "request", "invalid_library")
			return
		}
	}
	iq := frontend.ItemQuery{NoTotal: true}
	switch b.Sort {
	case "", "relevance":
	case "title", "released", "added", "rating", "popularity":
		iq.Sort = frontend.SortOrder(b.Sort)
	case "year", "index":
		offered := false
		if targetView != nil {
			wire := i.offeredLibraryWire(*targetView)
			for _, candidate := range wire["browse"].(object)["sorts"].([]object) {
				if candidate["id"] == b.Sort {
					offered = true
					break
				}
			}
		}
		if !offered {
			problem(w, 400, "request", "invalid_sort")
			return
		}
		iq.Sort = frontend.SortOrder(b.Sort)
	default:
		problem(w, 400, "request", "invalid_sort")
		return
	}
	switch b.Direction {
	case "", "asc":
	case "desc":
		iq.Desc = true
	default:
		problem(w, 400, "request", "invalid_direction")
		return
	}
	// Kind is one of searchKinds: movie, show, or a plugin kind the viewer
	// can see ("<pluginID>/<kindKey>"), matched by its library.
	var kindLibrary frontend.LibraryID
	switch b.Kind {
	case "":
	case "movie", "show":
		// Movies and Shows are the catalogue's films and series. Plugin
		// libraries that borrow their card shape (books, music, any plugin
		// kind) have their own searchKinds entries.
		iq.Types = []frontend.MediaType{frontend.MediaType(b.Kind)}
		iq.CatalogueOnly = true
	default:
		_, libs := i.searchKinds(r, v)
		lib, ok := libs[b.Kind]
		if !ok {
			problem(w, 400, "request", "invalid_kind")
			return
		}
		kindLibrary = lib
	}
	unified, _ := i.host.Experience.(frontend.UnifiedSearcher)
	if b.Mode == "auto" && unified == nil {
		problem(w, 400, "request", "invalid_search_mode")
		return
	}
	if b.Mode == "typeahead" {
		i.typeAheadSearch(w, r, v, t, b, iq, targetView, kindLibrary)
		return
	}
	if b.Cursor != "" {
		offset, ok := decodeSearchCursor(b.Cursor, b)
		if !ok || b.Mode != "auto" {
			problem(w, 409, "conflict", "cursor_expired")
			return
		}
		iq.Offset = offset
	}
	n := b.Limit
	if n <= 0 {
		n = 50
	}
	n = min(n, 100)
	iq.Limit = n
	incompatible := false
	if targetView != nil {
		iq.SearchView = targetView.ID
		if kindLibrary != 0 && ((targetView.PluginID == "" && targetView.KindKey == "") || (targetView.LibraryID != 0 && targetView.LibraryID != kindLibrary)) {
			incompatible = true
		}
		if len(iq.Types) > 0 && targetView.Type != "" && !slices.Contains(iq.Types, targetView.Type) {
			incompatible = true
		}
	} else if kindLibrary != 0 {
		iq.SearchView = i.viewForLibrary(r, v, kindLibrary)
		if iq.SearchView == "" && b.Mode != "descriptive" {
			problem(w, 400, "request", "invalid_kind")
			return
		}
	}
	req := frontend.SearchRequest{Term: b.Query, Options: iq}
	if b.Mode == "auto" {
		i.autoSearch(w, r, v, t, unified, b, req, targetView, incompatible)
		return
	}

	var p frontend.SearchPage
	switch b.Mode {
	case "descriptive":
		source, ok := i.host.Experience.(frontend.DescriptiveSearcher)
		if !ok || !source.DescriptiveSearchAvailable() || !i.aiSearchAvailable() {
			problem(w, http.StatusServiceUnavailable, "policy", "feature_unavailable")
			return
		}
		p, e = source.DescriptiveSearch(r.Context(), v, requestDevice(r), b.Query, iq)
	case "fast":
		if incompatible {
			p.Continuation = frontend.ContinuationExhausted
		} else {
			p, e = req.Read(i.host.Experience.NoProviderWait(r.Context()), i.host.Experience, v, requestDevice(r))
		}
		p.Page.Items = p.Page.Items[:min(len(p.Page.Items), iq.Limit)]
		if targetView != nil {
			markLandscapeTitles(p.Page.Items, *targetView)
		}
	default:
		problem(w, 400, "request", "invalid_search_mode")
		return
	}
	if e != nil {
		fail(w, e, r)
		return
	}
	if b.Mode == "descriptive" && incompatible {
		p.Page.Items = []frontend.Title{}
	} else if b.Mode == "descriptive" && targetView != nil {
		isPluginView := targetView.PluginID != "" || targetView.KindKey != ""
		var libMembers map[frontend.RatingKey]bool
		var libScoped bool
		if !isPluginView && targetView.LibraryID != 0 && len(p.Page.Items) > 0 {
			if sr, ok := i.host.Experience.(frontend.LibraryScopeReader); ok {
				keys := make([]frontend.RatingKey, len(p.Page.Items))
				for idx, it := range p.Page.Items {
					keys[idx] = it.Key
				}
				if m, ok, err := sr.LibraryMembers(r.Context(), targetView.LibraryID, keys); err == nil && ok {
					libMembers, libScoped = m, true
				}
			}
		}
		kept := p.Page.Items[:0]
		for _, item := range p.Page.Items {
			match := false
			if isPluginView {
				match = targetView.LibraryID != 0 && item.LibraryID == targetView.LibraryID
			} else if targetView.LibraryID != 0 && item.LibraryID != 0 {
				match = item.LibraryID == targetView.LibraryID
			} else {
				match = targetView.Type == "" || item.Type == targetView.Type
			}
			if libScoped && !item.Key.IsLocalPersonalKey() && !libMembers[item.Key] {
				match = false
			}
			if match && (kindLibrary == 0 || item.LibraryID == kindLibrary) && len(kept) < n {
				kept = append(kept, item)
			}
		}
		p.Page.Items = kept
		markLandscapeTitles(p.Page.Items, *targetView)
	} else if b.Mode == "descriptive" && kindLibrary != 0 {
		// Descriptive search for a plugin kind keeps only that library.
		kept := p.Page.Items[:0]
		for _, item := range p.Page.Items {
			if item.LibraryID == kindLibrary && len(kept) < n {
				kept = append(kept, item)
			}
		}
		p.Page.Items = kept
	}
	ts, e := i.titles(r, v, t, p.Page.Items)
	if e != nil {
		fail(w, e, r)
		return
	}
	out := object{"query": b.Query, "generation": b.Generation, "items": ts, "continuation": p.Continuation}
	if b.Mode == "descriptive" {
		out["descriptive"] = descriptiveWire(p.Descriptive)
	}
	send(w, 200, out)
}
func (i *instance) interactions(w http.ResponseWriter, r *http.Request) {
	v, _, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	var b struct {
		Interactions []struct {
			ReceiptToken, Kind  string
			OccurredAt          time.Time
			VisibleMilliseconds int
		}
	}
	if body(r, &b) != nil || len(b.Interactions) > 100 {
		problem(w, 400, "request", "invalid_request")
		return
	}
	reporter, ok := i.host.Experience.(frontend.RowInteractionReporter)
	if !ok {
		i.unavailable(w, r)
		return
	}
	for _, x := range b.Interactions {
		kind := frontend.RowInteractionKind("")
		switch x.Kind {
		case "visible":
			if x.ReceiptToken == "" {
				problem(w, http.StatusBadRequest, "request", "receipt_required")
				return
			}
			kind = frontend.RowImpression
		case "selected":
			kind = frontend.RowClick
		case "played":
			kind = frontend.RowPlay
		default:
			problem(w, 400, "request", "invalid_interaction")
			return
		}
		if e = reporter.ReportRowInteraction(r.Context(), frontend.RowInteraction{Viewer: v, Device: requestDevice(r), Protocol: "vela", Handle: x.ReceiptToken, Kind: kind}); e != nil {
			fail(w, e, r)
			return
		}
	}
	send(w, 200, object{"accepted": true})
}
func (i *instance) watch(w http.ResponseWriter, r *http.Request) {
	received, _ := r.Context().Value(requestReceivedKey{}).(time.Time)
	if received.IsZero() {
		received = i.serverNow()
	}
	v, _, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	k, e := key(r)
	if e != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	var b struct {
		Played           *bool    `json:"played"`
		PositionSeconds  *float64 `json:"positionSeconds"`
		ObservedAt       string   `json:"observedAt"`
		Offline          bool     `json:"offline"`
		Favorite         *bool    `json:"favorite"`
		Watchlisted      *bool    `json:"watchlisted"`
		ContinueWatching *bool    `json:"continueWatching"`
		NotInterested    *bool    `json:"notInterested"`
		ThumbsUp         *bool    `json:"thumbsUp"`
	}
	if body(r, &b) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	hasPlaybackChange := b.Played != nil || b.PositionSeconds != nil
	if (!b.Offline && (b.PositionSeconds != nil || b.ObservedAt != "")) ||
		(b.Offline && (!hasPlaybackChange || (b.Played != nil && !*b.Played))) {
		problem(w, 400, "request", "unsupported_watch_change")
		return
	}
	if !hasPlaybackChange && b.Favorite == nil && b.Watchlisted == nil &&
		b.ContinueWatching == nil && b.NotInterested == nil && b.ThumbsUp == nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	if b.Favorite != nil && !i.offersFavorites() {
		i.unavailable(w, r)
		return
	}
	if b.ContinueWatching != nil && *b.ContinueWatching {
		problem(w, 400, "request", "invalid_request")
		return
	}
	markNotInterested := b.NotInterested != nil && *b.NotInterested
	like := b.ThumbsUp != nil && *b.ThumbsUp
	if markNotInterested && like {
		problem(w, 400, "request", "invalid_request")
		return
	}
	if b.NotInterested != nil || b.ThumbsUp != nil {
		// Distinct idempotency keys can race on the same viewer and title.
		// Serialize the coupled writes, including the read of the prior like.
		lock := &i.preferenceWrites[(uint64(v.ID)+uint64(k))%uint64(len(i.preferenceWrites))]
		lock.Lock()
		defer lock.Unlock()
	}
	ctx := r.Context()
	exp := i.host.Experience
	detail, e := exp.Item(ctx, frontend.ItemRequest{Viewer: v, Device: requestDevice(r), Key: k})
	if e != nil {
		fail(w, e, r)
		return
	}
	if b.Offline {
		observed, err := time.Parse(time.RFC3339Nano, b.ObservedAt)
		var position time.Duration
		ok := true
		if b.PositionSeconds != nil {
			position, ok = seconds(*b.PositionSeconds)
		}
		if err != nil || !ok || position < 0 || observed.Before(time.Unix(0, 0)) {
			problem(w, 400, "request", "invalid_request")
			return
		}
		writer, ok := exp.(frontend.OfflineProgressWriter)
		if !ok {
			i.unavailable(w, r)
			return
		}
		duration := detail.UserData.Duration
		if duration <= 0 {
			duration = detail.Title.Runtime
		}
		origin := frontend.WatchOrigin{Surface: "vela", ClientID: requestDevice(r).ID, HistoryTitle: &detail.Title}
		e = writer.SetOfflineProgress(frontend.WithWatchOrigin(ctx, origin), v, k, frontend.OfflineProgress{
			Position: position, Duration: duration, ObservedAt: observed, ReceivedAt: received,
			Played: b.Played != nil && *b.Played,
		})
	} else if b.Played != nil {
		if *b.Played {
			e = i.host.Experience.SetPlayed(r.Context(), v, k)
		} else {
			e = i.host.Experience.SetUnplayed(r.Context(), v, k)
		}
	}
	if e == nil && b.Favorite != nil {
		e = i.host.Experience.SetFavorite(r.Context(), v, k, *b.Favorite)
	}
	if e == nil && b.Watchlisted != nil {
		e = i.host.Experience.SetWatchlist(r.Context(), v, k, *b.Watchlisted)
		if errors.Is(e, frontend.ErrWatchlistTraktPending) {
			w.Header().Set("X-Ether-Trakt-Pending", "true")
			e = nil
		}
	}
	if e == nil && b.ContinueWatching != nil {
		if !k.IsPluginKey() && (k.Kind() == frontend.KindPlaylist || k.Kind() == frontend.KindCollection || k.Kind() == frontend.KindSmart) {
			problem(w, 400, "request", "invalid_request")
			return
		}
		target := k
		if detail.Title.Type == frontend.TypeEpisode || k.Kind() == frontend.KindEpisode {
			if detail.Title.ShowKey != 0 {
				target = detail.Title.ShowKey
			}
		}
		e = i.host.Experience.RemoveFromContinue(r.Context(), v, target)
	}
	clearLike := (b.ThumbsUp != nil && !like) || (markNotInterested && thumbsUp(detail.UserData))
	if e == nil && clearLike {
		e = exp.SetLikes(ctx, v, k, nil)
	}
	if e == nil && (b.NotInterested != nil || like) {
		e = exp.SetNotInterested(ctx, v, k, markNotInterested)
	}
	if e == nil && like {
		e = exp.SetLikes(ctx, v, k, b.ThumbsUp)
	}
	if e != nil {
		fail(w, e, r)
		return
	}
	states, e := exp.UserData(ctx, v, []frontend.RatingKey{k})
	if e != nil {
		fail(w, e, r)
		return
	}
	state := states[k]
	state.IsFavorite = state.IsFavorite && i.offersFavorites()
	send(w, 200, object{"accepted": true, "watch": watchWire(state)})
}

// Older experience implementations omit the status after a successful read.
func descriptiveWire(status *frontend.DescriptiveSearchStatus) object {
	state := frontend.DescriptiveReady
	if status != nil {
		state = status.State
	}
	retry := object{"allowed": false}
	if state == frontend.DescriptivePartial || state == frontend.DescriptivePending || state == frontend.DescriptiveBusy || state == frontend.DescriptiveFailed {
		seconds := 2
		if state == frontend.DescriptiveFailed {
			seconds = 60
		}
		if status != nil && status.RetryAfterSeconds > 0 {
			seconds = status.RetryAfterSeconds
		}
		retry = object{"allowed": true, "afterSeconds": seconds}
	}
	return object{"state": state, "retry": retry}
}

// searchKinds lists the result kinds a viewer can filter search by: movies,
// shows, and every plugin library kind the viewer can open. Plugin kinds are
// keyed "<pluginID>/<kindKey>" and labelled with their library's name.
func (i *instance) searchKinds(r *http.Request, v *frontend.Viewer) ([]object, map[string]frontend.LibraryID) {
	kinds := []object{{"id": "movie", "label": "Movies"}, {"id": "show", "label": "Shows"}}
	libs := map[string]frontend.LibraryID{}
	if v == nil {
		return kinds, libs
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return kinds, libs
	}
	for _, view := range views {
		if view.PluginID == "" || view.KindKey == "" || view.LibraryID == 0 {
			continue
		}
		id := view.PluginID + "/" + view.KindKey
		if _, seen := libs[id]; seen {
			continue
		}
		libs[id] = view.LibraryID
		kinds = append(kinds, object{"id": id, "label": view.Name})
	}
	return kinds, libs
}

// viewForLibrary returns the viewer's published view id for a library.
func (i *instance) viewForLibrary(r *http.Request, v *frontend.Viewer, lib frontend.LibraryID) string {
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return ""
	}
	for _, view := range views {
		if view.LibraryID == lib {
			return view.ID
		}
	}
	return ""
}

// RowOffered determines which assembled rows Vela exposes under its settings.
func RowOffered(settings map[string]any, kind string, purpose frontend.RowPurpose) bool {
	return (offersFavorites(settings) || kind != "favorites") && (offersPlaylists(settings) || purpose != "playlist")
}

func offersFeaturedBanner(settings map[string]any) bool {
	enabled, set := settings["featuredBanner"].(bool)
	return !set || enabled
}
