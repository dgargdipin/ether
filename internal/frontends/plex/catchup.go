package plex

import (
	"cmp"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const catchUpSectionID = 2147483646

// catchUpSortDefs are the Catch-up section's orders; the first is its default.
var catchUpSortDefs = []sortDef{
	{"originallyAvailableAt", "", "desc"},
	{"titleSort", "", "asc"},
}

// catchUpSortOf maps a Plex sort parameter to a catch-up order. Anything else
// keeps the default, most recently aired first.
func catchUpSortOf(raw string) (frontend.CatchUpSort, bool) {
	key, dir := parseSortParam(raw)
	switch key {
	case "titleSort", "title":
		if dir == "desc" {
			return frontend.CatchUpSortTitleDesc, true
		}
		return frontend.CatchUpSortTitle, true
	case "originallyAvailableAt", "addedAt":
		if dir == "asc" {
			return frontend.CatchUpSortOldest, true
		}
		return frontend.CatchUpSortRecent, true
	case "":
		return frontend.CatchUpSortRecent, true
	}
	return frontend.CatchUpSortRecent, false
}

const catchUpMetadataPrefix = "/library/metadata/"

func (s *Server) viewerSections(r *http.Request) []Section {
	pr := FromContext(r.Context())
	sections := s.browsableSections(r.Context(), pr)
	if exp := s.exp(); pr.User != nil && pr.User.MaxContentRating != "" {
		if views, err := exp.Views(r.Context(), pr.User); err == nil && views != nil {
			visible := make(map[int]bool, len(views))
			for _, view := range views {
				visible[int(view.LibraryID)] = true
			}
			sections = slices.DeleteFunc(slices.Clone(sections), func(sec Section) bool {
				return !visible[sec.ID]
			})
		}
	}
	s.defaultSectionLanguages(sections)
	if section, ok := s.catchUpSection(r); ok {
		return append(append([]Section(nil), sections...), section)
	}
	return sections
}

func (s *Server) catchUpSection(r *http.Request) (Section, bool) {
	sec := s.catchUpSectionInfo(r)
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok {
		return sec, false
	}
	visible, err := lib.CatchUpLibraryVisible(r.Context(), FromContext(r.Context()).User)
	return sec, err == nil && visible
}

func (s *Server) catchUpSectionInfo(r *http.Request) Section {
	lang := cmp.Or(plexParam(r, "X-Plex-Language"), plexParam(r, "X-Plex-Accept-Language"), r.Header.Get("Accept-Language"), "en-US")
	labels := frontend.CatchUpPresentationFor(lang)
	return s.withSectionUUID(Section{ID: catchUpSectionID, Title: labels.Library, Type: frontend.TypeShow, Language: labels.Language})
}

func catchUpMetadata(sec Section, item frontend.CatchUpItem) model.Metadata {
	p := item.Programme
	key := catchUpMetadataPrefix + item.ID
	md := model.Metadata{
		RatingKey: item.ID, Key: key, GUID: "ether://" + item.ID,
		Title: p.Item.Title, Summary: p.Item.Summary, Type: string(item.Type),
		LibrarySectionID: sec.ID, LibrarySectionTitle: sec.Title, LibrarySectionUUID: sec.UUID,
		LibrarySectionKey: "/library/sections/" + strconv.Itoa(sec.ID),
	}
	hasPoster := false
	for _, img := range item.Artwork {
		switch img.Kind {
		case frontend.ImagePoster:
			hasPoster = true
			md.Thumb = "/library/catchup/art/" + item.ID + "/" + img.Kind
		case frontend.ImageStill:
			if md.Thumb != "" {
				continue
			}
			md.Thumb = "/library/catchup/art/" + item.ID + "/" + img.Kind
		case frontend.ImageBackdrop:
			md.Art = "/library/catchup/art/" + item.ID + "/" + img.Kind
		}
	}
	if hasPoster {
		if item.Type != frontend.TypeShow {
			md.ParentThumb = "/library/catchup/art/" + item.ShowID + "/" + frontend.ImagePoster
		}
		if item.Type == frontend.TypeEpisode {
			md.ParentThumb = "/library/catchup/art/" + item.SeasonID + "/" + frontend.ImagePoster
			md.GrandparentThumb = "/library/catchup/art/" + item.ShowID + "/" + frontend.ImagePoster
		}
	}
	if item.Type != frontend.TypeEpisode && item.Watch.Episodes > 0 {
		md.LeafCount, md.ViewedLeafCount = model.Ptr(item.Watch.Episodes), model.Ptr(item.Watch.Watched)
		md.LastViewedAt = unixOrZero(item.Watch.LastViewedAt)
	}
	switch item.Type {
	case frontend.TypeShow:
		md.Key += "/children"
		md.ChildCount = model.Ptr(1)
	case frontend.TypeSeason:
		md.Title = sec.Title
		md.Key += "/children"
		md.Index = model.Ptr(1)
		md.ParentTitle, md.ParentRatingKey = p.Item.Title, item.ShowID
		md.ParentKey = catchUpMetadataPrefix + item.ShowID
	case frontend.TypeEpisode:
		md.SetElement("Video")
		md.Title = frontend.CatchUpPresentationFor(sec.Language).EpisodeTitle(p)
		md.ParentTitle, md.GrandparentTitle = sec.Title, p.Item.Title
		md.ParentRatingKey, md.GrandparentRatingKey = item.SeasonID, item.ShowID
		md.ParentKey, md.GrandparentKey = catchUpMetadataPrefix+item.SeasonID, catchUpMetadataPrefix+item.ShowID
		md.ParentIndex = model.Ptr(1)
		md.OriginallyAvailableAt = p.Start.In(time.Local).Format("2006-01-02")
		md.AddedAt = p.Start.Unix()
		md.Duration = p.End.Sub(p.Start).Milliseconds()
		part := "/video/:/transcode/universal/start.m3u8?" + url.Values{"path": {key}}.Encode()
		md.Media = []model.Media{{ID: 1, Duration: md.Duration, Container: "mpegts", Protocol: "hls",
			Part: []model.Part{{ID: 1, Key: part, Duration: md.Duration, Container: "mpegts", Protocol: "hls"}}}}
		md.ViewOffset, md.ViewCount = item.Watch.ViewOffset.Milliseconds(), item.Watch.ViewCount
		md.LastViewedAt = unixOrZero(item.Watch.LastViewedAt)
	}
	return md
}

// catchUpStateID returns the catch-up airing a timeline or scrobble names,
// by ratingKey or key ("/library/metadata/<id>" or the bare id). With groups
// a catch-up show or season id is accepted too.
func catchUpStateID(q url.Values, groups bool) (string, bool) {
	for _, raw := range []string{q.Get("ratingKey"), q.Get("key")} {
		id := strings.TrimPrefix(raw, catchUpMetadataPrefix)
		if _, ok := frontend.CatchUpEpisodeRequest(id); ok {
			return id, true
		}
		// A show's or season's key is its children listing.
		if id, _ = strings.CutSuffix(id, "/children"); groups && (strings.HasPrefix(id, "catchup-show-") || strings.HasPrefix(id, "catchup-season-")) && !strings.Contains(id, "/") {
			return id, true
		}
	}
	return "", false
}

func (s *Server) catchUpWatchState() (frontend.CatchUpWatchState, bool) {
	live := s.svc().liveTV
	if live == nil || !live.Enabled() {
		return nil, false
	}
	w, ok := live.(frontend.CatchUpWatchState)
	return w, ok
}

// catchUpTimeline records a timeline for a catch-up airing as its resume
// point (and watched once it crosses the watched threshold).
func (s *Server) catchUpTimeline(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	id, ok := catchUpStateID(q, false)
	if !ok {
		return false
	}
	pr := FromContext(r.Context())
	watch, ok := s.catchUpWatchState()
	if !ok || pr.User == nil {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	state := q.Get("state")
	switch state {
	case "playing", "paused", "stopped", "buffering":
	default:
		writeHTTPError(w, http.StatusBadRequest)
		return true
	}
	var at [2]time.Duration
	for i, name := range []string{"time", "duration"} {
		if !q.Has(name) {
			continue
		}
		n, err := strconv.ParseInt(q.Get(name), 10, 64)
		if err != nil || n < 0 || n > math.MaxInt64/int64(time.Millisecond) {
			writeHTTPError(w, http.StatusBadRequest)
			return true
		}
		at[i] = time.Duration(n) * time.Millisecond
	}
	if !q.Has("time") {
		s.writeEmpty(w, r)
		return true
	}
	if err := watch.CatchUpProgress(r.Context(), pr.User, id, at[0], at[1], state); err != nil {
		s.writeErr(w, r, err)
		return true
	}
	s.writeEmpty(w, r)
	return true
}

// catchUpScrobble marks a catch-up airing, or every airing of a catch-up
// show or season, watched or unwatched.
func (s *Server) catchUpScrobble(w http.ResponseWriter, r *http.Request, watched bool) bool {
	q := r.URL.Query()
	id, ok := catchUpStateID(url.Values{"key": {q.Get("key")}}, true)
	if !ok {
		return false
	}
	pr := FromContext(r.Context())
	watch, ok := s.catchUpWatchState()
	if !ok || pr.User == nil || q.Get("identifier") != "com.plexapp.plugins.library" {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	if r.Method == http.MethodHead {
		writeStateMutationOK(w)
		return true
	}
	if err := watch.CatchUpSetWatched(r.Context(), pr.User, id, watched); err != nil {
		s.writeErr(w, r, err)
		return true
	}
	s.log.Info("watch state changed", "user", pr.User.ID, "client", pr.ClientID, "key", id, "watched", watched)
	writeStateMutationOK(w)
	return true
}

func (s *Server) catchUpSectionHubs(r *http.Request, sec Section, promotedOnly bool) *model.MediaContainer {
	mc := hubContainer()
	mc.LibrarySectionID = model.Ptr(sec.ID)
	mc.LibrarySectionTitle, mc.LibrarySectionUUID = sec.Title, sec.UUID
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok {
		return mc
	}
	viewer := FromContext(r.Context()).User
	labels := frontend.CatchUpPresentationFor(sec.Language)
	id := strconv.Itoa(sec.ID)
	base := "/library/sections/" + id
	hubs := []struct {
		id, title, context, key string
		kind                    frontend.MediaType
		query                   frontend.CatchUpQuery
		promoted                bool
	}{
		{"tv.inprogress." + id, labels.ContinueWatching, "hub.tv.inprogress", "/hubs/sections/" + id + "/continueWatching/items", frontend.TypeEpisode, frontend.CatchUpQuery{InProgress: true}, false},
		{"catchup.recentlyaired", labels.RecentlyAired, "hub.tv.recentlyaired", base + "/recentlyAdded", frontend.TypeEpisode, frontend.CatchUpQuery{Recursive: true}, true},
		{"catchup.shows", labels.Shows, "hub.tv.shows", base + "/all", frontend.TypeShow, frontend.CatchUpQuery{}, true},
	}
	for _, row := range hubs {
		if !row.promoted && (promotedOnly || metadataOptionOn(r.URL.Query().Get("excludeContinueWatching"))) {
			continue
		}
		row.query.Limit = countParam(r, 12)
		row.query.Home = true
		page, err := lib.CatchUpItems(r.Context(), viewer, row.query)
		if err != nil {
			s.log.Warn("catch-up section hub", "hub", row.id, "err", err)
			responseexpiry.Note(r.Context(), s.now())
			continue
		}
		if len(page.Items) == 0 {
			continue
		}
		mh := model.Hub{
			HubIdentifier: row.id, Title: row.title, Context: row.context,
			Key: row.key, HubKey: row.key, Type: string(row.kind), Style: "shelf",
			Size: len(page.Items), TotalSize: model.Ptr(page.Total), More: page.Total > len(page.Items),
		}
		if row.promoted {
			mh.Promoted = model.Ptr(true)
		}
		for _, item := range page.Items {
			mh.Metadata = append(mh.Metadata, catchUpMetadata(sec, item))
		}
		mc.Hub = append(mc.Hub, mh)

	}
	mc.Size = len(mc.Hub)
	return mc
}

func (s *Server) catchUpContinueItems(w http.ResponseWriter, r *http.Request, sec Section) {
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	pr := FromContext(r.Context())
	limit := countParam(r, 50)
	if pr.HasPage && pr.Size >= 0 {
		limit = min(pr.Size, 200)
	}
	offset := max(pr.Start, 0)
	page, err := lib.CatchUpItems(r.Context(), pr.User, frontend.CatchUpQuery{
		InProgress: true, Offset: offset, Limit: max(1, limit),
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc := s.sectionContainer(sec)
	for _, item := range page.Items[:min(limit, len(page.Items))] {
		mc.Metadata = append(mc.Metadata, catchUpMetadata(sec, item))
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(min(offset, page.Total), page.Total)
	s.write(w, r, mc)
}

func (s *Server) catchUpBrowse(w http.ResponseWriter, r *http.Request, parent string, recursive bool) {
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok {
		writeHTTPError(w, 404)
		return
	}
	pr := FromContext(r.Context())
	sec := s.catchUpSectionInfo(r)
	offset, limit := pr.pageOf(0)
	q := r.URL.Query()
	order, supported := catchUpSortOf(q.Get("sort"))
	if !supported {
		s.log.DebugContext(r.Context(), "unsupported Plex catch-up sort, using default", "section", sec.ID)
	}
	_, rollup := s.catchUpWatchState()
	page, err := lib.CatchUpItems(r.Context(), pr.User, frontend.CatchUpQuery{Parent: parent, Offset: offset, Limit: limit, Recursive: recursive, Sort: order, Rollup: rollup})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc := s.sectionContainer(sec)
	if q.Get("includeMeta") == "1" {
		mc.Meta = s.meta(sec, sec.Type, q.Get("sort"))
	}
	for _, item := range page.Items {
		mc.Metadata = append(mc.Metadata, catchUpMetadata(sec, item))
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, page.Total)
	s.write(w, r, mc)
}

func (s *Server) catchUpDetail(w http.ResponseWriter, r *http.Request, id string) {
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok {
		writeHTTPError(w, 404)
		return
	}
	item, err := lib.CatchUpItem(r.Context(), FromContext(r.Context()).User, id)
	if watch, ok := s.catchUpWatchState(); ok && err == nil {
		item, err = frontend.CatchUpWithRollup(r.Context(), watch, FromContext(r.Context()).User, item)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	sec := s.catchUpSectionInfo(r)
	mc := s.sectionContainer(sec)
	mc.Size, mc.Metadata = 1, []model.Metadata{catchUpMetadata(sec, item)}
	s.write(w, r, mc)
}

// catchUpArtRe is the artwork route catchUpMetadata hands out. Plex apps
// fetch it through /photo/:/transcode like every other thumb.
var catchUpArtRe = regexp.MustCompile(`^/library/catchup/art/([^/]+)/([^/]+)$`)

func (s *Server) catchUpArt(w http.ResponseWriter, r *http.Request) {
	s.serveCatchUpArt(w, r, chi.URLParam(r, "key"), chi.URLParam(r, "kind"))
}

// serveCatchUpArt writes one catch-up item's artwork for the request's
// viewer, scaled to a photo-transcode width when one was asked.
func (s *Server) serveCatchUpArt(w http.ResponseWriter, r *http.Request, key, kind string) {
	reader, ok := s.svc().liveTV.(frontend.CatchUpArtworkReader)
	if !ok {
		writeHTTPError(w, 404)
		return
	}
	data, contentType, err := reader.CatchUpArtwork(r.Context(), FromContext(r.Context()).User, key, kind)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	data, contentType, err = s.transformPhoto(r, data, contentType)
	if err != nil {
		writeHTTPError(w, http.StatusBadGateway)
		return
	}
	w.Header().Add("Vary", "X-Plex-Product")
	writeArtworkBytes(w, r, data, contentType, kitimages.Revalidate)
}

func (s *Server) handleCatchUpPlayback(w http.ResponseWriter, r *http.Request) bool {
	path, _, _ := strings.Cut(r.URL.Query().Get("path"), "?")
	id, ok := strings.CutPrefix(path, catchUpMetadataPrefix)
	if !ok || !frontend.IsCatchUpID(id) {
		return false
	}
	if s.refuseCapability(w, r) {
		return true
	}
	live := s.svc().liveTV
	lib, hasLibrary := live.(frontend.CatchUpLibrary)
	archive, hasPlayback := live.(frontend.LiveCatchUp)
	req, episode := frontend.CatchUpEpisodeRequest(id)
	pr := FromContext(r.Context())
	decision := strings.HasSuffix(r.URL.Path, "/decision")
	recordFailure := func(title string, err error) {
		if !decision && pr.User != nil {
			frontend.RecordCatchUpPlaybackFailure(r.Context(), live, pr.User, s.clientCaps(pr), title, err)
		}
	}
	if !hasLibrary || !hasPlayback || !episode || pr.User == nil {
		recordFailure("", frontend.ErrNotFound)
		writeHTTPError(w, 404)
		return true
	}
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.Remote, s.now()) {
		recordFailure("", frontend.ErrUnauthorized)
		writeHTTPError(w, 403)
		return true
	}
	item, err := lib.CatchUpItem(r.Context(), pr.User, id)
	if err != nil {
		recordFailure("", err)
		s.writeErr(w, r, err)
		return true
	}
	dash := strings.HasSuffix(r.URL.Path, "/start.mpd") || r.URL.Query().Get("protocol") == "dash"
	if decision {
		md := catchUpMetadata(s.catchUpSectionInfo(r), item)
		md.Media[0].Part[0].Decision = "transcode"
		if dash {
			md.Media[0].Protocol, md.Media[0].Part[0].Protocol = "dash", "dash"
			md.Media[0].Container, md.Media[0].Part[0].Container = "mp4", "mp4"
			md.Media[0].Part[0].Key = strings.Replace(md.Media[0].Part[0].Key, "/start.m3u8?", "/start.mpd?", 1)
		}
		s.write(w, r, &model.MediaContainer{Size: 1, Identifier: model.LibraryIdentifier, Metadata: []model.Metadata{md},
			Extra: []model.Attr{model.A("generalDecisionCode", 1001), model.A("transcodeDecisionCode", 1001)}})
		return true
	}
	var off float64
	if value, present, valid := route.SingleQuery(r.URL.Query(), "offset"); !valid {
		recordFailure(item.Programme.Item.Title, frontend.ErrInvalidCatchUpRange)
		writeHTTPError(w, http.StatusBadRequest)
		return true
	} else if present {
		off, err = strconv.ParseFloat(value, 64)
		duration := item.Programme.End.Sub(item.Programme.Start)
		if err != nil || !(off >= 0 && off < duration.Seconds()) {
			recordFailure(item.Programme.Item.Title, frontend.ErrInvalidCatchUpRange)
			writeHTTPError(w, http.StatusBadRequest)
			return true
		}
	}
	session := r.URL.Query().Get("session")
	if session == "" {
		session = pr.SessionID
	}
	unlock, err := s.lockPlaybackOwner(r.Context(), pr.User.ID, pr.ClientID)
	if err != nil {
		recordFailure(item.Programme.Item.Title, err)
		s.writeErr(w, r, err)
		return true
	}
	defer unlock()
	req.DASH = dash
	info, err := frontend.OpenLibraryCatchUp(r.Context(), live, archive, pr.User, req, s.clientCaps(pr), session, time.Duration(off*float64(time.Second)))
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	s.noteLiveSessionAlias(r, info.ID, pr)
	if dash {
		if err := live.ServeDASH(w, r, info.ID, pr.User); err != nil {
			s.writeErr(w, r, err)
		}
		return true
	}
	frontend.ServeCatchUpPlaylist(w, r, live, info.ID, pr.User, func(name string) string {
		path := "/livetv/sessions/" + info.ID + "/0/resource/" + name
		if pr.Token != "" {
			path += "?" + url.Values{"X-Plex-Token": {pr.Token}}.Encode()
		}
		return path
	})
	return true
}

func (s *Server) createCatchUpQueue(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	uri := q.Get("uri")
	if strings.HasPrefix(uri, "server://") {
		authority, _, _ := strings.Cut(strings.TrimPrefix(uri, "server://"), "/")
		if authority != s.identity().MachineIdentifier {
			return false
		}
	}
	path, _ := uriPath(uri)
	id, ok := strings.CutPrefix(path, catchUpMetadataPrefix)
	if !ok {
		return false
	}
	id, _, _ = strings.Cut(id, "/")
	id, _, _ = strings.Cut(id, "?")
	if !frontend.IsCatchUpID(id) {
		return false
	}
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok || q.Get("type") != "video" {
		writeHTTPError(w, 404)
		return true
	}
	pr := FromContext(r.Context())
	ctx := r.Context()
	if _, episode := frontend.CatchUpEpisodeRequest(id); !episode {
		page, err := lib.CatchUpItems(ctx, pr.User, frontend.CatchUpQuery{Parent: id, Limit: 1, Recursive: true})
		if err != nil {
			s.writeErr(w, r, err)
			return true
		}
		if len(page.Items) == 0 {
			writeHTTPError(w, 404)
			return true
		}
		id = page.Items[0].ID
	}
	if _, err := lib.CatchUpItem(ctx, pr.User, id); err != nil {
		s.writeErr(w, r, err)
		return true
	}
	// The queue's one slot is synthetic. Use the live queue's opaque target
	// field so the normal catalogue path never resolves that placeholder.
	pq, err := s.queues.CreateWith(pr.User.ID, pr.ClientID, []frontend.RatingKey{frontend.MovieKey(1)}, s.now(), func(pq *playQueue) {
		pq.LiveSession, pq.SourceURI = id, uri
	})
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	s.writeCatchUpQueue(w, r, pq)
	return true
}

func (s *Server) writeCatchUpQueue(w http.ResponseWriter, r *http.Request, pq playQueue) {
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok || len(pq.Items) != 1 {
		writeHTTPError(w, 404)
		return
	}
	item, err := lib.CatchUpItem(r.Context(), FromContext(r.Context()).User, pq.LiveSession)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	md := catchUpMetadata(s.catchUpSectionInfo(r), item)
	md.PlayQueueItemID = pq.Items[0].ID
	s.write(w, r, &model.MediaContainer{Size: 1, Identifier: model.LibraryIdentifier, Metadata: []model.Metadata{md},
		Extra: []model.Attr{model.A("playQueueID", pq.ID), model.A("playQueueSelectedItemID", pq.Items[0].ID),
			model.A("playQueueSelectedItemOffset", 0), model.A("playQueueSelectedMetadataItemID", item.ID), model.A("playQueueShuffled", false), model.A("playQueueSourceURI", pq.SourceURI),
			model.A("playQueueTotalCount", 1), model.A("playQueueVersion", pq.Version)}})
}

func (s *Server) isCatchUpSession(user *frontend.User, id string) bool {
	reader, ok := s.svc().liveTV.(frontend.CatchUpSessionReader)
	if !ok {
		return false
	}
	_, ok = reader.LibraryCatchUpSession(frontend.SessionAccess{Viewer: user, Protocol: "plex"}, id)
	return ok
}

func (s *Server) isCatchUpMediaRequest(r *http.Request, pr *Request) bool {
	id := chi.URLParam(r, "session")
	return id != "" && (chi.URLParam(r, "resource") != "" || chi.URLParam(r, "part") != "") && s.isCatchUpSession(pr.User, id)
}

// catchUpSearch returns the Catch-up shows whose airings match query, for the
// search routes. Past airings are only reachable through the Catch-up
// section, so without this a search finds a programme's upcoming airings but
// not the ones a viewer can still watch.
func (s *Server) catchUpSearch(r *http.Request, query string, limit int) []model.Metadata {
	query = strings.TrimSpace(query)
	lib, ok := s.svc().liveTV.(frontend.CatchUpLibrary)
	if !ok || query == "" || limit <= 0 {
		return nil
	}
	pr := FromContext(r.Context())
	page, err := lib.CatchUpItems(r.Context(), pr.User, frontend.CatchUpQuery{Parent: frontend.CatchUpLibraryID, Search: query, Limit: limit})
	if err != nil || len(page.Items) == 0 {
		return nil
	}
	sec := s.catchUpSectionInfo(r)
	out := make([]model.Metadata, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, catchUpMetadata(sec, item))
	}
	return out
}
