package silo

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

func notFound(w http.ResponseWriter) {
	problem(w, http.StatusNotFound, "https://siloserver.org/docs/api/v2/problems/not_found", "Not Found", "The requested resource was not found.")
}

func titleDTO(t frontend.Title, state frontend.WatchStatus) map[string]any {
	id := ids.RatingKeyGUID(t.Key)
	kind := map[frontend.MediaType]string{"movie": "movie", "show": "series", "season": "season", "episode": "episode"}[t.Type]
	out := map[string]any{"content_id": id, "title": t.Title, "type": kind, "overview": t.Summary, "year": t.Year, "runtime": int(t.Runtime.Minutes()), "genres": nonNil(t.Genres), "keywords": nonNil(t.Keywords), "studios": nonNil(t.Studios), "rating_tmdb": t.Rating, "status": "matched", "user_state": map[string]any{"played": state.ViewCount > 0, "is_favorite": state.IsFavorite, "in_watchlist": state.InWatchlist, "not_interested": state.IsNotInterested}}
	if t.ContentRating != "" {
		out["content_rating"] = contentrating.Prefixed(t.ContentRating)
	}
	if t.Language != "" {
		out["original_language"] = t.Language
	}
	if date := cmp.Or(t.EpisodeAirDate, t.Released); !date.IsZero() {
		out["release_date"] = date.Format("2006-01-02")
	}
	if t.Type == "show" && t.Status != "" {
		out["show_status"] = strings.ReplaceAll(strings.ToLower(t.Status), " ", "_")
	}
	if t.Type == "show" && !t.LastAirDate.IsZero() {
		out["last_air_date"] = t.LastAirDate.Format("2006-01-02")
	}
	if t.Type == "movie" || t.Type == "episode" {
		out["play_content_id"] = id
	}
	// Progress is not part of a title: in-progress home cards add it
	// (sectionCards), and item pages carry it on the user_data rollup.
	if t.ShowKey != 0 {
		out["series_id"] = ids.RatingKeyGUID(t.ShowKey)
		out["series_title"] = t.ShowTitle
	}
	if t.Type == "season" || t.Type == "episode" {
		out["season_number"] = t.Season
	}
	if t.Type == "episode" {
		out["episode_number"] = t.Episode
	}
	return out
}

func (i *instance) titleDTO(r *http.Request, t frontend.Title, state frontend.WatchStatus) map[string]any {
	out := titleDTO(t, state)
	summary, _ := i.host.ReleaseSummary(r.Context(), t, i.host.BrowseClock(), r.Header.Get("Accept-Language"))
	out["overview"] = summary
	return out
}

const liveCardCap = 4096

type liveChannelCardMeta struct {
	title    string
	overview string
	runtime  int
}

func isLiveChannelFileID(fileID string) bool {
	n, err := ids.ParseDecimal(fileID)
	return err == nil && n > compactSplit && n <= 1<<31-1
}

func (i *instance) liveChannelFileID(ctx context.Context, channelGUID, channelID string) (string, error) {
	if _, err := ids.ParseGUID(ids.Channel, channelGUID); err != nil {
		return "", err
	}
	if wire, err := i.legacyWireID(ctx, "live-channel", channelGUID); wire != "" || err != nil {
		return wire, err
	}
	// Channel publication already assigns a unique numeric identity for the
	// Xtream lineup. Reuse that existing identity in Silo's live file range.
	published, err := i.host.IDs.LookupCompactBatch(ctx, "xtream", "channel", []string{channelID})
	if err != nil {
		return "", err
	}
	id := int64(published[channelID])
	if id <= 0 || id > (1<<31)-1-derivedStart {
		return "", ids.ErrInvalid
	}
	wire := derivedStart + id
	legacy, err := i.host.IDs.Resolve(ctx, "silo", "live-channel", int32(wire-compactSplit))
	if err == nil && legacy != channelGUID {
		return "", ids.ErrInvalid
	}
	if err != nil && !errors.Is(err, frontend.ErrNotFound) {
		return "", err
	}
	return ids.Decimal(wire), nil
}

func (i *instance) rememberLiveCard(channelGUID string, meta liveChannelCardMeta) {
	if i == nil {
		return
	}
	i.liveMu.Lock()
	defer i.liveMu.Unlock()
	if i.liveCards == nil {
		i.liveCards = map[string]liveChannelCardMeta{}
	}
	// At the cap, drop one entry rather than the whole map: wiping it made every
	// card already on screen lose its metadata at once.
	if _, ok := i.liveCards[channelGUID]; !ok && len(i.liveCards) >= liveCardCap {
		for k := range i.liveCards {
			delete(i.liveCards, k)
			break
		}
	}
	i.liveCards[channelGUID] = meta
}

func (i *instance) rememberedLiveCard(channelGUID string) (liveChannelCardMeta, bool) {
	if i == nil {
		return liveChannelCardMeta{}, false
	}
	i.liveMu.Lock()
	defer i.liveMu.Unlock()
	meta, ok := i.liveCards[channelGUID]
	return meta, ok
}

// paintLiveCardArtwork gives On Now cards their channel's artwork, the same
// grant the channel's detail page issues. Without it every live card was a
// blank tile with a TV glyph.
func (i *instance) paintLiveCardArtwork(r *http.Request, credential string, row frontend.Row, items []any) {
	if i.host.ImageGrants == nil {
		return
	}
	channels := make(map[string]*frontend.RowLiveChannel, len(items))
	var channelIDs []string
	for _, entry := range row.Entries {
		ch := entry.LiveChannel
		if entry.Kind != frontend.RowEntryLiveChannel || ch == nil || len(ch.Images) == 0 {
			continue
		}
		guid, err := ids.StringGUID(ids.Channel, ch.ID)
		if err == nil {
			channels[guid] = ch
			channelIDs = append(channelIDs, ch.ID)
		}
	}
	ctx := r.Context()
	if batch, ok := i.host.ImageGrants.(frontend.ChannelArtworkGrantBatch); ok {
		var err error
		ctx, err = batch.PrepareChannelArtwork(ctx, credential, channelIDs)
		if err != nil {
			return
		}
	}
	prefix := i.pathPrefix(r)
	for _, raw := range items {
		card, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		guid, _ := card["content_id"].(string)
		ch := channels[guid]
		if ch == nil {
			continue
		}
		for _, img := range ch.Images {
			if img.Path == "" {
				continue
			}
			grant, err := i.host.ImageGrants.Issue(ctx, frontend.ImageGrantRequest{Credential: credential, Device: device(r), Channel: ch.ID, Image: img})
			if err != nil || grant == "" {
				continue
			}
			path := prefix + "/api/v2/images/" + grant
			card["backdrop_url"], card["poster_url"] = path, path
			break
		}
	}
}

// viewerZone is the time zone a request names with ?timezone=, or nil. The
// server's own zone says nothing about where the viewer watches.
func viewerZone(r *http.Request) *time.Location {
	if zone := r.URL.Query().Get("timezone"); zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			return loc
		}
	}
	return nil
}

func (i *instance) buildLiveChannelCards(row frontend.Row, zone *time.Location) []any {
	items := make([]any, 0, len(row.Entries))
	for _, entry := range row.Entries {
		if entry.Kind != frontend.RowEntryLiveChannel || entry.LiveChannel == nil {
			continue
		}
		ch := entry.LiveChannel
		id, err := ids.StringGUID(ids.Channel, ch.ID)
		if err != nil {
			continue
		}
		title := ch.Name
		channel := ch.Name
		if ch.Number != "" {
			channel = strings.TrimSpace(ch.Number + " " + ch.Name)
		}
		runtime := 0
		if ch.Current != nil {
			if ch.Current.Title != "" {
				title = ch.Current.Title
			}
			if ch.Current.End.After(ch.Current.Start) {
				runtime = int(ch.Current.End.Sub(ch.Current.Start).Minutes())
			}
		}
		i.rememberLiveCard(id, liveChannelCardMeta{title: title, overview: channel, runtime: runtime})
		// The card names the channel once. The programme on air, its times and
		// the guide synopsis go in the overview, which the hero shows.
		onAir := ""
		if ch.Current != nil && ch.Current.Title != "" {
			onAir = ch.Current.Title
			// Airtimes only in a zone the viewer named: the server's zone
			// would show a viewer elsewhere the wrong hour.
			if zone != nil && ch.Current.End.After(ch.Current.Start) {
				onAir += " · " + ch.Current.Start.In(zone).Format("15:04") + "–" + ch.Current.End.In(zone).Format("15:04")
			}
			if summary := strings.TrimSpace(ch.Current.Summary); summary != "" {
				onAir += "\n" + summary
			}
		}
		items = append(items, map[string]any{
			"content_id": id, "play_content_id": id, "title": ch.Name, "type": "movie",
			"overview": onAir, "year": 0, "runtime": runtime,
			"genres": []string{}, "keywords": []string{}, "studios": []string{},
			"rating_tmdb": float64(0), "status": "matched", "series_title": "",
			"item_source": "live",
			"user_state":  map[string]any{"played": false, "is_favorite": false, "in_watchlist": false, "not_interested": false},
		})
	}
	return items
}

func siloKeywordRow(title string) bool {
	return strings.EqualFold(title, "Top Rated") || strings.HasPrefix(strings.ToLower(title), "top rated ")
}

func streamTitle(stream frontend.StreamInfo) string {
	if stream.Title != "" {
		return stream.Title
	}
	return stream.CodecLongName
}

// siloAudioLanguage is Silo's wire form of a probed audio language. The
// shared probe leaves undetermined and rejected tags empty so it matches
// ffprobe; Silo still reports that untagged stream as "und".
func siloAudioLanguage(language string) string {
	if language == "" {
		return "und"
	}
	return language
}

// estimatedAudioStreams stands in for an unprobed version's tracks. Each entry
// carries only a language, at the position the offer resolves on playback.
func estimatedAudioStreams(target frontend.SourceOfferTarget) []frontend.StreamInfo {
	if target.EstimatedAudio == "" {
		return nil
	}
	var out []frontend.StreamInfo
	for _, language := range strings.Split(target.EstimatedAudio, ",") {
		out = append(out, frontend.StreamInfo{Type: "audio", Language: language})
	}
	return out
}

// audioPreference is the shared no-choice chain: the viewer's saved
// languages (their row, otherwise user 0), then the catalog language, then
// the title original. PreferOriginal ranks the original first. The file
// default is only the last resort inside PickAudio. A nil host hook leaves
// the caller on the file default flag.
func (i *instance) audioPreference(ctx context.Context, v *frontend.Viewer, original string) ([]string, bool) {
	if i.host.AudioOrder == nil {
		return nil, false
	}
	var audio []string
	preferOriginal := false
	if i.host.TrackPreferences != nil && v != nil {
		if prefs, err := i.host.TrackPreferences.Get(ctx, v); err == nil {
			audio = prefs.AudioLanguages
			preferOriginal = prefs.PreferOriginal
		}
	}
	server := ""
	if i.host.MetadataLanguage != nil {
		server = i.host.MetadataLanguage()
	}
	return i.host.AudioOrder(audio, server, original, preferOriginal), true
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
func (i *instance) views(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	items := make([]any, 0, len(views)+1)
	published := false
	for n, view := range views {
		if view.ID == nowAvailableLibraryID {
			published = true
		}
		kind := "movies"
		if view.Type == "show" {
			kind = "series"
		}
		wire, err := i.wireID(r.Context(), "library", view.ID)
		if err != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		items = append(items, map[string]any{"id": wire, "name": view.Name, "type": kind, "sort_order": n + 1})
	}
	if lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary); ok {
		if visible, err := lib.CatchUpLibraryVisible(r.Context(), v); err == nil && visible {
			items = append(items, map[string]any{"id": catchUpLibraryWireID, "name": frontend.CatchUpPresentationFor(r.Header.Get("Accept-Language")).Library, "type": "series", "sort_order": len(items) + 1})
		}
	}
	if !published {
		name, err := i.nowAvailableName(r, v)
		if err != nil {
			sectionReadError(w, err)
			return
		}
		if name != "" {
			items = append([]any{map[string]any{"id": nowAvailableLibraryID, "name": name, "type": "mixed", "sort_order": 0}}, items...)
		}
	}
	reply(w, 200, map[string]any{"items": items})
}

// pluginLibraryRows serves a plugin library's own rows (as Vela's library
// page does). The shared library placement does not know plugin views, so
// without this a plugin library's tab answered 503 and the app showed it as
// empty. ok is false for ordinary libraries.
func (i *instance) pluginLibraryRows(r *http.Request, v *frontend.Viewer, placement frontend.Placement, view string, limit int) (frontend.PluginShelfRows, bool, error) {
	if placement != frontend.PlacementLibrary || view == "" {
		return frontend.PluginShelfRows{}, false, nil
	}
	reader, ok := i.host.Experience.(frontend.PluginLibraryRowsReader)
	if !ok {
		return frontend.PluginShelfRows{}, false, nil
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return frontend.PluginShelfRows{}, false, nil
	}
	plugin := false
	for _, candidate := range views {
		if candidate.ID == view {
			plugin = candidate.PluginID != "" || candidate.KindKey != ""
			break
		}
	}
	if !plugin {
		return frontend.PluginShelfRows{}, false, nil
	}
	result, err := reader.PluginLibraryRows(frontend.WithPluginLibraryOpen(r.Context()), v, device(r), view, "")
	if err != nil {
		return frontend.PluginShelfRows{}, true, err
	}
	if limit > 0 {
		rows := result.Rows
		for n := range rows {
			if len(rows[n].Items) > limit {
				rows[n].Items = rows[n].Items[:limit]
				rows[n].More = true
			}
			if len(rows[n].Entries) > limit {
				rows[n].Entries = rows[n].Entries[:limit]
				rows[n].More = true
			}
		}
	}
	return result, true, nil
}

func (i *instance) logSectionError(stage string, placement frontend.Placement, view, row string, err error) {
	if i.host.Log != nil {
		i.host.Log.Warn("silo section unavailable", "stage", stage, "placement", placement, "view", view, "row", row, "err", err)
	}
}

func (i *instance) sections(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	layout := strings.HasSuffix(r.URL.Path, "/layout")
	rowID := r.PathValue("id")
	view := r.PathValue("library")
	limit, include, err := sectionLimits(r, layout, view == "")
	if err != nil {
		problem(w, 422, "https://siloserver.org/docs/api/v2/problems/validation_failed", "Unprocessable Entity", err.Error())
		return
	}
	if isCatchUpLibrary(view) {
		i.catchUpSections(w, r, v, credential, layout, rowID, limit)
		return
	}
	var freshness frontend.PageFreshness
	if i.host.PageFreshness != nil {
		freshness = i.host.PageFreshness()
	}
	var policyGen int64
	if source, ok := i.host.Experience.(interface {
		PolicyGeneration(context.Context) (int64, error)
	}); ok {
		policyGen, err = source.PolicyGeneration(r.Context())
		if err != nil {
			i.logSectionError("policy", frontend.PlacementHome, "", "", err)
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	placement, native, err := i.sectionPlacement(r, v, view)
	if err != nil {
		sectionReadError(w, err)
		return
	}
	cacheKey := siloSectionKey(v, freshness, policyGen, device(r), i.pathPrefix(r), r.URL.RequestURI())
	watchStamp := siloSectionWatchStamp(freshness)
	if !layout && rowID == "" {
		if cached, hit, stale := i.cachedSectionsSWR(cacheKey); hit {
			watchChanged := cached.continueDirty || cached.watchStamp != watchStamp
			if watchChanged {
				if placement == frontend.PlacementHome {
					// Fast in-place splice: rebuild ONLY home.continue (~100ms) instead
					// of throwing away all 15 shelves and eating a 6s cold rebuild.
					if cwSections, _, cwPartial, cwOK, cwErr := i.buildSectionPageErr(r, v, credential, placement, native, view, limit, false, "home.continue"); cwErr == nil && cwOK {
						spliced := spliceHomeContinueSection(cached.sections, cwSections)
						raw, gz := encodeSectionPayload(spliced)
						cached.sections = spliced
						cached.rawJSON = raw
						cached.gzipJSON = gz
						if !cwPartial {
							i.updateSectionsSplice(cacheKey, watchStamp, spliced, raw, gz)
						}
					}
				}
				stale = true
			}
			if stale && i.beginSectionRefresh(cacheKey) {
				refreshReq := r.Clone(context.WithoutCancel(r.Context()))
				go func() {
					defer i.endSectionRefresh(cacheKey)
					bgCtx, cancel := context.WithTimeout(reqmemo.With(frontend.WithRequestMemo(refreshReq.Context())), 25*time.Second)
					defer cancel()
					bgReq := refreshReq.WithContext(bgCtx)
					bgGen := i.sectionsGeneration(v.ID)
					bgWatch := watchStamp
					if i.host.PageFreshness != nil {
						bgWatch = siloSectionWatchStamp(i.host.PageFreshness())
					}
					if sections, impressions, partial, ok := i.buildSectionPage(bgReq, v, credential, placement, native, view, limit, false, ""); ok && !partial {
						i.storeSections(cacheKey, v.ID, bgGen, bgWatch, sections, impressions)
					}
				}()
			}
			if len(cached.rawJSON) > 0 {
				writeJSONBytes(w, r, 200, cached.rawJSON, cached.gzipJSON)
			} else {
				reply(w, 200, map[string]any{"sections": cached.sections})
			}
			i.recordDeliveredRows(v, cached.impressions)
			return
		}
		ctx, _, _ := i.host.TrackBrowseExpiry(r.Context())
		r = r.WithContext(ctx)
		// Coalesce concurrent or retried cold builds for the same page key so
		// a client retry joins the in-flight build instead of restarting it.
		fl, leader := i.joinSectionFlight(cacheKey)
		if leader {
			go func() {
				buildReq := r.Clone(context.WithoutCancel(r.Context()))
				bgCtx, cancel := context.WithTimeout(reqmemo.With(frontend.WithRequestMemo(buildReq.Context())), 25*time.Second)
				defer cancel()
				bgCtx, bgExpiry, bgCanCache := i.host.TrackBrowseExpiry(bgCtx)
				bgReq := buildReq.WithContext(bgCtx)
				bgGen := i.sectionsGeneration(v.ID)
				bgWatch := watchStamp
				if i.host.PageFreshness != nil {
					bgWatch = siloSectionWatchStamp(i.host.PageFreshness())
				}
				sections, impressions, partial, ok, err := i.buildSectionPageErr(bgReq, v, credential, placement, native, view, limit, false, "")
				var raw, gz []byte
				if ok && err == nil {
					raw, gz = encodeSectionPayload(sections)
					if !partial && bgCanCache && !bgExpiry.Partial() {
						i.storeSectionsEncoded(cacheKey, v.ID, bgGen, bgWatch, sections, impressions, raw, gz, bgExpiry.Until())
					}
				}
				fl.sections, fl.rawJSON, fl.gzipJSON, fl.impressions = sections, raw, gz, impressions
				fl.ok, fl.err = ok, err
				i.finishSectionFlight(cacheKey, fl)
			}()
		}
		select {
		case <-fl.done:
		case <-r.Context().Done():
			sectionReadError(w, r.Context().Err())
			return
		}
		if fl.err != nil {
			i.logSectionError("rows", placement, native, "", fl.err)
			sectionReadError(w, fl.err)
			return
		}
		if !fl.ok {
			http.Error(w, "Unavailable", 503)
			return
		}
		if len(fl.rawJSON) > 0 {
			writeJSONBytes(w, r, 200, fl.rawJSON, fl.gzipJSON)
		} else {
			reply(w, 200, map[string]any{"sections": fl.sections})
		}
		i.recordDeliveredRows(v, fl.impressions)
		return
	}
	gen := i.sectionsGeneration(v.ID)
	fetchLimit := 0
	if !layout && rowID == "" {
		fetchLimit = limit
	}
	projected, partial, err := i.readProjectedSections(r, v, placement, native, fetchLimit, rowID)
	if err != nil {
		i.logSectionError("rows", placement, native, "", err)
		sectionReadError(w, err)
		return
	}
	projected, views, viewsFailed := i.filterProjectedSections(r.Context(), v, projected)
	if viewsFailed {
		partial = true
	}
	if rowID != "" && len(projected) == 0 {
		if partial {
			http.Error(w, "Unavailable", 503)
		} else {
			notFound(w)
		}
		return
	}
	var later []projectedSection
	if layout {
		n := min(include, len(projected))
		projected, later = projected[:n], projected[n:]
	}
	if view == "" && rowID == "" {
		projected, err = i.fillNextUp(r, v, projected, limit)
		if err != nil {
			i.logSectionError("next-up", placement, native, "", err)
			partial = true
		}
	}
	var entries []any
	if layout {
		entries = make([]any, 0, len(projected)+len(later))
		for _, list := range [][]projectedSection{projected, later} {
			for _, section := range list {
				entries = append(entries, section.metadata)
			}
		}
	}
	sections, impressions, buildPartial, ok := i.renderProjectedSections(r, v, credential, placement, native, view, limit, layout, rowID, projected, views)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	if buildPartial {
		partial = true
	}
	switch {
	case layout:
		body := map[string]any{"sections": entries}
		if view == "" {
			body["included_sections"] = sections
		}
		reply(w, 200, body)
	case rowID != "":
		if len(sections) == 0 {
			if partial {
				http.Error(w, "Unavailable", 503)
			} else {
				notFound(w)
			}
			return
		}
		reply(w, 200, sections[0])
	default:
		raw, gz := encodeSectionPayload(sections)
		if !partial {
			i.storeSectionsEncoded(cacheKey, v.ID, gen, watchStamp, sections, impressions, raw, gz)
		}
		if len(raw) > 0 {
			writeJSONBytes(w, r, 200, raw, gz)
		} else {
			reply(w, 200, map[string]any{"sections": sections})
		}
	}
	i.recordDeliveredRows(v, impressions)
}

const (
	siloSectionTTL      = 5 * time.Minute
	siloSectionStaleTTL = 2 * time.Hour
)

func (i *instance) buildSectionPage(r *http.Request, v *frontend.Viewer, credential string, placement frontend.Placement, native, view string, limit int, layout bool, rowID string) ([]any, []frontend.NeutralImpression, bool, bool) {
	sections, impressions, partial, ok, err := i.buildSectionPageErr(r, v, credential, placement, native, view, limit, layout, rowID)
	return sections, impressions, partial, ok && err == nil
}

func (i *instance) buildSectionPageErr(r *http.Request, v *frontend.Viewer, credential string, placement frontend.Placement, native, view string, limit int, layout bool, rowID string) ([]any, []frontend.NeutralImpression, bool, bool, error) {
	fetchLimit := 0
	if !layout && rowID == "" {
		fetchLimit = limit
	}
	projected, partial, err := i.readProjectedSections(r, v, placement, native, fetchLimit, rowID)
	if err != nil {
		return nil, nil, true, false, err
	}
	projected, views, viewsFailed := i.filterProjectedSections(r.Context(), v, projected)
	if viewsFailed {
		partial = true
	}
	if view == "" && rowID == "" {
		var fillErr error
		projected, fillErr = i.fillNextUp(r, v, projected, limit)
		if fillErr != nil {
			i.logSectionError("next-up", placement, native, "", fillErr)
			partial = true
		}
	}
	sections, impressions, buildPartial, ok := i.renderProjectedSections(r, v, credential, placement, native, view, limit, layout, rowID, projected, views)
	return sections, impressions, partial || buildPartial, ok, nil
}

type siloSectionFlight struct {
	done        chan struct{}
	sections    []any
	rawJSON     []byte
	gzipJSON    []byte
	impressions []frontend.NeutralImpression
	ok          bool
	err         error
}

func (i *instance) joinSectionFlight(key string) (*siloSectionFlight, bool) {
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	if i.sectionsFlights == nil {
		i.sectionsFlights = map[string]*siloSectionFlight{}
	}
	if existing, ok := i.sectionsFlights[key]; ok {
		return existing, false
	}
	fl := &siloSectionFlight{done: make(chan struct{})}
	i.sectionsFlights[key] = fl
	return fl, true
}

func (i *instance) finishSectionFlight(key string, fl *siloSectionFlight) {
	i.sectionsMu.Lock()
	if i.sectionsFlights[key] == fl {
		delete(i.sectionsFlights, key)
	}
	i.sectionsMu.Unlock()
	close(fl.done)
}

func (i *instance) renderProjectedSections(r *http.Request, v *frontend.Viewer, credential string, placement frontend.Placement, native, view string, limit int, layout bool, rowID string, projected []projectedSection, views []frontend.View) ([]any, []frontend.NeutralImpression, bool, bool) {
	partial := false
	for n := range projected {
		section := &projected[n]
		if limit > 0 && !section.collection {
			section.trim(limit)
		}
	}
	var pageTitles, collectionTitles []frontend.Title
	seenKey := map[frontend.RatingKey]bool{}
	for _, section := range projected {
		if section.collection {
			for _, entry := range section.row.Entries {
				if c := entry.Collection; entry.Kind == frontend.RowEntryCollection && c != nil && !seenKey[c.Key] {
					seenKey[c.Key] = true
					collectionTitles = append(collectionTitles, frontend.Title{Key: c.Key, Type: "boxset"})
				}
			}
			continue
		}
		for _, title := range rowTitles(section.row) {
			if !seenKey[title.Key] {
				seenKey[title.Key] = true
				pageTitles = append(pageTitles, title)
			}
		}
	}
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), pageTitles, i.host.BrowseClock()))
	pageKeys := make([]frontend.RatingKey, 0, len(pageTitles))
	for _, title := range pageTitles {
		pageKeys = append(pageKeys, title.Key)
	}
	if len(pageKeys) > 0 {
		if states, e := i.host.Experience.UserData(r.Context(), v, pageKeys); e != nil {
			i.logSectionError("user-data", placement, view, "", e)
		} else {
			overlays, batched := i.editionOverlays(r, v, pageKeys)
			artwork := i.sectionArtwork(r, v, credential, pageTitles)
			r = r.WithContext(context.WithValue(r.Context(), sectionPrepKey{}, sectionPrep{states: states, artwork: artwork, overlays: overlays, batched: batched}))
		}
	}
	collectionArt := i.sectionArtwork(r.WithContext(frontend.WithCollectionCardArtwork(r.Context())), v, credential, collectionTitles)
	sections := make([]any, 0, len(projected))
	var impressions []frontend.NeutralImpression
	for _, projectedSection := range projected {
		row := projectedSection.row
		if projectedSection.collection {
			if section := i.collectionSection(r, v, credential, row, views, collectionArt); section != nil {
				for key, value := range projectedSection.metadata {
					if key != "item_limit" {
						section[key] = value
					}
				}
				sections = append(sections, section)
			}
			continue
		}

		var items []any
		var e error
		if row.Purpose == frontend.RowLive {
			items = i.buildLiveChannelCards(row, viewerZone(r))
			i.paintLiveCardArtwork(r, credential, row, items)
			if len(items) == 0 {
				continue
			}
		} else {
			items, e = i.sectionCards(r, v, credential, row, view == "")
		}
		if e != nil {
			if r.Context().Err() != nil {
				return nil, nil, true, false
			}
			// One row that cannot be built must not take the whole page
			// down: the home still opens with the rows that did build.
			i.logSectionError("row", placement, native, row.ID, e)
			partial = true
			continue
		}
		section := make(map[string]any, len(projectedSection.metadata)+4)
		for key, value := range projectedSection.metadata {
			section[key] = value
		}
		section["items"] = items
		section["item_limit"] = len(items)
		if layout || rowID != "" || !row.ScanTruncated && (!row.More || row.RankedTop10) {
			section["total_count"] = max(len(items), projectedSection.count)
		}
		if limit > 0 && (layout || rowID != "") && projectedSection.more {
			section["has_more"] = true
		}

		if row.Purpose != frontend.RowLive && len(items) > 0 {
			impressions = append(impressions, deliveredSection(row, placement, len(sections), len(items)))
		}
		sections = append(sections, section)
	}
	return sections, impressions, partial, true
}

type siloSectionPage struct {
	at            time.Time
	until         time.Time
	watchStamp    frontend.PageFreshness
	continueDirty bool
	sections      []any
	rawJSON       []byte
	gzipJSON      []byte
	impressions   []frontend.NeutralImpression
}

func siloSectionStructuralFreshness(f frontend.PageFreshness) frontend.PageFreshness {
	// Keep structural/security inputs in the cache key (matching Vela's
	// bootstrapFreshness). Background Catalog/Availability/KindSync ticks and
	// per-viewer watch progress never bust the key into a cold 6s rebuild.
	return frontend.PageFreshness{
		Config: f.Config, Layout: f.Layout, Grants: f.Grants,
		Accounts: f.Accounts, Safety: f.Safety, Libraries: f.Libraries,
		Images: f.Images, Screens: f.Screens,
	}
}

func siloSectionWatchStamp(f frontend.PageFreshness) frontend.PageFreshness {
	return frontend.PageFreshness{
		Watch: f.Watch, Favorite: f.Favorite, Hidden: f.Hidden, Listed: f.Listed,
	}
}

func sectionMapID(sec any) string {
	m, ok := sec.(map[string]any)
	if !ok {
		return ""
	}
	id, _ := m["id"].(string)
	return id
}

func spliceHomeContinueSection(existing, freshContinue []any) []any {
	var replacement any
	for _, s := range freshContinue {
		if sectionMapID(s) == "home.continue" {
			replacement = s
			break
		}
	}
	if replacement == nil && len(freshContinue) > 0 {
		replacement = freshContinue[0]
	}
	out := make([]any, 0, len(existing)+1)
	replaced := false
	for _, s := range existing {
		if sectionMapID(s) == "home.continue" {
			if replacement != nil && !replaced {
				out = append(out, replacement)
				replaced = true
			}
			continue
		}
		out = append(out, s)
	}
	if replacement != nil && !replaced {
		out = append([]any{replacement}, out...)
	}
	return out
}

func encodeSectionPayload(sections []any) (raw, gz []byte) {
	b, err := json.Marshal(map[string]any{"sections": sections})
	if err != nil {
		return nil, nil
	}
	raw = append(b, '\n')
	if len(raw) >= 2048 {
		gz = compressGzip(raw)
	}
	return raw, gz
}

func validLiveChannelEntry(entry frontend.RowEntry) bool {
	if entry.Kind != frontend.RowEntryLiveChannel || entry.LiveChannel == nil {
		return false
	}
	_, err := ids.StringGUID(ids.Channel, entry.LiveChannel.ID)
	return err == nil
}

func liveChannelEntries(row frontend.Row) []frontend.RowEntry {
	entries := make([]frontend.RowEntry, 0, len(row.Entries))
	for _, entry := range row.Entries {
		if validLiveChannelEntry(entry) {
			entries = append(entries, entry)
		}
	}
	return entries
}

func countLiveChannelCards(row frontend.Row) int {
	n := 0
	for _, entry := range row.Entries {
		if validLiveChannelEntry(entry) {
			n++
		}
	}
	return n
}

func (i *instance) filterProjectedSections(ctx context.Context, v *frontend.Viewer, sections []projectedSection) ([]projectedSection, []frontend.View, bool) {
	var views []frontend.View
	var viewsLoaded, viewsFailed bool
	out := make([]projectedSection, 0, len(sections))
	for _, section := range sections {
		if section.collection {
			if !viewsLoaded {
				viewsLoaded = true
				var err error
				views, err = i.host.Experience.Views(ctx, v)
				if err != nil {
					viewsFailed = true
				}
			}
			if viewsFailed {
				continue
			}
			n := i.countCollectionCards(ctx, section.row, views)
			if n == 0 {
				continue
			}
			section.count = n
			section.metadata["item_limit"] = n
		} else if section.row.Purpose == frontend.RowLive {
			n := countLiveChannelCards(section.row)
			if n == 0 {
				continue
			}
			section.count = n
			section.metadata["item_limit"] = n
		}
		out = append(out, section)
	}
	return out, views, viewsFailed
}

func siloSectionKey(v *frontend.Viewer, fresh frontend.PageFreshness, policyGen int64, dev frontend.Device, prefix, uri string) string {
	id := int64(0)
	if v != nil {
		id = v.ID
	}
	return fmt.Sprintf("%d\n%v\n%d\n%s\n%s\n%s\n%s\n%s",
		id, siloSectionStructuralFreshness(fresh), policyGen, dev.ID, dev.Language, dev.Platform, prefix, uri)
}

func (i *instance) cachedSections(key string) (siloSectionPage, bool) {
	page, hit, stale := i.cachedSectionsSWR(key)
	return page, hit && !stale
}

func (i *instance) cachedSectionsSWR(key string) (siloSectionPage, bool, bool) {
	if i == nil {
		return siloSectionPage{}, false, false
	}
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	page, ok := i.sectionsCache[key]
	if !ok || (!page.until.IsZero() && !responseexpiry.Valid(page.until, i.host.BrowseClock())) {
		return siloSectionPage{}, false, false
	}
	age := time.Since(page.at)
	if age >= siloSectionStaleTTL {
		return siloSectionPage{}, false, false
	}
	return page, true, age >= siloSectionTTL
}

func (i *instance) beginSectionRefresh(key string) bool {
	if i == nil {
		return false
	}
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	if i.sectionsRefresh == nil {
		i.sectionsRefresh = map[string]bool{}
	}
	if i.sectionsRefresh[key] {
		return false
	}
	i.sectionsRefresh[key] = true
	return true
}

func (i *instance) endSectionRefresh(key string) {
	if i == nil {
		return
	}
	i.sectionsMu.Lock()
	delete(i.sectionsRefresh, key)
	i.sectionsMu.Unlock()
}

// storeSections keeps a page built from the viewer's state at generation
// gen; a page built across one of the viewer's own changes is not kept.
func (i *instance) storeSections(key string, viewerID int64, gen uint64, watchStamp frontend.PageFreshness, sections []any, impressions []frontend.NeutralImpression, until ...time.Time) {
	raw, gz := encodeSectionPayload(sections)
	i.storeSectionsEncoded(key, viewerID, gen, watchStamp, sections, impressions, raw, gz, until...)
}

func (i *instance) storeSectionsEncoded(key string, viewerID int64, gen uint64, watchStamp frontend.PageFreshness, sections []any, impressions []frontend.NeutralImpression, raw, gz []byte, until ...time.Time) {
	var exp time.Time
	if len(until) > 0 {
		exp = until[0]
	}
	if i == nil || (!exp.IsZero() && !responseexpiry.Valid(exp, i.host.BrowseClock())) {
		return
	}
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	if i.sectionsGen[viewerID] != gen {
		return
	}
	if i.sectionsCache == nil {
		i.sectionsCache = map[string]siloSectionPage{}
	}
	// Past the cap, drop expired pages, then the oldest: one busy viewer
	// must not empty every other viewer's pages.
	if len(i.sectionsCache) >= siloSectionPages {
		oldest, at := "", time.Time{}
		for k, page := range i.sectionsCache {
			if time.Since(page.at) >= siloSectionStaleTTL {
				delete(i.sectionsCache, k)
			} else if oldest == "" || page.at.Before(at) {
				oldest, at = k, page.at
			}
		}
		if len(i.sectionsCache) >= siloSectionPages {
			delete(i.sectionsCache, oldest)
		}
	}
	i.sectionsCache[key] = siloSectionPage{at: time.Now(), until: exp, watchStamp: watchStamp, sections: sections, rawJSON: raw, gzipJSON: gz, impressions: impressions}
}

func (i *instance) updateSectionsSplice(key string, watchStamp frontend.PageFreshness, sections []any, raw, gz []byte) {
	if i == nil {
		return
	}
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	page, ok := i.sectionsCache[key]
	if !ok {
		return
	}
	page.watchStamp = watchStamp
	page.continueDirty = false
	page.sections = sections
	page.rawJSON = raw
	page.gzipJSON = gz
	i.sectionsCache[key] = page
}

// markViewerContinueDirty marks one viewer's cached Home/Library section pages
// as needing a fast home.continue splice + background SWR refresh, without
// discarding the other 14 cached shelves.
func (i *instance) markViewerContinueDirty(viewerID int64) {
	if i == nil {
		return
	}
	prefix := strconv.FormatInt(viewerID, 10) + "\n"
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	if i.sectionsGen == nil {
		i.sectionsGen = map[int64]uint64{}
	}
	i.sectionsGen[viewerID]++
	for k, page := range i.sectionsCache {
		if strings.HasPrefix(k, prefix) {
			page.continueDirty = true
			i.sectionsCache[k] = page
		}
	}
}

func (i *instance) sectionsGeneration(viewerID int64) uint64 {
	if i == nil {
		return 0
	}
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	return i.sectionsGen[viewerID]
}

// siloSectionPages bounds the cached section pages across viewers.
const siloSectionPages = 64

// dropViewerSections forgets one viewer's cached section pages after that
// viewer changes their own state here (watched, favorites, watchlist, not
// interested), so their next Home shows it. Other viewers keep theirs;
// changes made elsewhere reach a page within siloSectionTTL.
func (i *instance) dropViewerSections(viewerID int64) {
	if i == nil {
		return
	}
	prefix := strconv.FormatInt(viewerID, 10) + "\n"
	i.sectionsMu.Lock()
	defer i.sectionsMu.Unlock()
	if i.sectionsGen == nil {
		i.sectionsGen = map[int64]uint64{}
	}
	i.sectionsGen[viewerID]++
	for k := range i.sectionsCache {
		if strings.HasPrefix(k, prefix) {
			delete(i.sectionsCache, k)
		}
	}
	for k := range i.sectionsFlights {
		if strings.HasPrefix(k, prefix) {
			delete(i.sectionsFlights, k)
		}
	}
}

func (i *instance) liveChannelDetail(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, credential, channelGUID string) {
	if i.host.LiveTV == nil {
		notFound(w)
		return
	}
	ch, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, channelGUID)
	if err != nil || ch.ID == "" {
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrUnauthorized) || ch.ID == "" {
			notFound(w)
			return
		}
		http.Error(w, "Unavailable", 503)
		return
	}
	fileID, err := i.liveChannelFileID(r.Context(), channelGUID, ch.ID)
	if err != nil {
		notFound(w)
		return
	}
	channelLabel := ch.Name
	if ch.Number != "" {
		channelLabel = strings.TrimSpace(ch.Number + " " + ch.Name)
	}
	title := ch.Name
	overview := channelLabel
	runtime := 0
	var durationSeconds int64
	var addedAt time.Time
	contentRating := ch.Rating
	if card, ok := i.rememberedLiveCard(channelGUID); ok {
		if card.title != "" {
			title = card.title
		}
		if card.overview != "" {
			overview = card.overview
		}
		if card.runtime > 0 {
			runtime = card.runtime
		}
	}
	now := time.Now().UTC()
	var currentProgramme *frontend.LiveProgramme
	if programmes, gErr := i.host.LiveTV.Guide(r.Context(), v, frontend.LiveGuideQuery{
		From:     now.Add(-6 * time.Hour),
		Until:    now.Add(6 * time.Hour),
		Channels: []string{ch.ID},
		Limit:    50,
		Device:   device(r),
	}); gErr == nil {
		for idx := range programmes {
			p := &programmes[idx]
			if p.ChannelID != "" && p.ChannelID != ch.ID {
				continue
			}
			if !p.Start.After(now) && p.End.After(now) {
				currentProgramme = p
				break
			}
			if currentProgramme == nil {
				currentProgramme = p
			}
		}
	}
	if currentProgramme != nil {
		if currentProgramme.Title != "" {
			title = currentProgramme.Title
		}
		if currentProgramme.Summary != "" {
			overview = currentProgramme.Summary
		}
		if currentProgramme.End.After(currentProgramme.Start) {
			runtime = int(currentProgramme.End.Sub(currentProgramme.Start).Minutes())
			durationSeconds = int64(currentProgramme.End.Sub(currentProgramme.Start).Seconds())
		}
		if !currentProgramme.Start.IsZero() {
			addedAt = currentProgramme.Start.UTC()
		}
		if currentProgramme.Rating != "" {
			contentRating = currentProgramme.Rating
		}
	}
	if durationSeconds == 0 && runtime > 0 {
		durationSeconds = int64(runtime) * 60
	}
	if addedAt.IsZero() {
		addedAt = time.Unix(0, 0).UTC()
	}
	version := map[string]any{
		"file_id":     fileID,
		"resolution":  "",
		"codec_video": "",
		"codec_audio": "",
		"hdr":         false,
		"container":   "hls",
		"duration":    durationSeconds,
		"file_size":   int64(0),
		"bitrate":     0,
		"added_at":    addedAt.Format("2006-01-02T15:04:05.000Z"),
	}
	part := map[string]any{"part_index": 1, "default_file_id": fileID, "versions": []any{version}}
	group := map[string]any{"variant_id": fileID, "default_file_id": fileID, "part_count": 1, "parts": []any{part}}
	if durationSeconds > 0 {
		part["total_duration"], group["total_duration"] = durationSeconds, durationSeconds
	}
	rollup := map[string]any{
		"played":            false,
		"watched_count":     0,
		"unplayed_count":    1,
		"in_progress_count": 0,
		"is_in_progress":    false,
	}
	if durationSeconds > 0 {
		rollup["duration_seconds"] = float64(durationSeconds)
	}
	out := map[string]any{
		"content_id":        channelGUID,
		"play_content_id":   channelGUID,
		"title":             title,
		"type":              "movie",
		"overview":          overview,
		"year":              0,
		"runtime":           runtime,
		"genres":            []string{},
		"keywords":          []string{},
		"studios":           []string{},
		"rating_tmdb":       float64(0),
		"status":            "matched",
		"series_title":      channelLabel,
		"user_state":        map[string]any{"played": false, "is_favorite": ch.Favorite, "in_watchlist": false, "not_interested": false},
		"user_data":         rollup,
		"cast":              []any{},
		"crew":              []any{},
		"themes":            map[string]any{"owner_id": channelGUID, "items": []any{}},
		"versions":          []any{version},
		"playback_variants": []any{group},
		"ratings":           []any{},
		"subtitles":         []any{},
	}
	if contentRating != "" {
		out["content_rating"] = contentrating.Prefixed(contentRating)
	}
	if i.host.ImageGrants != nil {
		prefix := i.pathPrefix(r)
		for _, img := range ch.Images {
			if img.Path == "" {
				continue
			}
			grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{Credential: credential, Device: device(r), Channel: ch.ID, Image: img})
			if err != nil || grant == "" {
				continue
			}
			path := prefix + "/api/v2/images/" + grant
			if _, ok := out["poster_url"]; !ok {
				out["poster_url"] = path
			}
			if _, ok := out["backdrop_url"]; !ok {
				out["backdrop_url"] = path
				out["backdrop_urls"] = []string{path}
			}
		}
	}
	i.finishDetailResponse(w, r, v, frontend.ItemDetail{}, nil, out)
}

func (i *instance) detail(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "X-Silo-Source-Offers")
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if id := r.PathValue("id"); frontend.IsCatchUpGUID(id) {
		i.catchUpDetail(w, r, v, credential, id)
		return
	}
	if rawChannel, err := ids.ParseGUID(ids.Channel, r.PathValue("id")); err == nil {
		channelGUID, _ := ids.GUID(ids.Channel, rawChannel)
		i.liveChannelDetail(w, r, v, credential, channelGUID)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	watch := strings.HasPrefix(r.URL.Path, "/api/v2/watch/")
	versionsOnly := strings.HasSuffix(r.URL.Path, "/versions")
	req := frontend.ItemRequest{Viewer: v, Device: device(r), Key: key, OmitArtwork: versionsOnly}
	d, err := i.host.Experience.Item(frontend.WithColdDetail(r.Context(), key), req)
	if err != nil {
		if detailOpensSource(r.URL.Path) && writePlaybackSourceProblem(w, i.host.UnreleasedPlaybackError(r.Context(), req, time.Now(), err), r.Header.Get("Accept-Language")) {
			return
		}
		notFound(w)
		return
	}
	out := i.titleDTO(r, d.Title, d.UserData)
	if d.Title.OriginalTitle != "" {
		out["original_title"] = d.Title.OriginalTitle
	}
	if len(d.Title.Countries) > 0 {
		out["countries"] = d.Title.Countries
	}
	if d.Title.IDs.TMDB > 0 {
		out["tmdb_id"] = strconv.FormatInt(d.Title.IDs.TMDB, 10)
	}
	if d.Title.IDs.IMDB != "" {
		out["imdb_id"] = d.Title.IDs.IMDB
	}
	if d.Title.IDs.TVDB > 0 {
		out["tvdb_id"] = strconv.FormatInt(d.Title.IDs.TVDB, 10)
	}
	if !watch && !versionsOnly {
		finishCredits := frontend.MeasureWait(r.Context(), "silo.detail.credits")
		i.detailCredits(r, v, credential, d, out)
		finishCredits()
	}
	// Plex metadata has a theme attribute, and nothing in Ether fills or
	// serves that audio. The set stays empty until a theme file exists.
	out["themes"] = map[string]any{"owner_id": out["content_id"], "items": []any{}}
	// The captured catalog item sends an empty keyword list. Library rows
	// keep the title keywords.
	out["keywords"] = []string{}
	if len(d.Extras) > 0 {
		videos := make([]any, 0, len(d.Extras))
		for _, extra := range d.Extras {
			if extra.Source == "" || extra.SourceID == "" {
				continue
			}
			videos = append(videos, map[string]any{"name": extra.Title, "kind": extra.Kind, "site": strings.ToLower(extra.Source), "site_key": extra.SourceID, "language": extra.Language, "is_official": extra.Official})
		}
		if len(videos) > 0 {
			out["videos"] = videos
		}
	}
	out["versions"] = []any{}
	out["ratings"] = []any{}
	out["subtitles"] = []any{}
	if d.Title.Rating > 0 && d.Title.Rating <= 10 {
		score := d.Title.Rating * 10
		out["ratings"] = []any{map[string]any{"source": "tmdb", "name": "TMDB", "score": score, "display": strconv.FormatFloat(d.Title.Rating, 'f', 1, 64)}}
		source := map[string]any{"source": "tmdb", "score": score}
		if d.Title.VoteCount > 0 {
			source["votes"] = d.Title.VoteCount
		}
		out["rating_sources"] = []any{source}
	}
	i.applyDetailFacts(r, v, d.Title, out)
	var playedSource *frontend.PlaybackSourceHistory
	fileTimelines := map[string]fileTimeline{}
	if d.Title.Type == "movie" || d.Title.Type == "episode" {
		played := d.UserData.ViewCount > 0
		watched, unplayed, inProgress := 0, 1, 0
		if played {
			watched, unplayed = 1, 0
		}
		if d.UserData.ViewOffset > 0 {
			inProgress = 1
		}
		rollup := map[string]any{"played": played, "watched_count": watched, "unplayed_count": unplayed, "in_progress_count": inProgress, "is_in_progress": inProgress > 0}
		if d.UserData.ViewOffset > 0 {
			rollup["position_seconds"] = d.UserData.ViewOffset.Seconds()
		}
		switch {
		case d.UserData.Duration > 0:
			rollup["duration_seconds"] = d.UserData.Duration.Seconds()
		case d.Title.Runtime > 0:
			rollup["duration_seconds"] = d.Title.Runtime.Seconds()
		}
		if i.host.LastPlayedSource != nil {
			if source, err := i.host.LastPlayedSource.LastPlayedSource(r.Context(), v, device(r), key); err == nil && source != nil {
				playedSource = source
				addLastPlayedFacts(rollup, source)
			}
		}
		out["user_data"] = rollup
	}
	if !versionsOnly {
		finishArtwork := frontend.MeasureWait(r.Context(), "silo.detail.artwork_grants")
		i.detailArtwork(r, v, credential, key, d, out, watch)
		finishArtwork()
	}
	out["versions"] = []any{}
	if (d.Title.Type == "movie" || d.Title.Type == "episode") && i.host.Sessions != nil && i.host.Capabilities != nil {
		dev := device(r)
		liveVersions := versionsOnly && r.URL.Query().Get("live") == "1"
		if !liveVersions {
			frontend.RefillDetailSearch(i.host.Editions, i.host.DetailBursts(&i.detailBursts), v.ID, dev.ID, d.Title)
		}
		capability, e := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: v, Device: caps.DeviceInfo{Protocol: "silo", ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, Version: dev.Version, DeviceName: dev.DeviceName}, UserAgent: r.UserAgent()})
		if liveVersions && i.host.Editions != nil && !d.Title.Key.IsPluginKey() {
			t := d.Title
			if chooser, ok := i.host.Editions.(frontend.ReleaseChoiceSource); ok && e == nil {
				// Run an explicit interactive indexer search (same path Plex's
				// live release picker uses) and return those ranked concrete
				// choices (including season packs with full DisplayFacts)
				// directly instead of falling back to cached placeholder slots.
				liveCtx, liveCancel := context.WithTimeout(r.Context(), 10*time.Second)
				choices, cerr := chooser.ReleaseChoices(liveCtx, frontend.ResolveRequest{
					Title:  &t,
					User:   v,
					Client: capability.Client,
				}, true)
				liveCancel()
				if cerr == nil && len(choices) > 0 {
					const maxLiveVersions = 120
					mapped := make([]frontend.Version, 0, min(len(choices), maxLiveVersions))
					seenHash := make(map[string]struct{}, len(choices))
					seenContent := make(map[string]struct{}, len(choices))
					now := time.Now()
					for _, ch := range choices {
						if ch.Availability == frontend.VersionUnavailable || ch.Release.ID == "" {
							continue
						}
						if hash := ch.Release.TorrentInfoHash(); hash != "" {
							dedupeKey := hash
							if d.Title.Type != "movie" {
								fileIdx := -1
								if ch.Release.Target != nil && ch.Release.Target.FileIndex != nil {
									fileIdx = *ch.Release.Target.FileIndex
								}
								dedupeKey = fmt.Sprintf("%s:%d", hash, fileIdx)
							}
							if _, dup := seenHash[dedupeKey]; dup {
								continue
							}
							seenHash[dedupeKey] = struct{}{}
						}
						if contentKey := liveReleaseContentKey(ch, d.Title.Type == "movie"); contentKey != "" {
							if _, dup := seenContent[contentKey]; dup {
								continue
							}
							seenContent[contentKey] = struct{}{}
						}
						display := quality.VariantDisplay(ch, d.Title.Type == "movie")
						if ch.Availability == frontend.VersionFetch && ch.Release.Protocol == frontend.ProtocolTorrent {
							if display.Label != "" && !strings.Contains(strings.ToLower(display.Label), "uncached") {
								display.Label += " · Uncached"
							}
						}
						fv := frontend.Version{
							ID:           ch.Release.ID,
							ReleaseID:    ch.Release.ID,
							Name:         quality.VariantLabel(ch),
							Edition:      ch.Edition,
							Media:        ch.Info,
							Display:      display,
							DisplayFacts: ch.DisplayFacts,
							AddedAt:      d.Title.DateAdded(now),
						}
						if !ch.Release.PubDate.IsZero() {
							pub := ch.Release.PubDate
							fv.PublishedAt = &pub
						}
						mapped = append(mapped, fv)
						if len(mapped) >= maxLiveVersions {
							break
						}
					}
					if len(mapped) > 0 {
						d.Versions = mapped
					}
				} else if fresh, derr := i.host.Experience.Item(frontend.WithColdDetail(r.Context(), key), req); derr == nil {
					d.Versions = fresh.Versions
				} else {
					d.Versions = nil
				}
			} else {
				if ch := i.host.Editions.RefillSearchCache(&t); ch != nil {
					waitCtx, waitCancel := context.WithTimeout(r.Context(), 8*time.Second)
					select {
					case <-ch:
					case <-waitCtx.Done():
					}
					waitCancel()
				}
				// Force fresh lookup from Editions rather than reusing cached cold placeholders.
				d.Versions = nil
			}
		}
		if warmer, ok := i.host.Sessions.(frontend.DetailWarmer); ok && e == nil {
			// The broker warms with this device's last declared play caps,
			// never these generic ones (which supply network locality only).
			warmer.WarmDetail(i.identityContext(r), frontend.PlanRequest{Viewer: v, Device: dev, Protocol: "silo", Item: key, Caps: capability.Client})
		}
		if e == nil {
			finishOffers := frontend.MeasureWait(r.Context(), "silo.detail.source_offers")
			scope := frontend.VersionScope{Viewer: v, Device: dev, Protocol: "silo", Caps: capability.Client}
			listed, e := i.listedSourceVersions(r, scope, d)
			var versions []frontend.Version
			var offers []frontend.SourceOffer
			if e == nil {
				versions, offers, e = i.sourceVersions(r, scope, d, listed)
			}
			finishOffers()
			if e != nil {
				if detailOpensSource(r.URL.Path) {
					if !writePlaybackSourceProblem(w, e, r.Header.Get("Accept-Language")) {
						http.Error(w, "Unavailable", http.StatusServiceUnavailable)
					}
					return
				}
				// Catalog metadata is already authorized. Only playback
				// needs an offer, which the client can request separately.
				if i.host.Log != nil {
					i.host.Log.DebugContext(r.Context(), "silo catalog item offers unavailable", "item", key, "err", e)
				}
				i.finishDetailResponse(w, r, v, d, fileTimelines, out)
				return
			}
			items := make([]any, 0, len(versions))
			groups := make([]any, 0, len(versions))
			langs, ordered := i.audioPreference(r.Context(), v, d.Title.Language)
			listedProbedFiles := countProbedFiles(listed)
			probedFiles := listedProbedFiles
			if len(listed) == 0 {
				probedFiles = countProbedFiles(versions)
			}
			usedFiles := make(map[string]bool, len(versions))
			usedLabels := make(map[string]bool, len(versions))
			for n, version := range versions {
				id := offers[n].ID
				if n == 0 && (d.CanPlay == nil || *d.CanPlay) && offers[n].Target.DetailSource == "" {
					version.Media = frontend.ProjectSourceTracks(r.Context(), i.host.Subtitles, frontend.SourceTrackRequest{
						Access: frontend.SessionAccess{Viewer: v, Device: dev, Protocol: "silo"},
						Title:  &d.Title, Media: version.Media,
						ReleaseID: version.ReleaseID, ReleaseName: version.Display.ReleaseName, SourceRevision: version.ETag,
					})
				}
				if watch {
					singleFile := probedFiles == 1
					if offers[n].Target.DetailSource != "" {
						// A probed fallback is a distinct file from any listed copies.
						singleFile = listedProbedFiles == 0
					}
					fileTimelines[id] = newFileTimeline(version, d.Markers, singleFile)
				}
				resolution, video, audio := "", "", ""
				hdr := false
				audioTracks := []any{}
				subtitleTracks, sdhTracks, adTracks := 0, 0, 0
				videoTracks := []any{}
				audioOrdinal, chosenAudio := 0, -1
				chosenLanguage := ""
				choseDefault := false
				// Track details require a probe. Release facts can still
				// describe the version before playback, and its known audio
				// languages can be offered by name alone.
				estimated := version.Media.Estimated
				streams := version.Media.Streams
				if estimated {
					streams = estimatedAudioStreams(offers[n].Target)
				}
				wantedAudio := -1
				if ordered && i.host.PickAudio != nil {
					wantedAudio = i.host.PickAudio(frontend.MediaInfo{Streams: streams}, langs)
				}
				// A per-language version's effective track is its own
				// language's, ahead of the viewer's general preference.
				slotAudio := -1
				if lang := frontend.VersionSlotLanguage(version.ID); lang != "" {
					if pos := frontend.AudioPositionForLanguage(frontend.MediaInfo{Streams: streams}, lang); pos >= 0 {
						wantedAudio, slotAudio, ordered = pos, pos, true
					}
				}
				if estimated && slotAudio < 0 && (wantedAudio < 0 || !slices.ContainsFunc(langs, func(lang string) bool {
					return frontend.LanguageMatchTier(lang, streams[wantedAudio].Language) > 0
				})) {
					// The first listed language is no default: with none of the
					// viewer's languages listed, the opened file decides.
					wantedAudio, ordered = -1, true
				}
				for si, stream := range streams {
					if stream.Type == "video" {
						video = stream.Codec
						if stream.Height > 0 {
							resolution = strconv.Itoa(stream.Height) + "p"
						}
						rangeName := siloObservedRange(version.Media, stream)
						hdr = rangeName != "" && rangeName != "sdr"
						track := map[string]any{"codec": stream.Codec, "color_range": "unknown", "dv_enhancement_layer": "unknown"}
						if stream.ColorRange != "" {
							track["color_range"] = stream.ColorRange
						}
						if stream.HDR10Plus != nil {
							track["hdr10_plus"] = *stream.HDR10Plus
						} else if stream.ColorTransfer != "smpte2084" {
							track["hdr10_plus"] = false
						}
						if stream.DolbyVisionELPresent != nil && !*stream.DolbyVisionELPresent {
							track["dv_enhancement_layer"] = "none"
						}
						if stream.Width > 0 {
							track["width"] = stream.Width
						}
						if stream.Height > 0 {
							track["height"] = stream.Height
						}
						if stream.BitDepth > 0 {
							track["bit_depth"] = stream.BitDepth
						}
						if stream.BitrateKbps > 0 {
							track["bitrate"] = stream.BitrateKbps
						}
						if stream.Profile != "" {
							track["profile"] = stream.Profile
						}
						if stream.Level > 0 {
							track["level"] = stream.Level
						}
						if title := streamTitle(stream); title != "" {
							track["title"] = title
						}
						if stream.FrameRate > 0 {
							track["frame_rate"] = strconv.FormatFloat(stream.FrameRate, 'f', 3, 64)
						}
						if stream.DisplayAspectRatio != "" {
							track["aspect_ratio"] = stream.DisplayAspectRatio
						}
						if stream.PixelFormat != "" {
							track["pixel_format"] = stream.PixelFormat
						}
						if stream.ColorPrimaries != "" {
							track["color_primaries"] = stream.ColorPrimaries
						}
						if stream.ColorSpace != "" {
							track["color_space"] = stream.ColorSpace
						}
						if stream.ColorTransfer != "" {
							track["color_transfer"] = stream.ColorTransfer
						}
						if stream.ReferenceFrames != nil {
							track["reference_frames"] = *stream.ReferenceFrames
						}
						if stream.ProbedLevel != nil {
							track["level"] = *stream.ProbedLevel
						}
						if stream.ProbedDolbyVisionProfile != nil {
							track["dv_profile"] = *stream.ProbedDolbyVisionProfile
						}
						if stream.ProbedDolbyVisionLevel != nil {
							track["dv_level"] = *stream.ProbedDolbyVisionLevel
						}
						if stream.DolbyVisionBLPresent != nil {
							track["dv_bl_present"] = *stream.DolbyVisionBLPresent
						}
						if stream.DolbyVisionELPresent != nil {
							track["dv_el_present"] = *stream.DolbyVisionELPresent
						}
						if stream.DolbyVisionRPUPresent != nil {
							track["dv_rpu_present"] = *stream.DolbyVisionRPUPresent
						}
						if stream.DolbyVisionBLCompatibilityIDPresent != nil && *stream.DolbyVisionBLCompatibilityIDPresent {
							track["dv_bl_compat_id"] = stream.DolbyVisionCompatibilityID
						}
						switch rangeName {
						case "sdr":
							track["video_range_type"] = "SDR"
						case "hdr10":
							track["video_range_type"] = "HDR10"
						case "hlg":
							track["video_range_type"] = "HLG"
						}
						// These booleans are mandatory in Silo's track DTO. Only
						// publish a track when their presence is established by
						// the probe; missing metadata is not proof of absence.
						config, compat, interlaced := stream.DolbyVisionConfigurationPresent, stream.DolbyVisionBLCompatibilityIDPresent, stream.ProbedInterlaced
						positive := true
						if config == nil && stream.DolbyVisionVersion != "" {
							config = &positive
						}
						if compat == nil && stream.DolbyVisionCompatibilityID > 0 {
							compat = &positive
						}
						if interlaced == nil && stream.Interlaced {
							interlaced = &positive
						}
						if !version.Media.Estimated && config != nil && compat != nil && interlaced != nil {
							track["dv_config_present"] = *config
							track["dv_bl_compat_id_present"] = *compat
							track["interlaced"] = *interlaced
							videoTracks = append(videoTracks, track)
						}
					}
					if stream.Type == "audio" && audio == "" {
						audio = stream.Codec
					}
					if stream.Type == "audio" {
						if ordered && (i.host.PickAudio != nil || slotAudio >= 0) {
							if si == wantedAudio {
								chosenAudio = audioOrdinal
								chosenLanguage = siloAudioLanguage(stream.Language)
							}
						} else if !estimated && (chosenAudio < 0 || (stream.Default && !choseDefault)) {
							chosenAudio = audioOrdinal
							chosenLanguage = siloAudioLanguage(stream.Language)
							choseDefault = stream.Default
						}
						audioOrdinal++
						track := map[string]any{}
						if !estimated {
							track["default"] = stream.Default
							if slotAudio >= 0 {
								track["default"] = si == slotAudio
							}
						}
						if stream.Codec != "" {
							track["codec"] = stream.Codec
						}
						track["language"] = siloAudioLanguage(stream.Language)
						if title := streamTitle(stream); title != "" {
							track["title"] = title
						}
						if stream.Channels > 0 {
							track["channels"] = stream.Channels
						}
						if stream.ChannelLayout != "" {
							track["layout"] = stream.ChannelLayout
						}
						if stream.SampleRate > 0 {
							track["sample_rate"] = stream.SampleRate
						}
						if stream.BitrateKbps > 0 {
							track["bitrate"] = stream.BitrateKbps
						}
						if stream.BitDepth > 0 {
							track["bit_depth"] = stream.BitDepth
						}
						if stream.Profile != "" {
							track["profile"] = stream.Profile
						}
						audioTracks = append(audioTracks, track)
					}
					if stream.Type == "subtitle" && !estimated {
						subtitleTracks++
						if stream.HearingImpaired != nil && *stream.HearingImpaired {
							sdhTracks++
						}
					}
					if stream.Type == "audio" && !estimated && stream.VisualImpaired != nil && *stream.VisualImpaired {
						adTracks++
					}
				}
				container, duration, size, bitrate := version.Media.Container, int64(version.Media.Duration/time.Second), version.Media.Size, version.Media.BitrateKbps
				if estimated {
					container, duration, size, bitrate = "", 0, 0, 0
					// Estimated is a property of the row, not of its facts: a
					// cold slot with no filename evidence is still estimated.
					if version.Display.Height > 0 {
						resolution = strconv.Itoa(version.Display.Height) + "p"
					}
					audio, hdr = version.Display.AudioCodec, version.Display.HDR
				}
				if version.Display.Size > 0 {
					size = version.Display.Size
				}
				// Silo’s Apple DTO decodes file_size as a required Int64.
				// Zero remains the compatibility value for an unknown size.
				item := map[string]any{"file_id": id, "resolution": resolution, "codec_video": video, "codec_audio": audio, "hdr": hdr, "container": container, "duration": duration, "file_size": size, "bitrate": bitrate, "added_at": d.Title.DateAdded(time.Now()).UTC().Format("2006-01-02T15:04:05.000Z")}
				// A slot row without a concrete representative is an unresolved
				// logical choice: sessionless direct-play grants cannot bind it.
				// Mark it so clients never present the offer id as an explicit file;
				// an Auto slot can still be chosen through selection "auto".
				if version.Representative == "" &&
					(frontend.IsAutoVersionSelector(version.ID) || frontend.IsExplicitVersionSlotSelector(version.ID)) {
					item["placeholder"] = true
					if frontend.IsAutoVersionSelector(version.ID) {
						item["auto_slot"] = true
					}
				}
				if !estimated {
					// Subtitle/audio-description availability from the probed
					// inventory, for the Detail badge row (display only).
					item["subtitles_available"] = subtitleTracks > 0
					item["sdh_available"] = sdhTracks > 0
					item["ad_available"] = adTracks > 0
				}
				if d.Title.DateAdded(time.Now()).IsZero() {
					delete(item, "added_at")
				}
				if estimated && version.DisplayFacts != nil {
					// Filename-derived display facts: distinguish picker rows
					// without claiming probed compatibility (clients rank
					// estimated rows as unknown).
					facts := version.DisplayFacts
					if facts.Height > 0 {
						resolution = strconv.Itoa(facts.Height) + "p"
						item["resolution"] = resolution
					}
					if facts.VideoCodec != "" {
						item["codec_video"] = facts.VideoCodec
					}
					if facts.AudioCodec != "" {
						audio = facts.AudioCodec
						item["codec_audio"] = audio
					}
					if facts.HDR10 || facts.DolbyVision {
						hdr = true
						item["hdr"] = true
					}
					if facts.Container != "" {
						item["container"] = facts.Container
					}
					if facts.Size > 0 {
						size = facts.Size
						item["file_size"] = size
					}
				}
				if estimated {
					item["estimated"] = true
				}
				// Filename-derived display facts (display-only, never admission
				// evidence), published for probed rows too when the name of the
				// exact representative carries them.
				if facts := version.DisplayFacts; facts != nil {
					if facts.Source != "" {
						item["source_type"] = facts.Source
					}
					if estimated && facts.Channels != "" {
						item["audio_channels"] = facts.Channels
					}
					// Filename Atmos is a display hint: publish it only on
					// estimated rows (clients suppress verified badges
					// there). Probed rows get Atmos below from streams.
					if estimated && facts.Atmos {
						item["atmos"] = true
					}
					if facts.Group != "" {
						item["release_group"] = facts.Group
					}
					if estimated && facts.DynamicRange != "" {
						item["dynamic_range"] = facts.DynamicRange
					}
				}
				if !estimated {
					// Measured facts outrank filename hints for the same row.
					if token := observedRangeToken(version.Media, streams); token != "" {
						item["dynamic_range"] = token
					}
					for _, stream := range streams {
						if stream.Type != "video" {
							continue
						}
						if stream.ProbedDolbyVisionProfile != nil {
							item["dv_profile"] = *stream.ProbedDolbyVisionProfile
						}
						if stream.ProbedDolbyVisionLevel != nil {
							item["dv_level"] = *stream.ProbedDolbyVisionLevel
						}
						break
					}
					for _, stream := range streams {
						if stream.Type != "audio" {
							continue
						}
						if strings.Contains(strings.ToLower(stream.Title), "atmos") ||
							strings.Contains(strings.ToLower(stream.Profile), "atmos") {
							item["atmos"] = true
							break
						}
					}
					if chosenAudio >= 0 {
						ordinal := 0
						for _, stream := range streams {
							if stream.Type != "audio" {
								continue
							}
							if ordinal == chosenAudio {
								if stream.ChannelLayout != "" {
									item["audio_channels"] = stream.ChannelLayout
								} else if stream.Channels > 0 {
									item["audio_channels"] = strconv.Itoa(stream.Channels) + "ch"
								}
								break
							}
							ordinal++
						}
					}
				}
				if version.FileName != "" || version.Display.ReleaseName != "" ||
					len(versions) > 1 && (version.Display.FileLabel != "" || !estimated) ||
					estimated && resolution == "" && audio == "" && !hdr && version.Display.Label != "" {
					ext := libpath.MediaExtension(version.Media.Container, version.Media.AudioOnly())
					file := libpath.MediaFile(&d.Title, "", quality.VersionFileLabel(version), ext)
					item["file_name"] = path.Base(libpath.DistinctMediaFile(file, usedFiles))
				}
				if version.Display.Label != "" {
					lbl := quality.DistinctVersionLabel(version.Display.Label, usedLabels)
					if version.DisplayFacts != nil && version.DisplayFacts.IsPack &&
						!strings.Contains(strings.ToLower(lbl), "pack") {
						lbl += " · Season Pack"
					}
					item["quality_label"] = lbl
				}
				if version.DisplayFacts != nil && version.DisplayFacts.IsPack {
					item["is_pack"] = true
					item["pack_label"] = "Season Pack"
					if version.DisplayFacts.PackSize > 0 {
						item["pack_size_bytes"] = version.DisplayFacts.PackSize
					}
				}
				if version.Display.ReleaseName != "" {
					item["release_name"] = version.Display.ReleaseName
				}
				if playedSource != nil && playedSource.ReleaseDigest != "" {
					// The digest names the concrete release that played. Match it
					// against the concrete release behind this row (its
					// representative, or its own id when concrete), never a
					// logical slot selector that can never digest-match.
					concrete := version.Representative
					if concrete == "" && !frontend.IsAutoVersionSelector(version.ID) && !frontend.IsExplicitVersionSlotSelector(version.ID) {
						concrete = version.ID
					}
					if concrete != "" {
						sum := sha256.Sum256([]byte(concrete))
						if hex.EncodeToString(sum[:]) == playedSource.ReleaseDigest {
							if facts, ok := out["user_data"].(map[string]any); ok {
								facts["last_file_id"] = id
							}
						}
					}
				}
				if chosenAudio >= 0 {
					item["effective_audio_track_index"] = chosenAudio
					if chosenLanguage != "" {
						item["effective_audio_language"] = chosenLanguage
					}
				}
				if len(audioTracks) > 0 {
					item["audio_tracks"] = audioTracks
				}
				if len(videoTracks) > 0 {
					item["video_tracks"] = videoTracks
				}
				items = append(items, item)
				if version.PartCount != nil && *version.PartCount == 1 {
					part := map[string]any{"part_index": 1, "default_file_id": id, "versions": []any{item}}
					group := map[string]any{"variant_id": id, "default_file_id": id, "part_count": 1, "parts": []any{part}}
					if duration > 0 {
						part["total_duration"], group["total_duration"] = duration, duration
					}
					groups = append(groups, group)
				}
			}
			out["versions"] = items
			if summary := bestSiloOverlay(versions); len(summary) > 0 {
				out["overlay_summary"] = summary
			}
			if len(groups) > 0 {
				out["playback_variants"] = groups
			}
		}
	}
	i.finishDetailResponse(w, r, v, d, fileTimelines, out)
}

func (i *instance) detailCredits(r *http.Request, v *frontend.Viewer, credential string, d frontend.ItemDetail, out map[string]any) {
	portraits := i.creditPortraits(r, v, credential, d)
	personIDs := i.creditIDs(r, v, d)
	cast := make([]any, 0, len(d.Title.Cast))
	for n, p := range d.Title.Cast {
		credit := map[string]any{"name": p.Name, "character": p.Role, "order": n}
		if p.IMDB != "" {
			credit["imdb_id"] = p.IMDB
		}
		if id := personIDs[p.TMDB]; id != "" {
			credit["person_id"] = id
		}
		if p.TMDB > 0 {
			if !frontend.IsPluginPersonID(p.TMDB) {
				credit["tmdb_id"] = strconv.FormatInt(p.TMDB, 10)
			}
			if portrait := portraits[p.TMDB]; portrait.url != "" {
				credit["photo_url"] = portrait.url
				if portrait.thumbHash != "" {
					credit["photo_thumbhash"] = portrait.thumbHash
				}
			}
		}
		cast = append(cast, credit)
	}
	crew := make([]any, 0, len(d.Title.Crew)+len(d.Title.Directors)+len(d.Title.Writers))
	for _, people := range [][]frontend.Person{d.Title.Crew, d.Title.Directors, d.Title.Writers} {
		for _, p := range people {
			credit := map[string]any{"name": p.Name, "job": p.Role}
			if p.IMDB != "" {
				credit["imdb_id"] = p.IMDB
			}
			if id := personIDs[p.TMDB]; id != "" {
				credit["person_id"] = id
			}
			if p.TMDB > 0 {
				if !frontend.IsPluginPersonID(p.TMDB) {
					credit["tmdb_id"] = strconv.FormatInt(p.TMDB, 10)
				}
				if portrait := portraits[p.TMDB]; portrait.url != "" {
					credit["photo_url"] = portrait.url
					if portrait.thumbHash != "" {
						credit["photo_thumbhash"] = portrait.thumbHash
					}
				}
			}
			crew = append(crew, credit)
		}
	}
	out["cast"] = cast
	out["crew"] = crew
}

func (i *instance) finishDetailResponse(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, d frontend.ItemDetail, fileTimelines map[string]fileTimeline, out map[string]any) {
	if strings.HasPrefix(r.URL.Path, "/api/v2/watch/") {
		watch := map[string]any{"content_id": r.PathValue("id"), "type": out["type"], "title": out["title"], "versions": []any{}, "subtitles": []any{}}
		for _, name := range []string{"overview", "year", "poster_url", "backdrop_url", "series_id", "series_title", "season_number", "episode_number"} {
			if value, ok := out[name]; ok {
				watch[name] = value
			}
		}
		hideIntro := false
		if len(fileTimelines) > 0 {
			hideIntro = i.hideIntroMarker(r, v)
		}
		versions := []any{}
		for _, entry := range out["versions"].([]any) {
			source := entry.(map[string]any)
			item := map[string]any{}
			for k, v := range source {
				if k != "duration" {
					item[k] = v
				}
			}
			item["duration_seconds"] = source["duration"]
			if kbps, ok := source["bitrate"].(int); ok && kbps > 0 && int64(kbps) <= (1<<63-1)/1000 {
				item["bitrate"] = int64(kbps) * 1000
			}
			item["trickplay_available"] = false
			fileID, _ := source["file_id"].(string)
			segments := fileTimelines[fileID].segments(hideIntro)
			item["marker_segments"] = segments
			attachWatchMarkers(item, segments)
			versions = append(versions, item)
		}
		watch["versions"] = versions
		if profile, e := i.profileData(r, v); e == nil {
			for _, pair := range [][2]string{{"subtitle_language", "effective_subtitle_language"}, {"subtitle_mode", "effective_subtitle_mode"}, {"show_forced_subtitles", "effective_show_forced_subtitles"}} {
				if value, ok := profile[pair[0]]; ok {
					watch[pair[1]] = value
				}
			}
		}
		if groups, ok := out["playback_variants"].([]any); ok {
			watchGroups := make([]any, 0, len(groups))
			for _, raw := range groups {
				group := raw.(map[string]any)
				id := group["default_file_id"]
				for _, rawVersion := range versions {
					version := rawVersion.(map[string]any)
					if version["file_id"] != id {
						continue
					}
					part := map[string]any{"part_index": 1, "default_file_id": id, "versions": []any{version}}
					entry := map[string]any{"variant_id": group["variant_id"], "part_count": 1, "default_file_id": id, "parts": []any{part}}
					if duration, ok := group["total_duration"]; ok {
						part["total_duration_seconds"], entry["total_duration_seconds"] = duration, duration
					}
					watchGroups = append(watchGroups, entry)
				}
			}
			if len(watchGroups) > 0 {
				watch["playback_variants"] = watchGroups
			}
		}
		st := d.UserData
		if st.ViewOffset > 0 || st.ViewCount > 0 {
			inProgress := 0
			if st.ViewOffset > 0 {
				inProgress = 1
			}
			watch["user_data"] = map[string]any{"played": st.ViewCount > 0, "watched_count": st.ViewCount, "unplayed_count": 0, "in_progress_count": inProgress, "is_in_progress": st.ViewOffset > 0, "position_seconds": st.ViewOffset.Seconds(), "duration_seconds": st.Duration.Seconds()}
		}
		// The detail rollup's last_file_id (matched above by concrete
		// release) must survive into the watch payload: the rebuilt
		// user_data above would otherwise drop the chooser's preference.
		if ud, ok := out["user_data"].(map[string]any); ok {
			if last, ok := ud["last_file_id"]; ok {
				cur, _ := watch["user_data"].(map[string]any)
				if cur == nil {
					cur = map[string]any{}
					watch["user_data"] = cur
				}
				cur["last_file_id"] = last
			}
		}
		reply(w, 200, watch)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/versions") {
		reply(w, 200, map[string]any{"items": out["versions"], "page": map[string]any{"has_more": false}})
		return
	}
	reply(w, 200, out)
}

// addLastPlayedFacts only exposes facts measured on the opened source. Missing
// probe values stay absent instead of being inferred from a selected version.
func addLastPlayedFacts(out map[string]any, source *frontend.PlaybackSourceHistory) {
	if source.VideoCodec != "" {
		out["last_codec_video"] = source.VideoCodec
	}
	if source.Height > 0 {
		out["last_resolution"] = strconv.Itoa(source.Height) + "p"
	}
	if source.HDR != nil {
		out["last_hdr"] = *source.HDR
	}
}
func (i *instance) homeCapabilities(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	reply(w, 200, map[string]any{"state": "available", "allowed": true, "section_item_limit_max": maxSectionItemLimit, "row_item_limit_max": maxSectionItemLimit, "include_items_max": maxLayoutIncludedSections, "collection_rows": true})
}
func (i *instance) nextEpisode(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	rows, err := i.snapshotRows(r, frontend.RowRequest{
		Viewer:    v,
		Device:    device(r),
		Placement: frontend.PlacementDetail,
		Item:      key,
		Purpose:   frontend.RowNextUp,
		Limit:     1,
	})
	if err != nil {
		notFound(w)
		return
	}
	var next *frontend.Title
	for _, row := range rows {
		if titles := rowTitles(row); len(titles) > 0 {
			t := titles[0]
			next = &t
			break
		}
	}
	if next == nil {
		notFound(w)
		return
	}
	state := frontend.WatchStatus{}
	if states, err := i.host.Experience.UserData(r.Context(), v, []frontend.RatingKey{next.Key}); err == nil {
		state = states[next.Key]
	}
	card := i.titleDTO(r, *next, state)
	if art := i.sectionArtwork(r, v, credential, []frontend.Title{*next}); art != nil {
		i.paintCardArtwork(r, art[next.Key], card)
	}
	reply(w, 200, card)
}

func (i *instance) browseRoutes() error {
	for _, entry := range []struct {
		path string
		h    http.HandlerFunc
	}{{"/api/v2/home/capabilities", i.homeCapabilities}, {"/api/v2/user/libraries", i.views}, {"/api/v2/home/sections", i.sections}, {"/api/v2/home/layout", i.sections}, {"/api/v2/home/sections/{id}/items", i.sections}, {"/api/v2/library/{library}/sections", i.sections}, {"/api/v2/library/{library}/layout", i.sections}, {"/api/v2/library/{library}/sections/{id}/items", i.sections}, {"/api/v2/recommendations/discover", i.discover}, {"/api/v2/recommendations/similar/{id}", i.similar}, {"/api/v2/watch/{id}", i.detail}, {"/api/v2/catalog/items/{id}/versions", i.detail}, {"/api/v2/catalog/items/{id}/next", i.nextEpisode}, {"/api/v2/catalog/items/{id}", i.detail}} {
		if err := i.router.Handle("GET", entry.path, entry.h); err != nil {
			return err
		}
	}
	return nil
}

// liveReleaseContentKey normalizes a release name + formatted payload size so
// identical re-uploads under different torrent infohashes collapse to the
// highest-ranked (cached) copy in the interactive ?live=1 picker.
func liveReleaseContentKey(ch frontend.ReleaseVariant, movie bool) string {
	name := strings.TrimSpace(frontend.VersionReleaseName(ch.Release))
	if name == "" {
		name = strings.TrimSpace(ch.Release.Name)
	}
	if name == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(name))
	prevSpace := false
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevSpace = false
		case !prevSpace && b.Len() > 0:
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	norm := strings.TrimSpace(b.String())
	if norm == "" {
		return ""
	}
	sizeLabel := quality.VersionSizeLabel(quality.VersionPayloadSize(ch.Release.Size, ch.Info))
	if !movie {
		fileIdx := -1
		if ch.Release.Target != nil && ch.Release.Target.FileIndex != nil {
			fileIdx = *ch.Release.Target.FileIndex
		}
		return fmt.Sprintf("%s|%s|%d", norm, sizeLabel, fileIdx)
	}
	return norm + "|" + sizeLabel
}
