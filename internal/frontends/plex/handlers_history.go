package plex

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

func historySection(ctx context.Context, s *Server, t *frontend.Title) string {
	sec, ok := s.sectionForTitle(ctx, t)
	if !ok {
		return ""
	}
	return strconv.Itoa(sec.ID)
}

// handleHistory is /status/sessions/history/all (the caller's history).
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	mc := &model.MediaContainer{TotalSize: model.Ptr(0)}
	q := r.URL.Query()
	// History's type is viewType, not the movie/episode metadata type.
	// Validate identifiers before deciding whether a view type selects rows.
	ids := make(map[string]int64)
	for _, name := range []string{"accountID", "librarySectionID", "metadataItemID", "viewedAt>", "viewedAt<", "viewedAt", "limit", "parent", "offset"} {
		if q.Has(name) {
			n, err := strconv.ParseInt(q.Get(name), 10, 64)
			if err != nil {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			ids[name] = n
		}
	}
	listHistory := false
	if q.Has("metadataItemID") {
		key := frontend.RatingKey(ids["metadataItemID"])
		if key <= 0 || s.catalog() == nil {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		valid := false
		switch key.Kind() {
		case frontend.KindCollection, frontend.KindSmart:
			c, err := s.collection(ctx, pr.User, key)
			valid = err == nil && c != nil
			listHistory = true
		case frontend.KindPlaylist:
			pl, err := s.playlist(ctx, pr.User, key)
			valid = err == nil && pl != nil
			listHistory = true
		default:
			t, err := s.catalog().Get(ctx, key)
			valid = err == nil && t != nil && s.visibleTitle(ctx, pr.User, t)
		}
		if !valid {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
	}
	if q.Has("group") {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	wantHistory := !q.Has("type")
	viewTypes := map[int]bool{0: !q.Has("type")}
	if q.Has("type") {
		for _, raw := range strings.Split(q.Get("type"), ",") {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			wantHistory = wantHistory || n == 1 || n == 0
			viewTypes[int(n)] = true
		}
	}
	asc := false
	if q.Has("sort") {
		field, desc, ok := parseSort(q.Get("sort"))
		if !ok || field != "viewedAt" {
			writeHTTPError(w, 400)
			return
		}
		asc = !desc
	}
	if offset, ok := ids["offset"]; ok && (offset < -2147483648 || offset > 2147483647) {
		writeHTTPError(w, 400)
		return
	}
	start, size := pr.pageOf(0)
	maxRows := min(size, 500)
	if n, ok := ids["limit"]; ok && n < int64(maxRows) {
		maxRows = int(max(n, 0))
	}
	if listHistory || !wantHistory || maxRows == 0 || s.state() == nil || pr.User == nil {
		s.write(w, r, mc)
		return
	}
	dir := s.newPlexAccountDir(ctx, pr.User, pr.User.IsOwner)
	accountUser := pr.User.ID
	if q.Has("accountID") {
		entry, ok := dir.resolve(ctx, ids["accountID"])
		if !ok {
			s.write(w, r, mc)
			return
		}
		accountUser = entry.user.ID
	}
	var since time.Time
	if v, ok := ids["viewedAt>"]; ok {
		since = time.Unix(v, 0)
	}
	pageStart := int(min(max(ids["offset"], 0)+int64(start), math.MaxInt32))
	userID := accountUser
	if pr.User.IsOwner && !q.Has("accountID") {
		userID = 0
	}
	vtype := 0
	if viewTypes[1] && !viewTypes[0] {
		vtype = 1
	}
	if viewTypes[0] && viewTypes[1] {
		vtype = -1
	}
	query := frontend.HistoryQuery{UserID: userID, ViewType: vtype, Asc: asc, Limit: historyChunkSize}
	if section, ok := ids["librarySectionID"]; ok {
		sec, found := s.sectionByID(int(section))
		if !found {
			s.write(w, r, mc)
			return
		}
		if sec.Type == frontend.TypeMovie {
			query.Kind = frontend.KindMovie
		} else {
			query.Kind = frontend.KindEpisode
		}
	}

	if v, ok := ids["metadataItemID"]; ok {
		query.Key = frontend.RatingKey(v)
	}
	if v, ok := ids["viewedAt>"]; ok {
		query.Since = &v
	}
	if v, ok := ids["viewedAt<"]; ok {
		query.Until = &v
	}
	if v, ok := ids["viewedAt"]; ok {
		query.At = &v
	}
	if device, err := strconv.ParseInt(q.Get("deviceID"), 10, 64); err == nil {
		query.DeviceID = &device
	}

	if section, ok := ids["librarySectionID"]; ok {
		ctx = withPreferredSections(ctx, int(section))
	}
	it := newHistoryIterator(s.state(), query, accountUser, since)
	var cacheKey historyBoundaryKey
	if fresh := s.getHost().PageFreshness; fresh != nil && it.ordered != nil {
		cacheKey.fresh = fresh()
		cacheKey.scope = s.shelfScopeHash(pr, frontend.HomeRevision{})
		filters := r.URL.Query()
		for _, key := range []string{"X-Plex-Container-Start", "X-Plex-Container-Size", "offset", "limit", "X-Plex-Token"} {
			filters.Del(key)
		}
		cacheKey.filters = filters.Encode()
		cacheKey.account = userID
		it.position = s.historyBoundary(cacheKey, pageStart)
	}
	end := pageStart + maxRows
	var boundary historyPosition
	for !it.exhausted {
		hist, err := it.next(ctx)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		for _, row := range s.visibleHistory(ctx, pr, dir, q, ids, viewTypes, accountUser, query.DeviceID, hist) {
			it.position.visible++
			if it.position.visible <= pageStart || it.position.visible > end {
				continue
			}
			mc.History = append(mc.History, row.metadata)
			if it.position.visible == end {
				boundary = historyPosition{raw: row.raw, visible: end}
			}
		}
		if it.position.visible > end {
			break // at least one more visible result is available
		}
	}
	if boundary.visible != 0 {
		s.rememberHistoryBoundary(cacheKey, boundary)
	}
	mc.Size = len(mc.History)
	mc.TotalSize = model.Ptr(it.position.visible)
	if pr.HasPage || pageStart > 0 {
		mc.SetPage(pageStart, it.position.visible)
	}
	s.write(w, r, mc)
}

func (s *Server) historyTitles(ctx context.Context, keys []frontend.RatingKey) []frontend.Title {
	var catalogKeys, pluginKeys []frontend.RatingKey
	for _, key := range keys {
		if s.isExpKindKey(key) {
			pluginKeys = append(pluginKeys, key)
		} else {
			catalogKeys = append(catalogKeys, key)
		}
	}
	titles, supported, err := s.getHost().StoredHistoryTitles(ctx, catalogKeys)
	if !supported {
		return s.getTitles(ctx, keys)
	}
	if err != nil {
		s.log.Debug("read stored history titles", "err", err)
	}
	for _, title := range s.kindItemsBatch(ctx, FromContext(ctx), pluginKeys) {
		titles = append(titles, title)
	}
	return titles
}

type visibleHistoryRow struct {
	raw      frontend.HistoryCursor
	metadata model.HistoryMetadata
}

func (s *Server) visibleHistory(ctx context.Context, pr *Request, dir *plexAccountDir, q url.Values, ids map[string]int64, viewTypes map[int]bool, accountUser int64, device *int64, hist []frontend.HistoryEntry) []visibleHistoryRow {
	keys := make([]frontend.RatingKey, 0, len(hist))
	for _, h := range hist {
		keys = append(keys, h.Key)
	}
	titles := s.historyTitles(ctx, dedupeKeys(keys))
	byKey := map[frontend.RatingKey]*frontend.Title{}
	for i := range titles {
		byKey[titles[i].Key] = &titles[i]
	}
	// Each row's section, and the librarySectionID filter, come from the
	// library that lists the title, resolved for the whole page at once.
	attributed := append([]frontend.Title(nil), titles...)
	for _, h := range hist {
		if _, ok := byKey[h.Key]; !ok && h.Snapshot != nil {
			attributed = append(attributed, *h.Snapshot)
		}
	}
	secs := s.sectionsForTitles(ctx, attributed)
	ctx = s.withRatingBatch(ctx, pr.User, attributed)
	vis := s.visibilityCtx(ctx)
	ctx = frontend.WithCatalogViewer(ctx, pr.User)
	ctx = s.withSeriesRows(ctx, pr.User, attributed)
	if vis.PrepareTitleChecks != nil {
		ctx = vis.PrepareTitleChecks(ctx, pr.User, attributed)
	}
	visible := s.visibleCreditTitles(ctx, vis, pr.User, titles)
	var rows []visibleHistoryRow
	for _, h := range hist {
		if q.Has("accountID") && h.UserID != accountUser {
			continue
		}
		if !viewTypes[h.ViewType] {
			continue
		}
		if n, ok := ids["viewedAt<"]; ok && h.ViewedAt.Unix() > n {
			continue
		}
		if n, ok := ids["viewedAt"]; ok && h.ViewedAt.Unix() != n {
			continue
		}
		if device != nil && h.DeviceID != *device {
			continue
		}
		t, ok := byKey[h.Key]
		// History is rendered by hand, not through renderTitles: apply the
		// same visibility guard (the show's policy included) so titles
		// restricted after they were watched stay hidden.
		if !ok {
			if h.Snapshot == nil || !pr.User.IsOwner {
				continue
			}
			t = h.Snapshot
		}
		v := visible[t.Key]
		if !ok {
			v = s.visibleTitleWith(ctx, vis, pr.User, t)
		}
		if !v {
			continue
		}
		if q.Has("metadataItemID") && int64(t.Key) != ids["metadataItemID"] {
			continue
		}
		sec, hasSec := secs[t.Key]
		if q.Has("librarySectionID") && (!hasSec || int64(sec.ID) != ids["librarySectionID"]) {
			continue
		}
		secID := ""
		if hasSec {
			secID = strconv.Itoa(sec.ID)
		}
		md := model.HistoryMetadata{RatingKey: t.Key.String(), Key: "/library/metadata/" + t.Key.String(), Type: string(t.Type), Title: t.Title, Thumb: s.thumbURL(t), HistoryKey: "/status/sessions/history/" + strconv.FormatInt(h.ID, 10), ViewedAt: h.ViewedAt.Unix(), LibrarySectionID: secID, DeviceID: h.DeviceID, AccountID: dir.wireID(ctx, h.UserID)}

		if date := cmp.Or(t.EpisodeAirDate, t.Released); !date.IsZero() {
			md.OriginallyAvailableAt = date.Format("2006-01-02")
		}
		if t.Type == frontend.TypeEpisode {
			md.GrandparentTitle = t.ShowTitle
			md.Index = model.Ptr(t.Episode)
			md.ParentIndex = model.Ptr(t.Season)
		}
		if _, exists := byKey[h.Key]; !exists {
			md.Key = ""
			md.RatingKey = ""
		}
		if h.ViewType != 0 {
			md.ViewType = model.Ptr(h.ViewType)
		}
		if t.Type == frontend.TypeEpisode {
			md.ParentKey = "/library/metadata/" + titleParent(t).String()
			md.ParentThumb = md.ParentKey + "/thumb"
			md.GrandparentThumb = "/library/metadata/" + t.ShowKey.String() + "/thumb"
			md.GrandparentKey = "/library/metadata/" + t.ShowKey.String()
		}
		rows = append(rows, visibleHistoryRow{raw: rawHistoryCursor(h), metadata: md})
	}
	return rows
}

func (s *Server) handleHistoryItem(w http.ResponseWriter, r *http.Request) {
	pr := FromContext(r.Context())
	id, err := strconv.ParseInt(chi.URLParam(r, "history"), 10, 64)
	if err == nil && id > 2147483647 {
		writeHTTPError(w, 400)
		return
	}
	if err != nil || id <= 0 {
		writeHTTPError(w, 404)
		return
	}
	store, ok := s.state().(frontend.HistoryStore)
	if !ok || pr.User == nil {
		writeHTTPError(w, 404)
		return
	}
	uid := pr.User.ID
	if pr.User.IsOwner {
		uid = 0
	}
	h, err := store.HistoryByID(r.Context(), uid, id)
	if err != nil {
		writeHTTPError(w, 404)
		return
	}
	t, err := s.catalog().Get(r.Context(), h.Key)
	if err != nil || t == nil {
		if !pr.User.IsOwner {
			writeHTTPError(w, 404)
			return
		}
		t = h.Snapshot
	}
	if t == nil || !s.visibleTitle(r.Context(), pr.User, t) {
		writeHTTPError(w, 404)
		return
	}
	if r.Method == http.MethodDelete {
		if err = store.DeleteHistory(r.Context(), uid, id); err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.write(w, r, &model.MediaContainer{})
		return
	}
	dir := s.newPlexAccountDir(r.Context(), pr.User, pr.User.IsOwner)
	accountID := dir.wireID(r.Context(), h.UserID)
	md := model.HistoryMetadata{Title: t.Title, Type: string(t.Type), HistoryKey: "/status/sessions/history/" + strconv.FormatInt(h.ID, 10), LibrarySectionID: historySection(r.Context(), s, t), ViewedAt: h.ViewedAt.Unix(), AccountID: accountID, DeviceID: h.DeviceID, ViewType: model.Ptr(1)}

	if !t.Released.IsZero() {
		md.OriginallyAvailableAt = t.Released.Format("2006-01-02")
	}
	if t.Type == frontend.TypeEpisode {
		md.GrandparentTitle = t.ShowTitle
		md.Index = model.Ptr(t.Episode)
		md.ParentIndex = model.Ptr(t.Season)
	}
	s.write(w, r, &model.MediaContainer{Size: 1, History: []model.HistoryMetadata{md}})
}
