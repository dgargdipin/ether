package plex

import (
	"context"
	"net/http"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

func (s *Server) historyStatsQuery(r *http.Request) (frontend.HistoryQuery, *plexAccountDir, error) {
	pr := FromContext(r.Context())
	q := frontend.HistoryQuery{Limit: 100}
	if pr.User != nil && !pr.User.IsOwner {
		q.UserID = pr.User.ID
	}
	dir, err := s.newPlexAccountDirErr(r.Context(), pr.User, pr.User != nil && pr.User.IsOwner)
	if err != nil {
		return q, nil, err
	}
	values := r.URL.Query()
	if values.Has("accountID") {
		id, err := strconv.ParseInt(values.Get("accountID"), 10, 64)
		if err != nil {
			return q, nil, err
		}
		if entry, ok := dir.resolve(r.Context(), id); ok {
			q.UserID = entry.user.ID
		} else {
			q.UserID = -1
		}
	}
	for _, field := range []struct {
		name string
		dest **int64
	}{{"viewedAt>", &q.Since}, {"viewedAt<", &q.Until}, {"viewedAt", &q.At}} {
		if values.Has(field.name) {
			v, err := strconv.ParseInt(values.Get(field.name), 10, 64)
			if err != nil {
				return q, nil, err
			}
			*field.dest = &v
		}
	}
	if values.Has("count") {
		n, err := strconv.ParseInt(values.Get("count"), 10, 32)
		if err != nil {
			return q, nil, err
		}
		q.Limit = int(max(0, min(n, 500)))
	}
	return q, dir, nil
}
func (s *Server) handleHistoryTop(w http.ResponseWriter, r *http.Request) {
	pr := FromContext(r.Context())
	mc := &model.MediaContainer{}
	n, err := strconv.ParseInt(r.URL.Query().Get("type"), 10, 32)
	if err != nil {
		writeHTTPError(w, 400)
		return
	}
	q, dir, err := s.historyStatsQuery(r)
	if err != nil {
		writeHTTPError(w, 500)
		return
	}
	if r.URL.Query().Has("count") && q.Limit == 0 {
		s.write(w, r, mc)
		return
	}
	kind := map[int64]frontend.KeyKind{1: frontend.KindMovie, 2: frontend.KindShow, 3: frontend.KindSeason, 4: frontend.KindEpisode}[n]
	store, ok := s.state().(frontend.HistoryTopStore)
	if !ok || kind == 0 {
		s.write(w, r, mc)
		return
	}
	if r.URL.Query().Has("librarySectionID") {
		id, err := strconv.ParseInt(r.URL.Query().Get("librarySectionID"), 10, 64)
		if err != nil {
			writeHTTPError(w, 500)
			return
		}
		sec, ok := s.sectionByID(int(id))
		if !ok || (sec.Type == frontend.TypeMovie) != (kind == frontend.KindMovie) {
			s.write(w, r, mc)
			return
		}
	}
	rows, err := store.HistoryTop(r.Context(), q, kind)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	keys := make([]frontend.RatingKey, len(rows))
	counts := map[frontend.RatingKey]frontend.HistoryCount{}
	for i, h := range rows {
		keys[i] = h.Key
		counts[h.Key] = h
	}
	titles := s.rankedHistoryTitles(r.Context(), keys)
	ctx := s.withRatingBatch(r.Context(), pr.User, titles)
	vis := s.visibilityCtx(ctx)
	// Prepare local movie admission and library membership for the whole rank
	// window before the point checks start.
	ctx = vis.PrepareTitles(ctx, pr.User, titles)
	// Retain the rank selected by the statistics index.
	byKey := map[frontend.RatingKey]frontend.Title{}
	for _, t := range titles {
		byKey[t.Key] = t
	}
	titles = nil
	for _, k := range keys {
		if t, ok := byKey[k]; ok && s.visibleTitleWith(ctx, vis, pr.User, &t) {
			titles = append(titles, t)
		}
	}
	full, _ := r.Context().Value(historyPopularKey{}).(bool)
	mc.Metadata = s.renderTitles(ctx, pr, titles, renderOpts{media: true, storedOnly: true, detail: full, guids: full, detailEpisodes: full})
	for i := range mc.Metadata {
		md := &mc.Metadata[i]
		key, _ := frontend.ParseRatingKey(md.RatingKey)
		h := counts[key]
		if full {
			continue
		}
		md.GlobalViewCount = model.Ptr(h.Count)
		md.UserCount = model.Ptr(len(h.Users))
		for _, uid := range h.Users {
			if entry, ok := dir.user(r.Context(), uid); ok {
				md.TopUsers = append(md.TopUsers, model.HistoryUser{ID: entry.canonical})
			}
		}
		if kind == frontend.KindShow || kind == frontend.KindSeason {
			md.SkipCount = 0
			md.LastRatedAt = 0
			md.ViewCount = 0
			md.LastViewedAt = 0
			md.UserRating = 0
		}
	}
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

func (s *Server) rankedHistoryTitles(ctx context.Context, keys []frontend.RatingKey) []frontend.Title {
	if catalog, ok := s.catalog().(frontend.RankedHistoryTitleReader); ok && len(keys) > 0 && !slices.ContainsFunc(keys, s.isExpKindKey) {
		return catalog.RankedHistoryTitles(ctx, keys)
	}
	return s.getTitles(ctx, keys)
}

func (s *Server) handleHistoryTopUsers(w http.ResponseWriter, r *http.Request) {
	pr := FromContext(r.Context())
	key, err := frontend.ParseRatingKey(chi.URLParam(r, "key"))
	if err != nil {
		writeHTTPError(w, 404)
		return
	}
	title, err := s.catalog().Get(r.Context(), key)
	if err != nil || title == nil || !s.visibleTitle(r.Context(), pr.User, title) {
		writeHTTPError(w, 404)
		return
	}
	if key.Kind() == frontend.KindSeason {
		writeHTTPError(w, 500)
		return
	}
	q, dir, err := s.historyStatsQuery(r)
	if err != nil {
		writeHTTPError(w, 500)
		return
	}
	mc := &model.MediaContainer{}
	if store, ok := s.state().(frontend.HistoryTopStore); ok {
		rows, err := store.LifetimeUsers(r.Context(), key, q)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		for _, h := range rows {
			entry, ok := dir.user(r.Context(), h.Users[0])
			if !ok {
				continue
			}
			mc.Account = append(mc.Account, model.Account{ID: entry.canonical, Name: plexAccountName(entry.user), GlobalViewCount: model.Ptr(h.Count)})
		}
	}
	mc.Size = len(mc.Account)
	s.write(w, r, mc)
}

func (s *Server) handleHistoryPopular(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(chi.URLParam(r, "section"))
	if err != nil {
		writeHTTPError(w, 404)
		return
	}
	sec, ok := s.sectionByID(id)
	if !ok {
		writeHTTPError(w, 404)
		return
	}
	if sec.Type != frontend.TypeShow {
		s.writeEmpty(w, r)
		return
	}
	q := r.URL.Query()
	q.Set("type", "3")
	q.Set("librarySectionID", strconv.Itoa(id))
	r2 := r.Clone(r.Context())
	u := *r.URL
	r2.URL = &u
	r2.URL.RawQuery = q.Encode()
	r2 = r2.WithContext(context.WithValue(r2.Context(), historyPopularKey{}, true))
	s.handleHistoryTop(w, r2)
}

type historyPopularKey struct{}
