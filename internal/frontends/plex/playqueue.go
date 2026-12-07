package plex

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func queueFlag(q url.Values, name string) (bool, bool) {
	if !q.Has(name) {
		return false, true
	}
	raw := q.Get(name)
	digits := strings.TrimPrefix(raw, "+")
	if digits == "" {
		return false, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false, false
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	return n == 1, err == nil && n <= 1
}

type playlistQueueWindowReader interface {
	QueueWindow(context.Context, int64, frontend.RatingKey, frontend.RatingKey, int) (*frontend.Playlist, int, int, error)
}

func (s *Server) handlePlayQueueCreate(w http.ResponseWriter, r *http.Request) {
	// URI expansion and visibility reads also repeat viewer and show facts.
	r = r.WithContext(reqmemo.With(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	if pr.User == nil {
		writeHTTPError(w, http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	shuffle, valid := queueFlag(q, "shuffle")
	_, repeatValid := queueFlag(q, "repeat")
	if !valid || !repeatValid || !validQueueWindow(q) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	// Music and audiobook libraries (plugin kinds) queue with type=audio (or music).
	if t := q.Get("type"); t != "video" && t != "audio" && t != "music" {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if s.createCatchUpQueue(w, r) {
		return
	}
	var start frontend.RatingKey
	if q.Has("key") {
		start = keyFromPath(q.Get("key"))
		if start == 0 {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
	}
	var keys []frontend.RatingKey
	var plKey frontend.RatingKey
	var plTitle string
	var playlistBefore, playlistAfter int
	uri := q.Get("uri")
	playlistID := q.Get("playlistID")
	if playlistID == "" && uri != "" {
		if path, err := uriPath(uri); err == nil {
			if match := rePlaylistPath.FindStringSubmatch(path); len(match) > 0 {
				playlistID = match[1]
			}
		}
	}
	switch {
	case playlistID != "":
		k, err := frontend.ParseRatingKey(playlistID)
		if err != nil {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		var pl *frontend.Playlist
		if load, ok := s.playlists().(playlistQueueWindowReader); ok && k.Kind() == frontend.KindPlaylist {
			pl, playlistBefore, playlistAfter, err = load.QueueWindow(ctx, pr.User.ID, k, start, maxExpand)
		} else {
			pl, err = s.queuePlaylist(ctx, pr, k)
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if pl.Key.IsPluginKey() {
			keys, err = s.expandKey(ctx, pr, pl.Key)
		} else {
			keys, err = s.expandPlaylist(ctx, pr, pl)
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		plKey, plTitle = pl.Key, pl.Title
		if uri == "" {
			uri = "library://playlist/item/%2Fplaylists%2F" + pl.Key.String()
		}
	case uri != "":
		var err error
		keys, err = s.expandQueueURI(ctx, pr, uri, q.Get("continuous") == "1")
		if path, e := uriPath(uri); e == nil {
			if m := rePlaylistPath.FindStringSubmatch(path); len(m) > 0 {
				if k, e := frontend.ParseRatingKey(m[1]); e == nil {
					if pl, e := s.queuePlaylist(ctx, pr, k); e == nil {
						plKey, plTitle = pl.Key, pl.Title
					}
				}
			}
		}
		if err != nil {
			s.log.Debug("play queue uri", "uri", uri, "err", err)
			if errors.Is(err, frontend.ErrNotAvailable) {
				s.writeErr(w, r, err)
			} else if errors.Is(err, frontend.ErrNotFound) {
				writeHTTPError(w, http.StatusNotFound)
			} else {
				writeHTTPError(w, http.StatusBadRequest)
			}
			return
		}
	default:
		writeHTTPError(w, http.StatusBadRequest)
		return
	}

	// A show queue follows regular episodes, including specials explicitly
	// placed inside a regular presented season, but not the Specials season
	// unless the viewer explicitly starts from a special.
	if plKey == 0 {
		if path, err := uriPath(uri); err == nil {
			path, _, _ = strings.Cut(path, "?")
			if m := reMetadataPath.FindStringSubmatch(path); len(m) > 0 {
				if k, err := frontend.ParseRatingKey(m[1]); err == nil && k.Kind() == frontend.KindShow {
					episodeCtx := frontend.WithCompleteEpisodeList(frontend.WithColdDetail(s.exp().NoProviderWait(ctx), k), k)
					eps, _ := s.metadataGrandchildren(episodeCtx, pr, k)
					byKey := make(map[frontend.RatingKey]*frontend.Title, len(eps))
					for n := range eps {
						byKey[eps[n].Key] = &eps[n]
					}
					keepSpecials := s.isQueueSpecial(ctx, pr, byKey[start])
					filtered := keys[:0]
					for _, item := range keys {
						if s.isQueueSpecial(ctx, pr, byKey[item]) == keepSpecials {
							filtered = append(filtered, item)
						}
					}
					keys = filtered
				}
			}
		}
	}

	startIdx := 0
	if start != 0 {
		startIdx = -1
		for i, k := range keys {
			if k == start {
				startIdx = i
				break
			}
		}
		if startIdx < 0 && playlistID == "" && plKey == 0 && q.Get("continuous") == "1" {
			if reseeded, ok := s.reseedQueueAtKey(ctx, pr, uri, keys, start); ok {
				keys, startIdx = reseeded, 0
			}
		}
		if startIdx < 0 || !s.queueStartPlayable(ctx, pr, start) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
	}
	keys, baseOffset, tailCount := windowKeys(keys, startIdx)
	selectedIdx := startIdx - baseOffset

	baseOffset += playlistBefore
	tailCount += playlistAfter

	// Cinema Trailers and the owner's pre-roll: prepend them before the
	// feature and warm the feature while they play. A pre-roll needs no
	// extrasPrefixCount; it never precedes a resume.
	prefixAt := -1
	if !shuffle && len(keys) > 0 {
		n, err := strconv.Atoi(q.Get("extrasPrefixCount"))
		cinema := err == nil && n > 0
		featureIdx := selectedIdx
		feature := keys[featureIdx]
		var prefix []frontend.RatingKey
		if cinema && feature.Kind() == frontend.KindMovie {
			prefix = s.cinemaTrailerKeys(ctx, pr, feature, n)
		}
		if preroll, order := s.prerollKey(ctx, pr, feature, cinema); preroll != 0 {
			if order == frontend.PrerollAfterTrailers {
				prefix = append(prefix, preroll)
			} else {
				prefix = append([]frontend.RatingKey{preroll}, prefix...)
			}
		}
		if len(prefix) > 0 {
			merged := append([]frontend.RatingKey(nil), keys[:featureIdx]...)
			merged = append(append(merged, prefix...), keys[featureIdx:]...)
			keys = merged
			prefixAt = featureIdx
			s.prewarmFeature(ctx, pr, feature, s.clientCaps(pr))
		}
	}
	snap, err := s.queues.CreateWith(pr.User.ID, pr.ClientID, keys, s.now(), func(p *playQueue) {
		p.SourceURI = uri
		if len(keys) > 0 && !strings.HasPrefix(uri, "library://") {
			if path, e := uriPath(uri); e == nil {
				authority := s.identity().MachineIdentifier
				if strings.HasPrefix(uri, "server://") {
					authority, _, _ = strings.Cut(strings.TrimPrefix(uri, "server://"), "/")
				}
				kind := "item"
				sourceKey := keyFromPath(path)
				cleanPath, _, _ := strings.Cut(path, "?")
				if strings.Contains(cleanPath, ",") || strings.Contains(cleanPath, "/sections/") || strings.HasSuffix(cleanPath, "/children") || strings.HasSuffix(cleanPath, "/allLeaves") || strings.HasSuffix(cleanPath, "/grandchildren") || sourceKey.Kind() == frontend.KindShow || sourceKey.Kind() == frontend.KindSeason || sourceKey.Kind() == frontend.KindCollection {
					kind = "directory"
				} else if sourceKey.IsPluginKey() {
					if t, err := s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, sourceKey); err == nil && t != nil && (t.Type == frontend.TypeShow || t.Type == frontend.TypeSeason) {
						kind = "directory"
					}
				}
				p.SourceURI = "library://" + authority + "/" + kind + "/" + url.QueryEscape(path)
			}
		}
		p.PlaylistID, p.PlaylistTitle = plKey, plTitle
		p.BaseOffset, p.TailCount = baseOffset, tailCount
		if len(p.Items) > 0 {
			p.Selected = selectedIdx
		}
		if prefixAt >= 0 {
			p.Selected = prefixAt // playback starts with the first trailer
		}
		if shuffle {
			frontend.ShuffleQueue(p)
		}
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.writePlayQueue(w, r, snap, true)
}

func (s *Server) queuePlaylist(ctx context.Context, pr *Request, key frontend.RatingKey) (*frontend.Playlist, error) {
	if key.IsPluginKey() {
		t, err := s.pluginPlaylistTitle(ctx, pr, key)
		if err != nil {
			return nil, err
		}
		return &frontend.Playlist{Key: key, Title: t.Title}, nil
	}
	return s.playlist(ctx, pr.User, key)
}

// reseedQueueAtKey rebuilds a continuous show queue from start when the client
// seeded it at one episode (Plezy: the show's first) but pressed an episode of
// the same show outside the seed's presented season, which continuous
// expansion deliberately does not load. The queue then runs from start to the
// end of start's own season, as if the client had seeded it there.
func (s *Server) reseedQueueAtKey(ctx context.Context, pr *Request, uri string, seed []frontend.RatingKey, start frontend.RatingKey) ([]frontend.RatingKey, bool) {
	if len(seed) == 0 || seed[0].Kind() != frontend.KindEpisode || start.Kind() != frontend.KindEpisode {
		return nil, false
	}
	path, err := uriPath(uri)
	path, _, _ = strings.Cut(path, "?")
	if err != nil || strings.TrimSuffix(path, "/") != "/library/metadata/"+seed[0].String() {
		return nil, false
	}
	seedTitle, err := s.metadataTitle(ctx, pr, seed[0])
	if err != nil || seedTitle == nil {
		return nil, false
	}
	startTitle, err := s.metadataTitle(ctx, pr, start)
	if err != nil || startTitle == nil || startTitle.IsFutureRelease(s.now()) {
		return nil, false
	}
	if show := titleShow(seedTitle); show == 0 || show != titleShow(startTitle) {
		return nil, false
	}
	if s.presentedParent(ctx, pr, seedTitle) == s.presentedParent(ctx, pr, startTitle) {
		return nil, false
	}
	keys, err := s.expandQueueURI(ctx, pr, "/library/metadata/"+start.String(), true)
	if err != nil || len(keys) == 0 || keys[0] != start {
		return nil, false
	}
	return keys, true
}

func (s *Server) queueStartPlayable(ctx context.Context, pr *Request, key frontend.RatingKey) bool {
	if key.Kind() == frontend.KindExtra {
		_, ok := s.extraMetadataByKey(ctx, pr, key)
		return ok
	}
	t, err := s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, key)
	if err != nil || t == nil || !s.pluginAwarePlayable(ctx, pr.User, t) {
		return false
	}
	return len(s.visibleTitles(pr.User, []frontend.Title{*t})) > 0
}

// continuousKeys resolves a play queue URI, capped to maxExpand; with
// continuous=1 a single episode expands to the remaining episodes in its
// presented season.
func (s *Server) continuousKeys(ctx context.Context, pr *Request, uri string, continuous bool) ([]frontend.RatingKey, error) {
	keys, err := s.expandQueueURI(ctx, pr, uri, continuous)
	return capKeys(keys), err
}

func (s *Server) expandQueueURI(ctx context.Context, pr *Request, uri string, continuous bool) ([]frontend.RatingKey, error) {
	if strings.HasPrefix(uri, "server://") {
		authority, _, _ := strings.Cut(strings.TrimPrefix(uri, "server://"), "/")
		if authority != s.identity().MachineIdentifier {
			return nil, nil
		}
	}
	keys, err := s.expandURI(ctx, pr, uri)
	if err != nil {
		return nil, err
	}
	if !continuous || len(keys) != 1 || keys[0].Kind() != frontend.KindEpisode {
		return keys, nil
	}
	ep := keys[0]
	title, err := s.metadataTitle(ctx, pr, ep)
	if err != nil || title == nil {
		return keys, nil
	}
	parent := s.presentedParent(ctx, pr, title)
	if parent == 0 {
		return keys, nil
	}
	eps, err := s.metadataChildren(ctx, pr, parent)
	if err != nil {
		return keys, nil
	}
	for i, e := range eps {
		if e.Key == ep {
			candidates := make([]frontend.Title, 0, len(eps)-i)
			for _, candidate := range eps[i+1:] {
				// Presented seasons: an episode order may place a TMDB special
				// inside a regular season, where it belongs in the queue.
				if (title.Season > 0 && s.isQueueSpecial(ctx, pr, &candidate)) || (!candidate.Released.IsZero() && candidate.Released.After(s.now())) {
					continue
				}
				candidates = append(candidates, candidate)
			}
			candidates = s.availableForViewer(ctx, pr.User, s.visibleTitles(pr.User, candidates))
			return append([]frontend.RatingKey{ep}, titleKeys(candidates)...), nil
		}
	}
	return keys, nil
}

// isQueueSpecial identifies a special outside an explicitly interleaved order.
func (s *Server) isQueueSpecial(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if t == nil || t.Season != 0 {
		return false
	}
	if s.episodeOrder() != nil && viewerEpisodeOrder(t) {
		if season, _, _, ok := s.episodeOrder().Position(ctx, pr.User, t.Key); ok && season > 0 {
			return false
		}
	}
	return true
}

// keyFromPath extracts a rating key from "/library/metadata/123" or "123".
func keyFromPath(p string) frontend.RatingKey {
	if p == "" {
		return 0
	}
	if i := strings.Index(p, "/library/metadata/"); i >= 0 {
		p = p[i+len("/library/metadata/"):]
	}
	p, _, _ = strings.Cut(p, "/")
	p, _, _ = strings.Cut(p, "?")
	k, err := frontend.ParseRatingKey(p)
	if err != nil {
		return 0
	}
	return k
}

func (s *Server) pqParam(w http.ResponseWriter, r *http.Request) (int64, *frontend.User, bool) {
	u := FromContext(r.Context()).User
	id, err := strconv.ParseInt(chi.URLParam(r, "pq"), 10, 32)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest)
		return 0, nil, false
	}
	if u == nil {
		writeHTTPError(w, http.StatusNotFound)
		return 0, nil, false
	}
	return id, u, true
}

func (s *Server) handlePlayQueue(w http.ResponseWriter, r *http.Request) {
	id, u, ok := s.pqParam(w, r)
	if !ok {
		return
	}
	var snap playQueue
	if r.URL.Query().Get("own") == "1" {
		snap, ok = s.queues.Take(id, u.ID, FromContext(r.Context()).ClientID, s.now())
	} else {
		snap, ok = s.queues.Get(id, u.ID)
	}
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	s.writePlayQueue(w, r, snap, q.Has("center") || q.Get("own") == "1")
}

// handlePlayQueueMutate covers PUT /playQueues/{id} (add) and the
// shuffle/unshuffle/reset/clear/remove/move sub-resources.
func (s *Server) handlePlayQueueMutate(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, u, ok := s.pqParam(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		pr := FromContext(ctx)
		q := r.URL.Query()
		if !validQueueWindow(q) {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		if op == "move" && q.Has("after") && q.Get("after") == "" {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		if existing, found := s.queues.Get(id, u.ID); found {
			if existing.LiveSession != "" {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			// Once the viewer has explicitly queued content, PMS refuses
			// shuffle controls rather than replacing that Up Next order.
			if (op == "shuffle" || op == "unshuffle") && existing.LastAdded != 0 {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
		}
		var addKeys []frontend.RatingKey
		if op == "add" {
			var err error
			switch {
			case q.Get("uri") != "":
				addKeys, err = s.continuousKeys(ctx, pr, q.Get("uri"), q.Get("continuous") == "1")
			case q.Get("playlistID") != "":
				var k frontend.RatingKey
				if k, err = frontend.ParseRatingKey(q.Get("playlistID")); err == nil {
					addKeys, err = s.expandKey(ctx, pr, k)
				}
			}
			if err != nil {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
		pre, err := s.queues.Preallocate(addKeys)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		itemID, _ := strconv.ParseInt(chi.URLParam(r, "item"), 10, 64)
		var bad bool
		var before playQueue
		var removedSelected bool
		snap, ok := s.queues.With(id, u.ID, s.now(), func(p *playQueue) {
			before = p.Snapshot()
			removedSelected = false
			bad = false // a clustered edit may run again after a conflict
			switch op {
			case "add":
				s.queues.AddItems(p, addKeys, pre, q.Get("next") == "1")
			case "shuffle":
				s.queues.Reshuffle(p, true)
			case "unshuffle":
				s.queues.Reshuffle(p, false)
			case "reset":
				p.Selected = 0
				p.Version++
			case "clear":
				// Keep the playing item, drop the rest.
				if p.Selected >= 0 && p.Selected < len(p.Items) {
					p.Items = []pqItem{p.Items[p.Selected]}
				} else {
					p.Items = nil
				}
				p.Selected = 0
				p.BaseOffset = 0
				p.TailCount = 0
				p.Original, p.Shuffled = nil, false
				p.Version++
			case "remove":
				idx := frontend.QueueItemIndex(p.Items, itemID)
				if idx < 0 {
					bad = true
					return
				}
				removedSelected = idx == p.Selected
				p.Items = append(p.Items[:idx], p.Items[idx+1:]...)
				if idx < p.Selected {
					p.Selected--
				}
				if removedSelected && p.Selected >= len(p.Items) {
					p.Selected = -1
				}
				p.ReanchorAdded()
				p.Version++
			case "move":
				idx := frontend.QueueItemIndex(p.Items, itemID)
				if idx < 0 {
					bad = true
					return
				}
				if q.Get("after") == strconv.FormatInt(itemID, 10) {
					bad = true
					return
				}
				var selID int64
				if p.Selected >= 0 && p.Selected < len(p.Items) {
					selID = p.Items[p.Selected].ID
				}
				it := p.Items[idx]
				rest := append(append([]pqItem(nil), p.Items[:idx]...), p.Items[idx+1:]...)
				to := 0
				if after, err := strconv.ParseInt(q.Get("after"), 10, 64); err == nil && after > 0 {
					if a := frontend.QueueItemIndex(rest, after); a >= 0 {
						to = a + 1
					}
				}
				p.Items = append(rest[:to], append([]pqItem{it}, rest[to:]...)...)
				p.Selected = frontend.QueueItemIndex(p.Items, selID)
				p.ReanchorAdded()
				p.Version++
			}
		})
		if !ok || bad {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if op == "remove" {
			before.SuppressItem = itemID
			if removedSelected {
				before.SuppressRows = true
				before.SuppressMetadata = true
				before.ForceOffsetZero = true
			}
			s.writePlayQueue(w, r, before, false)
			return
		}
		s.writePlayQueue(w, r, snap, false)
	}
}

func (s *Server) writePlayQueue(w http.ResponseWriter, r *http.Request, pq playQueue, playIntent bool) {
	if frontend.IsCatchUpID(pq.LiveSession) {
		s.writeCatchUpQueue(w, r, pq)
		return
	}
	if pq.LiveSession != "" {
		s.writeLivePlayQueue(w, r, pq)
		return
	}
	// The queue's write is done; the rest only reads. Queue requests are
	// POST/PUT, so they arrive without the read memo GETs get, and every
	// item would otherwise re-read the same viewer rows (track rules and
	// memories, resume records, server settings) once per item and version.
	if !reqmemo.Active(r.Context()) {
		r = r.WithContext(reqmemo.With(r.Context()))
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	if !validQueueWindow(q) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	center := pq.Selected
	if q.Has("center") {
		id, err := strconv.ParseInt(q.Get("center"), 10, 64)
		center = -1
		if err == nil {
			center = frontend.QueueItemIndex(pq.Items, id)
		}
	}
	lo, hi := 0, 0
	if center >= 0 && center < len(pq.Items) {
		lo, hi = 0, len(pq.Items)
		if q.Has("window") {
			n, _ := strconv.Atoi(q.Get("window"))
			if n == 0 {
				lo, hi = center, center
			} else {
				lo, hi = max(0, center-n), min(len(pq.Items), center+n+1)
			}
		}
		before, _ := queueFlag(q, "includeBefore")
		after, _ := queueFlag(q, "includeAfter")
		if q.Has("includeBefore") && !before {
			lo = min(hi, center+1)
		}
		if q.Has("includeAfter") && !after {
			hi = max(lo, center)
		}
	}
	if pq.SuppressRows {
		lo, hi = 0, 0
	}
	slice := pq.Items[lo:hi]
	keys := make([]frontend.RatingKey, len(slice))
	for i, it := range slice {
		keys[i] = it.Key
	}
	// Selection identity is independent of the requested centre/window.
	if pq.Selected >= 0 && pq.Selected < len(pq.Items) && !pq.SuppressMetadata {
		keys = append(keys, pq.Items[pq.Selected].Key)
	}
	titles := s.visibleTitlesWith(s.visibilityCtx(ctx), pr.User, s.getTitles(withStoredPolicy(ctx), dedupeKeys(keys)))
	ctx = s.withSeriesRows(ctx, pr.User, titles)
	byKey := make(map[frontend.RatingKey]*frontend.Title, len(titles))
	for i := range titles {
		byKey[titles[i].Key] = &titles[i]
	}
	state := s.stateFor(ctx, pr, titles)

	var selItem pqItem
	if pq.Selected >= 0 && pq.Selected < len(pq.Items) {
		selItem = pq.Items[pq.Selected]
	}
	now := s.now()
	recorded := 0
	for i := range titles {
		if isPlayable(titles[i].Type) {
			s.recentClients.recordTitle(r, pr, titles[i].Key, now)
			recorded++
			if recorded >= 50 {
				break
			}
		}
	}
	targetItem := selItem
	if center >= 0 && center < len(pq.Items) {
		targetItem = pq.Items[center]
	}
	// A plugin item is prepared by its own resolver when the client asks for
	// the playback decision; the catalogue warm-up below does not apply to it.
	if targetTitle, ok := byKey[targetItem.Key]; ok && !targetItem.Key.IsPluginKey() {
		if !(playIntent && s.probePlayIntent(ctx, pr, targetTitle, targetItem.ID)) {
			if pr != nil && pr.detailWaitUntil.IsZero() {
				startDetailPageWait(pr)
			}
			s.warmDetail(ctx, pr, targetTitle)
		}
		if ctx.Err() != nil {
			return
		}
	}
	mc := libraryContainer()
	mc.AllowSync = nil
	mc.Extra = []model.Attr{model.A("playQueueID", pq.ID), model.A("playQueueShuffled", pq.Shuffled), model.A("playQueueVersion", pq.Version)}
	if len(pq.Items) > 0 || pq.Selected < 0 {
		offset := max(0, pq.Selected)
		if !pq.Shuffled && pq.Selected >= 0 {
			offset += pq.BaseOffset
		}
		if pq.ForceOffsetZero {
			offset = 0
		}
		total := pq.BaseOffset + len(pq.Items) + pq.TailCount
		mc.Extra = append(mc.Extra, model.A("playQueueSelectedItemOffset", offset), model.A("playQueueTotalCount", total))
	}
	if selItem.ID != 0 {
		mc.Extra = append(mc.Extra, model.A("playQueueSelectedItemID", selItem.ID))
		selectedVisible := byKey[selItem.Key] != nil
		if selItem.Key.Kind() == frontend.KindExtra {
			_, selectedVisible = s.extraMetadataByKey(ctx, pr, selItem.Key)
		}
		if selectedVisible && !pq.SuppressMetadata {
			mc.Extra = append(mc.Extra, model.A("playQueueSelectedMetadataItemID", selItem.Key.String()))
		}
	}
	if pq.PlaylistID == 0 {
		mc.Extra = append(mc.Extra, model.A("playQueueSourceURI", pq.SourceURI))
	}
	if pq.LastAdded != 0 {
		mc.Extra = append(mc.Extra, model.A("playQueueLastAddedItemID", pq.LastAdded))
	}
	if pq.PlaylistID != 0 {
		mc.Extra = append(mc.Extra, model.A("playQueuePlaylistID", pq.PlaylistID.String()), model.A("playQueuePlaylistTitle", pq.PlaylistTitle))
	}
	pr.versionFlowKey = selItem.Key
	pr.versionItemKey = selItem.Key
	// The rows a client pages through are the items that render; a page
	// renders only its own rows, never the whole queue.
	type queueRow struct {
		it    pqItem
		t     *frontend.Title
		extra *model.Metadata
	}
	var rows []queueRow
	for _, it := range slice {
		if it.ID == pq.SuppressItem {
			continue
		}
		if it.Key.Kind() == frontend.KindExtra {
			if md, ok := s.extraMetadataByKey(ctx, pr, it.Key); ok {
				rows = append(rows, queueRow{it: it, extra: &md})
			}
			continue
		}
		if t, ok := byKey[it.Key]; ok {
			rows = append(rows, queueRow{it: it, t: t})
		}
	}
	if pr.HasPage {
		lo, hi := pr.window(len(rows))
		rows = rows[lo:hi]
	}
	page := make([]frontend.Title, 0, len(rows))
	for _, row := range rows {
		if row.t != nil {
			page = append(page, *row.t)
		}
	}
	ctx = s.withCachedPlexMeta(ctx, page)
	if len(rows) > 1 {
		o := renderOpts{detail: true, media: true}
		s.preloadUltraBlur(ctx, page)
		s.preloadShowLanguages(ctx, pr, page, o)
		s.preloadTrackChoices(ctx, pr, page, o)
	}
	// PlayQueue rows are playback lists, not detail opens: attach an empty
	// credits snapshot so per-row metadata() calls never hit plexguid_mappings
	// or plexguid_title_credits one row at a time.
	ctx = s.withPlexCredits(ctx, nil, nil, false)
	var slotPage *slotMediaPage
	if len(rows) > 1 {
		slotPage = &slotMediaPage{}
	}
	if len(rows) > 0 {
		mc.Metadata = make([]model.Metadata, len(rows))
	}
	catalogCtx := s.exp().NoProviderWait(ctx)
	for i, row := range rows {
		md := &mc.Metadata[i]
		if row.extra != nil {
			*md = *row.extra
		} else {
			rowCtx := catalogCtx
			if row.t.Key.IsPluginKey() {
				rowCtx = ctx
			}
			s.metadataInto(rowCtx, pr, row.t, renderOpts{detail: true, media: true, playbackResponse: true, listRender: len(rows) > 1 && row.it.ID != selItem.ID, state: state, slotPage: slotPage}, md)
		}
		md.PlayQueueItemID = row.it.ID
	}
	s.finishSlotPage(ctx, pr, slotPage)
	applyExcludedElements(mc.Metadata, excludedElements(q))
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

func dedupeKeys(ks []frontend.RatingKey) []frontend.RatingKey {
	seen := make(map[frontend.RatingKey]bool, len(ks))
	out := ks[:0:0]
	for _, k := range ks {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func validQueueWindow(q url.Values) bool {
	if q.Has("includeBefore") && q.Has("includeAfter") {
		before, _ := queueFlag(q, "includeBefore")
		after, _ := queueFlag(q, "includeAfter")
		if !before && !after {
			return false
		}
	}
	for _, name := range []string{"includeBefore", "includeAfter"} {
		if _, ok := queueFlag(q, name); !ok {
			return false
		}
	}
	if q.Has("window") {
		n, err := strconv.Atoi(q.Get("window"))
		if err != nil || n < 0 {
			return false
		}
	}
	return true
}

type pqItem = frontend.QueueItem
type playQueue = frontend.PlayQueue

const maxQueues = frontend.MaxPlayQueues
