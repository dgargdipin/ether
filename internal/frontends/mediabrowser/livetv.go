package mediabrowser

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// liveTVViewNumber is the stable view id for the Live TV user view. It is not
// a library: libraries are small positive ids (1 Movies, 2 TV Shows, then each
// library the owner adds), so this uses a reserved high bit that no library id
// or personal view (ids.PersonalViewBit) sets. Clients open it as
// CollectionType livetv.
const liveTVViewNumber int64 = 1 << 61

const androidFirstGuidePageSize = 50

type managedLiveTVPageKey struct{}

func (i *instance) liveTVEnabled(ctx context.Context, viewer *frontend.Viewer) bool {
	if i.host.LiveTV == nil || viewer == nil {
		return false
	}
	if page, ok := ctx.Value(managedLiveTVPageKey{}).(map[int64]bool); ok {
		if visible, found := page[viewer.ID]; found {
			return visible
		}
	}
	return i.host.LiveTV.VisibleTo(ctx, viewer)
}

func (i *instance) liveTVInfo(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	enabled := i.liveTVEnabled(r.Context(), viewer)
	enabledUsers := []string{}
	tuners := []any{}
	if enabled {
		tuners = []any{"Ether"}
		// Clients can match the signed-in user against this list. Keep the
		// response scoped to that viewer's permissions and identity.
		if id, err := ids.GUID(ids.User, viewer.ID); err == nil {
			enabledUsers = append(enabledUsers, id)
		}
	}
	// Jellyfin always returns a service list. Emby's disabled server omits it;
	// an enabled tuner still uses the same service object so both clients can
	// see that live TV is on.
	body := map[string]any{"IsEnabled": enabled, "EnabledUsers": enabledUsers}
	if i.protocol == "jellyfin" || enabled {
		body["Services"] = []any{map[string]any{"Name": "Ether", "Status": "Ok", "HasUpdateAvailable": false, "IsVisible": enabled, "Tuners": tuners}}
	}
	jsonReply(w, body)
}

// liveTVGuideInfo answers GET /LiveTv/GuideInfo. Jellyfin web's Guide tab
// requests it before drawing the grid and spins forever without it. Jellyfin
// reports the span it holds programme data for; Ether serves guide windows on
// demand, so it reports today through the two-week guide horizon.
func (i *instance) liveTVGuideInfo(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	start := i.currentTime()
	_, end := guideCoverage(start)
	jsonReply(w, map[string]any{
		"StartDate": wireTime(start),
		"EndDate":   wireTime(end),
	})
}

// channelPageDTO shares the channel policy lookup across the selected page.
func (i *instance) channelPageDTO(r *http.Request, token string, channels []frontend.LiveChannel) []any {
	return i.buildChannelPage(r, token, channels, nil)
}

func (i *instance) buildChannelPage(r *http.Request, token string, channels []frontend.LiveChannel, current map[string]frontend.LiveProgramme) []any {
	if batch, ok := i.host.ImageGrants.(frontend.ChannelArtworkGrantBatch); ok && liveQueryBool(r, "EnableImages", true) {
		var artworkIDs []string
		for _, channel := range channels {
			if len(channel.Images) > 0 {
				artworkIDs = append(artworkIDs, channel.ID)
			}
		}
		if ctx, err := batch.PrepareChannelArtwork(r.Context(), token, artworkIDs); err == nil {
			r = r.WithContext(ctx)
		}
	}
	items := make([]any, 0, len(channels))
	for _, channel := range channels {
		if item, ok := i.channelDTO(r, token, channel); ok {
			if p, ok := current[channel.ID]; ok {
				if dto, ok := i.programmeDTO(r, token, p, channel); ok {
					item["CurrentProgram"] = dto
				}
			}
			items = append(items, item)
		}
	}
	return items
}

func (i *instance) channelDTO(r *http.Request, token string, ch frontend.LiveChannel) (map[string]any, bool) {
	id, err := ids.StringGUID(ids.Channel, ch.ID)
	if err != nil {
		return nil, false
	}
	tags := []string{}
	for _, g := range ch.Groups {
		tags = append(tags, g.Name)
	}
	item := map[string]any{
		"Tags":     tags,
		"ServerId": i.info.ID,
		"Id":       id, "Name": ch.Name, "Number": ch.Number, "Type": "TvChannel",
		"ChannelType": "TV", "MediaType": "Video", "IsFolder": false,
		"MediaSources": []any{i.liveChannelMediaSourceDTO(id, ch.Name)},
		"UserData":     map[string]any{"Key": dashedGUID(id), "ItemId": id, "PlaybackPositionTicks": int64(0), "PlayCount": 0, "IsFavorite": ch.Favorite, "Played": false},
	}
	if !liveQueryBool(r, "EnableUserData", true) {
		delete(item, "UserData")
	} else if !ch.LastPlayed.IsZero() {
		item["UserData"].(map[string]any)["LastPlayedDate"] = wireTime(ch.LastPlayed)
	}
	if i.host.ImageGrants != nil && liveQueryBool(r, "EnableImages", true) {
		for _, img := range ch.Images {
			if img.Kind != frontend.ImageChannel {
				continue
			}
			grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{Credential: token, Device: device(r), Channel: ch.ID, Image: img})
			if err == nil && grant != "" {
				item["ImageTags"] = map[string]string{"Primary": grant}
				break
			}
		}
	}
	return item, true
}

func (i *instance) liveChannelMediaSourceDTO(id, name string) map[string]any {
	media := frontend.MediaInfo{Container: "ts", Estimated: true}
	source := i.mediaSourceDTO(id, media)
	i.shapeLiveMediaSource(source, id, name, "", "", media, false)
	i.mediaSourceDialect(source)
	if i.protocol == "emby" {
		i.embyMediaSourceDTO(source, id, media)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinMediaSourceDTO(source, media, true)
	}
	return source
}

func (i *instance) shapeLiveMediaSource(source map[string]any, id, name, liveStreamID, transcodingURL string, media frontend.MediaInfo, opened bool) {
	for _, field := range []string{"RunTimeTicks", "Size", "Chapters"} {
		delete(source, field)
	}
	source["Id"] = id
	if name != "" {
		source["Name"] = name
	}
	source["Container"] = "ts"
	source["Protocol"] = "Http"
	source["Type"] = "Default"
	source["IsRemote"] = false
	source["IsInfiniteStream"] = true
	source["ReadAtNativeFramerate"] = true
	source["IgnoreDts"] = true
	source["IgnoreIndex"] = false
	source["GenPtsInput"] = false
	source["SupportsDirectPlay"] = false
	source["SupportsDirectStream"] = false
	source["SupportsTranscoding"] = true
	source["SupportsProbing"] = true
	source["RequiresOpening"] = true
	source["RequiresClosing"] = true
	source["RequiresLooping"] = false
	source["OpenToken"] = id
	source["TranscodingSubProtocol"] = "hls"
	source["TranscodingContainer"] = "ts"
	if opened {
		source["LiveStreamId"] = liveStreamID
		source["TranscodingUrl"] = transcodingURL
		source["MediaStreams"] = i.mediaStreams(publishedMediaStreams(media))
	}
}

func defaultLiveMediaInfo(in frontend.MediaInfo) frontend.MediaInfo {
	out := in
	out.Container = "ts"
	out.Duration = 0
	out.Size = 0
	out.Chapters = nil
	out.Estimated = false
	if len(out.Streams) == 0 {
		no := false
		eight := 8
		out.Streams = []frontend.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8, BitsPerRawSample: &eight, PixelFormat: "yuv420p", ColorTransfer: "bt709", ColorSpace: "bt709", ColorPrimaries: "bt709", SampleAspectRatio: "1:1", DisplayAspectRatio: "16:9", Default: true, DolbyVisionConfigurationPresent: &no, HDR10Plus: &no},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, ChannelLayout: "stereo", Default: true},
		}
	}
	return out
}

func (i *instance) channels(w http.ResponseWriter, r *http.Request) {
	viewer, token, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.LiveTV == nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Unavailable", 503)
		return
	}
	channels, err := i.host.LiveTV.Channels(r.Context(), viewer)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Unavailable", 503)
		return
	}
	channels, err = i.filterLiveChannels(r, viewer, channels)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	offset := queryInt(r, "StartIndex", 0)
	limit := liveChannelLimit(r)
	orderLiveChannels(r, channels)
	page := paging.Slice(channels, offset, limit)
	var current map[string]frontend.LiveProgramme
	if len(page) > 0 && liveQueryBool(r, "AddCurrentProgram", true) {
		current, err = i.currentProgrammes(r, viewer, page)
		if err != nil {
			writeGuideQueryError(w, err)
			return
		}
	}
	items := make([]any, 0, len(page))
	for batch := range slices.Chunk(page, frontend.MaxLiveGuideWindowChannels) {
		items = append(items, i.buildChannelPage(r, token, batch, current)...)
	}
	total := len(channels)
	if !liveQueryBool(r, "EnableTotalRecordCount", true) {
		total = len(items)
	}
	jsonReply(w, i.queryResult(items, total, offset))
}

func programmeSingleValue(r *http.Request, name string) string {
	value, _, _ := route.SingleQuery(r.URL.Query(), name)
	return value
}

func liveQueryBool(r *http.Request, name string, fallback bool) bool {
	value, _, _ := route.SingleQuery(r.URL.Query(), name)
	if parsed, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(value))); err == nil {
		return parsed
	}
	return fallback
}

func liveChannelLimit(r *http.Request) int {
	value, _, _ := route.SingleQuery(r.URL.Query(), "Limit")
	if limit, err := strconv.Atoi(value); err == nil && limit >= 0 {
		return limit
	}
	return -1
}

func orderLiveChannels(r *http.Request, channels []frontend.LiveChannel) {
	keys := programmeQueryList(r, "SortBy")
	favorites := liveQueryBool(r, "EnableFavoriteSorting", false)
	descending := strings.EqualFold(programmeSingleValue(r, "SortOrder"), "Descending")
	if len(keys) == 0 && !favorites {
		return
	}
	slices.SortStableFunc(channels, func(a, b frontend.LiveChannel) int {
		if favorites && a.Favorite != b.Favorite {
			if a.Favorite {
				return -1
			}
			return 1
		}
		for _, key := range keys {
			var order int
			switch strings.ToLower(key) {
			case "sortname", "name":
				order = cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
			case "dateplayed":
				order = a.LastPlayed.Compare(b.LastPlayed)
			}
			if order != 0 {
				if descending {
					return -order
				}
				return order
			}
		}
		if len(keys) > 0 {
			return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		}
		return 0
	})
}

func (i *instance) currentProgrammes(r *http.Request, viewer *frontend.Viewer, channels []frontend.LiveChannel) (map[string]frontend.LiveProgramme, error) {
	now := i.currentTime()
	q := frontend.LiveGuideQuery{From: now, Until: now.Add(time.Nanosecond), Device: device(r), SkipImages: !liveQueryBool(r, "EnableImages", true)}
	for _, c := range channels {
		q.Channels = append(q.Channels, c.ID)
	}
	current := make(map[string]frontend.LiveProgramme, len(channels))
	remember := func(p frontend.LiveProgramme) {
		if !p.Start.After(now) && p.End.After(now) && p.Start.After(current[p.ChannelID].Start) {
			current[p.ChannelID] = p
		}
	}
	if _, ok := i.host.LiveTV.(frontend.LiveGuidePager); ok {
		// A single read covers the selected lineup at one instant. The shared
		// pager batches unusually large lineups and overlapping provider rows.
		rows, _, err := i.readProgrammePages(r, viewer, frontend.LiveGuidePageQuery{LiveGuideQuery: q},
			0, -1, false, min(10000, max(mediaBrowserGuidePageSize, len(channels))))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			remember(row.LiveProgramme)
		}
	} else {
		rows, err := i.host.LiveTV.Guide(r.Context(), viewer, q)
		if err != nil {
			return nil, err
		}
		for _, p := range rows {
			remember(p)
		}
	}
	return current, nil
}

// programmeLookupQuery is the guide window a single program id is resolved
// against. Include the advertised guide horizon, the entire search horizon,
// and recently ended airings that a client may still have on screen.
func (i *instance) programmeLookupQuery(r *http.Request) frontend.LiveGuideQuery {
	from, until := guideCoverage(i.currentTime())
	return frontend.LiveGuideQuery{From: from, Until: until, Device: device(r)}
}

// liveChannelTypesOnly is Swiftfin's Channels library: IncludeItemTypes is
// only a live channel. That request must not become a catalogue library walk.
func liveChannelTypesOnly(r *http.Request) bool {
	values := route.Query(r.URL.Query(), "IncludeItemTypes")
	if len(values) == 0 {
		return false
	}
	saw := false
	for _, value := range values {
		for _, typ := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(typ)) {
			case "":
				continue
			case "livetvchannel", "tvchannel", "channel":
				saw = true
			default:
				return false
			}
		}
	}
	return saw
}

func (i *instance) writeLiveItemsByID(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer) bool {
	values := route.Query(r.URL.Query(), "Ids")
	if len(values) == 0 {
		return false
	}
	var idsList []string
	for _, value := range values {
		for _, id := range strings.Split(value, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			_, chErr := ids.ParseGUID(ids.Channel, id)
			_, prErr := ids.ParseGUID(ids.Programme, id)
			if chErr != nil && prErr != nil {
				return false
			}
			idsList = append(idsList, id)
		}
	}
	if len(idsList) == 0 {
		return false
	}
	if i.host.LiveTV == nil {
		i.replyItems(w, r, i.queryResult([]any{}, 0, queryInt(r, "StartIndex", 0)))
		return true
	}
	token := authhdr.MediaBrowserToken(r)
	var allChannels []frontend.LiveChannel
	items := make([]any, 0, len(idsList))
	for _, wireID := range idsList {
		if _, err := ids.ParseGUID(ids.Channel, wireID); err == nil {
			ch, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), viewer, wireID)
			if err != nil || ch.ID == "" {
				continue
			}
			if item, ok := i.channelDTO(r, token, ch); ok {
				items = append(items, item)
			}
			continue
		}
		p, err := i.host.LiveTV.ResolveProgrammeGUID(r.Context(), viewer, wireID, i.programmeLookupQuery(r))
		if err != nil || p.ID == "" || p.ChannelID == "" {
			continue
		}
		if allChannels == nil {
			allChannels, _ = i.host.LiveTV.Channels(r.Context(), viewer)
		}
		var channel frontend.LiveChannel
		for _, ch := range allChannels {
			if ch.ID == p.ChannelID {
				channel = ch
				break
			}
		}
		if item, ok := i.programmeDTO(r, token, p, channel); ok {
			items = append(items, item)
		}
	}
	offset := queryInt(r, "StartIndex", 0)
	limit := queryInt(r, "Limit", 50)
	i.replyItems(w, r, i.queryResult(paging.Slice(items, offset, limit), len(items), offset))
	return true
}

func (i *instance) writeLiveChannelItems(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer) {
	if i.host.LiveTV == nil {
		i.replyItems(w, r, i.queryResult([]any{}, 0, queryInt(r, "StartIndex", 0)))
		return
	}
	channels, err := i.host.LiveTV.Channels(r.Context(), viewer)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Unavailable", 503)
		return
	}
	if !beginItemPage(w, r) {
		return
	}
	q := itemQuery(r)
	if q.Favorite != nil {
		filtered := make([]frontend.LiveChannel, 0, len(channels))
		term := strings.ToLower(q.Filter.Query)
		for _, channel := range channels {
			if channel.Favorite == *q.Favorite && strings.Contains(strings.ToLower(channel.Name), term) {
				filtered = append(filtered, channel)
			}
		}
		channels = filtered
	}
	if q.Sort == frontend.SortTitle {
		channels = append([]frontend.LiveChannel(nil), channels...)
		sort.SliceStable(channels, func(a, b int) bool {
			if q.Desc {
				return channels[a].Name > channels[b].Name
			}
			return channels[a].Name < channels[b].Name
		})
	} else if q.Desc {
		channels = append([]frontend.LiveChannel(nil), channels...)
		for l, h := 0, len(channels)-1; l < h; l, h = l+1, h-1 {
			channels[l], channels[h] = channels[h], channels[l]
		}
	}
	token := authhdr.MediaBrowserToken(r)
	offset := q.Offset
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	items := i.channelPageDTO(r, token, paging.Slice(channels, offset, limit))
	i.replyItems(w, r, i.queryResult(items, len(channels), offset))
}

func (i *instance) programmeDTO(r *http.Request, token string, p frontend.LiveProgramme, channel frontend.LiveChannel) (map[string]any, bool) {
	images, userData := liveQueryBool(r, "EnableImages", true), liveQueryBool(r, "EnableUserData", true)
	return i.projectProgramme(r, token, p, channel, programmeProjection{
		Fields: programmeQueryList(r, "Fields"), EnableImages: &images, EnableUserData: &userData,
		EnableImageTypes: programmeQueryList(r, "EnableImageTypes"),
	})
}

func (i *instance) projectProgramme(r *http.Request, token string, p frontend.LiveProgramme, channel frontend.LiveChannel, options programmeProjection) (map[string]any, bool) {
	id, err := ids.StringGUID(ids.Programme, p.ID)
	if err != nil {
		return nil, false
	}
	channelID, err := ids.StringGUID(ids.Channel, p.ChannelID)
	if err != nil {
		return nil, false
	}
	item := map[string]any{
		"ServerId": i.info.ID,
		"Id":       id, "ChannelId": channelID, "Name": p.Title, "Overview": p.Summary, "Type": "Program",
		"StartDate": wireTime(p.Start), "EndDate": wireTime(p.End), "OfficialRating": contentrating.Prefixed(p.Rating),
		"IndexNumber": p.Episode, "ParentIndexNumber": p.Season, "Genres": append([]string{}, p.Genres...),
		"IsMovie": p.InCategory("movie"), "IsSeries": p.InCategory("series"),
		"IsSports": p.InCategory("sports"), "IsNews": p.InCategory("news"), "IsKids": p.InCategory("kids"),
		"MediaType": "Video", "IsFolder": false,
	}
	if options.EnableUserData == nil || *options.EnableUserData {
		item["UserData"] = map[string]any{"Key": dashedGUID(id), "ItemId": id, "PlaybackPositionTicks": int64(0), "PlayCount": 0, "IsFavorite": false, "Played": false}
	}
	if containsFold(splitProgrammeList(options.Fields, ","), "Genres") {
		genres := make([]map[string]string, 0, len(p.Genres))
		for _, name := range p.Genres {
			genres = append(genres, map[string]string{"Name": name, "Id": frontend.FacetID("genre", name)})
		}
		item["GenreItems"] = genres
	}
	if options.imagesEnabled() && i.host.ImageGrants != nil && len(p.Images) > 0 {
		for _, kind := range []string{"Primary", "Backdrop"} {
			if !options.wantsImage(kind) {
				continue
			}
			if image, ok := taglessImage(p.Images, kind, 0); ok {
				grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ProgrammeImageGrant(p, image, token, device(r)))
				if err == nil && grant != "" {
					if kind == "Backdrop" {
						item["BackdropImageTags"] = []string{grant}
					} else {
						item["ImageTags"] = map[string]string{"Primary": grant}
					}
				}
			}
		}
	}
	if channel.ID != "" {
		item["ChannelName"] = channel.Name
		item["ChannelNumber"] = channel.Number
	}
	return item, true
}

// writeLiveGuideItem serves a channel or program GUID as one item. A normal
// catalogue id returns false so detail can keep resolving versions.
func (i *instance) writeLiveGuideItem(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, token, wireID string) bool {
	if _, err := ids.ParseGUID(ids.Channel, wireID); err == nil {
		if i.host.LiveTV == nil {
			http.NotFound(w, r)
			return true
		}
		ch, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), viewer, wireID)
		if err != nil || ch.ID == "" {
			http.NotFound(w, r)
			return true
		}
		item, ok := i.channelDTO(r, token, ch)
		if !ok {
			http.NotFound(w, r)
			return true
		}
		i.replyItems(w, r, item)
		return true
	}
	if _, err := ids.ParseGUID(ids.Programme, wireID); err != nil {
		return false
	}
	if i.host.LiveTV == nil {
		http.NotFound(w, r)
		return true
	}
	p, err := i.host.LiveTV.ResolveProgrammeGUID(r.Context(), viewer, wireID, i.programmeLookupQuery(r))
	if err != nil || p.ID == "" || p.ChannelID == "" {
		http.NotFound(w, r)
		return true
	}
	channelID, _ := ids.StringGUID(ids.Channel, p.ChannelID)
	channel, _ := i.host.LiveTV.ResolveChannelGUID(r.Context(), viewer, channelID)
	item, ok := i.programmeDTO(r, token, p, channel)
	if !ok {
		http.NotFound(w, r)
		return true
	}
	i.replyItems(w, r, item)
	return true
}

func (i *instance) programme(w http.ResponseWriter, r *http.Request) {
	viewer, token, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if !i.writeLiveGuideItem(w, r, viewer, token, r.PathValue("id")) {
		http.NotFound(w, r)
	}
}

func (i *instance) channel(w http.ResponseWriter, r *http.Request) {
	viewer, token, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.LiveTV == nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Unavailable", 503)
		return
	}
	ch, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), viewer, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	item, ok := i.channelDTO(r, token, ch)
	if !ok {
		http.NotFound(w, r)
		return
	}
	jsonReply(w, item)
}

func (i *instance) postProgrammes(w http.ResponseWriter, r *http.Request) {
	var q *programmeQuery
	if r.Body == nil || decode(r, &q) != nil || q == nil {
		writeGuideQueryError(w, frontend.ErrLiveGuideQuery)
		return
	}
	i.executeProgrammeQuery(w, r, *q, false)
}

func (i *instance) programmes(w http.ResponseWriter, r *http.Request) {
	i.getProgrammes(w, r, false)
}

func (i *instance) recommendedProgrammes(w http.ResponseWriter, r *http.Request) {
	i.getProgrammes(w, r, true)
}

func (i *instance) getProgrammes(w http.ResponseWriter, r *http.Request, recommended bool) {
	query, err := getProgrammeQuery(r)
	if err != nil {
		writeGuideQueryError(w, err)
		return
	}
	i.executeProgrammeQuery(w, r, query, recommended)
}

func (i *instance) executeProgrammeQuery(w http.ResponseWriter, r *http.Request, query programmeQuery, recommended bool) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if i.host.LiveTV == nil {
		writeGuideQueryError(w, frontend.ErrNotAvailable)
		return
	}
	q, err := guideQuery(r, &query, i.currentTime())
	if err != nil {
		writeGuideQueryError(w, err)
		return
	}
	offset := 0
	if query.StartIndex != nil {
		offset = max(0, *query.StartIndex)
	}
	if strings.TrimSpace(query.SeriesTimerID) != "" {
		// The MediaBrowser recording endpoints expose no series timers.
		jsonReply(w, i.queryResult([]any{}, 0, offset))
		return
	}
	channelGUIDs := splitProgrammeList(query.ChannelIDs, ",")
	switch {
	case len(channelGUIDs) == 0:
	case i.protocol == "jellyfin" && !slices.ContainsFunc(channelGUIDs, func(id string) bool { return id != "null" }):
		// Before the first tune, Android TV 0.20.1 sends one "null" per
		// channel on its first 50-channel guide page.
		var channels []frontend.LiveChannel
		channels, err = i.host.LiveTV.Channels(r.Context(), viewer)
		for _, channel := range channels[:min(len(channels), len(channelGUIDs), androidFirstGuidePageSize)] {
			q.Channels = append(q.Channels, channel.ID)
		}
	default:
		for index, id := range channelGUIDs {
			channelGUIDs[index] = unbraceProgrammeGUID(id)
		}
		q.Channels, err = i.guideChannelIDs(r.Context(), viewer, channelGUIDs)
	}
	if err != nil {
		writeGuideQueryError(w, err)
		return
	}
	if len(channelGUIDs) > 0 && len(q.Channels) == 0 {
		jsonReply(w, i.queryResult([]any{}, 0, offset))
		return
	}
	i.writeProgrammePages(w, r, viewer, q, query, recommended && query.IsAiring != nil && *query.IsAiring)
}

func (i *instance) guideChannelIDs(ctx context.Context, viewer *frontend.Viewer, guids []string) ([]string, error) {
	if resolver, ok := i.host.LiveTV.(frontend.LiveGuideChannelResolver); ok {
		return resolver.ResolveGuideChannelGUIDs(ctx, viewer, guids)
	}
	var channelIDs []string
	seen := make(map[string]bool)
	for _, guid := range guids {
		ch, err := i.host.LiveTV.ResolveChannelGUID(ctx, viewer, guid)
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrUnauthorized) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !seen[ch.ID] {
			channelIDs = append(channelIDs, ch.ID)
			seen[ch.ID] = true
		}
	}
	return channelIDs, nil
}
