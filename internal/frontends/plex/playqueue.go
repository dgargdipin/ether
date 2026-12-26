package plex

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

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

type playlistQueueShuffleReader interface {
	ShuffleQueueWindow(context.Context, int64, frontend.RatingKey, frontend.RatingKey, uint64, int) (*frontend.Playlist, []int, int, error)
}

func (s *Server) handlePlayQueueCreate(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	// URI expansion and visibility reads also repeat viewer and show facts.
	r = r.WithContext(reqmemo.With(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	if pr.User == nil {
		writeHTTPError(w, http.StatusUnauthorized)
		return
	}
	pr.sourceTrackRequestAt = started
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
	var shuffleSeed uint64
	var shuffleOrder []int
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
		if shuffle && k.Kind() == frontend.KindPlaylist {
			shuffleSeed = rand.Uint64()
			if load, ok := s.playlists().(playlistQueueShuffleReader); ok {
				pl, shuffleOrder, playlistAfter, err = load.ShuffleQueueWindow(ctx, pr.User.ID, k, start, shuffleSeed, maxExpand)
			} else {
				pl, err = s.queuePlaylist(ctx, pr, k)
				if err == nil && pl.SmartURI == "" {
					pl, shuffleOrder, playlistAfter, err = frontend.ShufflePlaylistWindow(pl, start, shuffleSeed, maxExpand)
				}
			}
		} else if load, ok := s.playlists().(playlistQueueWindowReader); ok && k.Kind() == frontend.KindPlaylist {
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
		keys, err = s.expandQueueURIAt(ctx, pr, uri, q.Get("continuous") == "1", start)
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
			s.log.Debug("play queue source could not be read", "notFound", errors.Is(err, frontend.ErrNotFound))
			if errors.Is(err, frontend.ErrNotAvailable) || errors.Is(err, frontend.ErrUnreleased) {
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

	if q.Get("type") != "video" && len(keys) > 0 {
		if path, err := uriPath(uri); err == nil {
			key := keyFromPath(path)
			if key.IsPluginKey() && (start == 0 || start == key) {
				if book, err := s.kindItem(frontend.WithNoContainerExpand(ctx), pr, key); err == nil && s.isSpokenAlbum(ctx, book) {
					start = keys[0]
					if !shuffle && q.Get("resume") != "0" && q.Get("viewOffset") != "0" {
						if resumed := s.spokenResumeKey(ctx, pr, book, keys); resumed != 0 {
							start = resumed
						}
					}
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
	if plKey == 0 && !shuffle && q.Get("continuous") == "1" && startIdx < len(keys) {
		keys = s.watchOrderQueue(ctx, pr, keys, startIdx)
	}
	keys, baseOffset, tailCount := windowKeys(keys, startIdx)
	selectedIdx := startIdx - baseOffset

	baseOffset += playlistBefore
	tailCount += playlistAfter

	// Cinema Trailers and the owner's pre-roll: prepend them before the
	// feature and prepare its source if there are clips to play first.
	// The owner's pre-roll can play without extrasPrefixCount and is
	// skipped when resuming without Cinema Trailers.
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
		stageSource := len(prefix) > 0
		var allowPreroll func() bool
		if preroll, order := s.prerollKey(ctx, pr, feature, cinema); preroll != 0 {
			if order == frontend.PrerollAfterTrailers {
				prefix = append(prefix, preroll)
			} else {
				prefix = append([]frontend.RatingKey{preroll}, prefix...)
			}
		}
		if len(prefix) > 0 {
			s.introSequences.Remember(pr.User.ID, pr.ClientID, feature, prefix, s.now())
			_, stagesSource := s.playback().(frontend.PlaybackPrepareWithin)
			if stageSource && stagesSource && !s.isExpKindKey(feature) && (feature.Kind() == frontend.KindMovie || feature.Kind() == frontend.KindEpisode) &&
				(cinema && s.extrasEnabled() || s.prerollsActive(ctx)) && !libraryToolClient(pr) {
				allowPreroll = s.prepareQueueFeature(r, pr, feature, uri)
			}
		}
		pr.queueSourceFailed = len(prefix) > 0 && allowPreroll != nil && !allowPreroll()
		if pr.queueSourceFailed {
			s.introSequences.Forget(pr.User.ID, pr.ClientID, feature)
		}
		if len(prefix) > 0 && !pr.queueSourceFailed {
			merged := append([]frontend.RatingKey(nil), keys[:featureIdx]...)
			merged = append(append(merged, prefix...), keys[featureIdx:]...)
			keys = merged
			prefixAt = featureIdx
			if allowPreroll == nil {
				s.prewarmFeature(ctx, pr, feature, s.clientCaps(pr))
			}
		}
	}
	var finishCreation func()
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
				} else if s.isExpKindKey(sourceKey) {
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
		if len(shuffleOrder) > 1 {
			p.StartPlaylistShuffle(shuffleSeed, shuffleOrder)
		} else if shuffle && len(p.Items) > 0 {
			// Creation chooses a new starting item. The shared shuffle keeps
			// the selection fixed for shuffling an already playing queue.
			p.Selected = rand.IntN(len(p.Items))
			frontend.ShuffleQueue(p)
		}
		if s.usesSharedSubtitleProbe(pr) && p.Selected >= 0 && p.Selected < len(p.Items) {
			finishCreation = s.queueProbeWaits.beginCreation(queueProbeKey{pr.User.ID, pr.ClientID, p.Items[p.Selected].ID})
		}
	})
	if finishCreation != nil {
		defer finishCreation()
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if len(snap.Items) == 0 {
		s.reportEarlyPlayFailure(r, frontend.ErrNotFound)
	}
	renderStarted := time.Now()
	s.writePlayQueue(w, r, snap, true)
	if queueType := q.Get("type"); queueType == "audio" || queueType == "music" {
		s.log.Info("Plex music queue timing", "items", len(snap.Items),
			"build_ms", renderStarted.Sub(started).Milliseconds(),
			"render_ms", time.Since(renderStarted).Milliseconds())
	}
}

// The queue can carry a stable Part/Media ID or the position from the
// viewer's issued version list. With no selection the feature prepares as Auto.
func queueFeatureQuery(r *http.Request, feature frontend.RatingKey, uri string) url.Values {
	q := r.URL.Query()
	path, _ := uriPath(uri)
	if target, err := url.Parse(path); err == nil && (keyFromPath(target.Path) == feature || strings.HasPrefix(target.Path, "/library/parts/")) {
		for _, name := range []string{"mediaID", "mediaIndex"} {
			if !q.Has(name) {
				q.Set(name, target.Query().Get(name))
			}
		}
		if _, ok := partIDFromPath(target.Path); ok && !q.Has("path") {
			q.Set("path", target.Path)
		}
	}
	if _, ok := partIDFromPath(q.Get("key")); ok && !q.Has("path") {
		q.Set("path", q.Get("key"))
	}
	q.Set("key", "/library/metadata/"+feature.String())
	if !q.Has("directPlay") {
		q.Set("directPlay", "1")
	}
	return q
}

func (s *Server) prepareQueueFeature(r *http.Request, pr *Request, feature frontend.RatingKey, uri string) func() bool {
	q := queueFeatureQuery(r, feature, uri)
	request := *pr
	return frontend.PreparePrerollAsync(s.ctx, func(ctx context.Context) error {
		play := r.Clone(withRequest(ctx, &request))
		play.URL.RawQuery = q.Encode()
		p, err := s.parsePlayRequest(play)
		if err != nil || p.key != feature {
			return err
		}
		selector := s.resolveVariantSelection(ctx, &request, &p)
		if p.mediaIndex > 0 && p.requestedPart == 0 && selector == "" {
			return frontend.ErrVersionUnavailable
		}
		if isRokuClient(request.Platform, request.Product) && frontend.IsAutoVersionSelector(selector) {
			// Roku declares its HLS limits on /decision.
			return nil
		}
		caps := p.sourceSelectionCaps()
		if isReleaseChoice(selector) {
			caps = s.releaseChoiceCaps(&request, feature)
		}
		ctx = frontend.WithExplicitPlay(p.sourceDecisionContext(withRequest(ctx, &request)))
		prepared, err := s.prepareIssuedVersion(ctx, &request, feature, caps, selector, true, false)
		if err == nil && prepared != nil {
			s.introSequences.BindSource(request.User.ID, request.ClientID, feature, prepared.ID, s.now())
		}
		return err
	})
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
	if err != nil || startTitle == nil || s.futurePlaybackTitle(startTitle) {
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
	kept, _ := s.visibleOrWatchlistTitles(ctx, pr, []frontend.Title{*t})
	return len(kept) != 0
}

func (s *Server) queueUnreleasedError(ctx context.Context, pr *Request, uri string) error {
	path, err := uriPath(uri)
	if err != nil {
		return nil
	}
	path, raw, _ := strings.Cut(path, "?")
	match := reMetadataPath.FindStringSubmatch(path)
	if len(match) == 0 {
		return nil
	}
	key, err := frontend.ParseRatingKey(match[1])
	if err != nil || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindEpisode) {
		return nil
	}
	title, _ := s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, key)
	if title != nil && !s.futurePlaybackTitle(title) {
		return nil
	}
	collection, _ := url.ParseQuery(raw)
	started, caps := s.now(), pr.ClientCaps(0)
	title, err = s.unreleasedPlayback(ctx, pr, key, collection.Get("collection"), title)
	s.noteWatchlistUnreleasedAttempt(ctx, pr, title, caps, started, err)
	s.reportPlaybackFailure(ctx, pr, &playRequest{key: key, caps: caps}, title, err)
	return err
}

// continuousKeys resolves a play queue URI, capped to maxExpand; with
// continuous=1 a single episode expands to the remaining episodes in its
// presented season.
func (s *Server) continuousKeys(ctx context.Context, pr *Request, uri string, continuous bool) ([]frontend.RatingKey, error) {
	keys, err := s.expandQueueURI(ctx, pr, uri, continuous)
	return capKeys(keys), err
}

func (s *Server) expandQueueURI(ctx context.Context, pr *Request, uri string, continuous bool) ([]frontend.RatingKey, error) {
	return s.expandQueueURIAt(ctx, pr, uri, continuous, 0)
}

func (s *Server) expandQueueURIAt(ctx context.Context, pr *Request, uri string, continuous bool, start frontend.RatingKey) ([]frontend.RatingKey, error) {
	if strings.HasPrefix(uri, "server://") {
		authority, _, _ := strings.Cut(strings.TrimPrefix(uri, "server://"), "/")
		if authority != s.identity().MachineIdentifier {
			return nil, nil
		}
	}
	keys, err := s.expandURIWith(ctx, pr, uri, true, func(ctx context.Context, k frontend.RatingKey) ([]frontend.RatingKey, error) {
		return s.expandKeyForQueue(ctx, pr, k, &start)
	})
	if err == nil || errors.Is(err, frontend.ErrNotFound) {
		if releaseErr := s.queueUnreleasedError(ctx, pr, uri); releaseErr != nil {
			return nil, releaseErr
		}
	}
	if err != nil {
		return nil, err
	}
	if continuous && len(keys) == 1 && keys[0].IsPluginKey() {
		if track, err := s.kindItem(frontend.WithNoContainerExpand(ctx), pr, keys[0]); err == nil &&
			track != nil && spokenAudioClass(track.MediaClass) && track.ParentKey != 0 && track.ParentKey != track.Key {
			if book, err := s.kindItem(frontend.WithNoContainerExpand(ctx), pr, track.ParentKey); err == nil && s.isSpokenAlbum(ctx, book) {
				if chapters, err := s.expandKey(ctx, pr, book.Key); err == nil {
					for i, key := range chapters {
						if key == track.Key {
							return chapters[i:], nil
						}
					}
				}
			}
		}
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
			visible := s.availableForViewer(ctx, pr.User, s.visibleTitles(ctx, pr.User, candidates))
			candidates, _ = s.addWatchlistTitles(ctx, pr, candidates, visible)
			return append([]frontend.RatingKey{ep}, titleKeys(candidates)...), nil
		}
	}
	return keys, nil
}

// isTVShow identifies a show with TV season numbering. Plugin projections
// also use the show type for containers such as artists.
func (s *Server) isTVShow(ctx context.Context, t *frontend.Title) bool {
	if t.Type != frontend.TypeShow {
		return false
	}
	if !t.Key.IsPluginKey() {
		return t.Key.Kind() == frontend.KindShow
	}
	if !t.Key.IsPluginItemKey() || t.MediaClass != frontend.MediaClassVideo || t.MediaRole != frontend.MediaRoleShow {
		return false
	}
	base, _ := s.kindSectionBaseForTitle(ctx, t)
	return base == plexBaseShow
}

// filterShowQueue keeps the viewer's presented order within regular episodes
// or within Specials when the request names one as the starting episode.
func (s *Server) filterShowQueue(ctx context.Context, pr *Request, titles []frontend.Title, start frontend.RatingKey) []frontend.Title {
	specials := false
	if start != 0 {
		for _, title := range titles {
			if title.Key == start {
				specials = s.isQueueSpecial(ctx, pr, &title)
				break
			}
		}
	}
	out := make([]frontend.Title, 0, len(titles))
	for _, title := range titles {
		if !frontend.IsTVEpisode(&title) || s.isQueueSpecial(ctx, pr, &title) == specials {
			out = append(out, title)
		}
	}
	return out
}

// isQueueSpecial identifies a special outside an explicitly interleaved order.
func (s *Server) isQueueSpecial(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if !frontend.IsTVEpisode(t) || t.Season != 0 || (t.Key.IsPluginKey() && t.Episode <= 0) {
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

// Replace the queue tail at the first curated item. The queue remains
// bounded and a cycle across overlapping collections cannot repeat a title.
func (s *Server) watchOrderQueue(ctx context.Context, pr *Request, keys []frontend.RatingKey, start int) []frontend.RatingKey {
	next, handled := frontend.WatchOrderNext(ctx, s.exp(), pr.User, keys[start], pr.MixedNextUp)
	if !handled {
		return keys
	}
	keys = keys[:start+1]
	seen := map[frontend.RatingKey]bool{keys[start]: true}
	for next != nil && len(keys)-start < maxWatchOrderQueueItems && !seen[next.Key] {
		seen[next.Key] = true
		keys = append(keys, next.Key)
		next, _ = frontend.WatchOrderNext(ctx, s.exp(), pr.User, next.Key, pr.MixedNextUp)
	}
	return keys
}

func (s *Server) handlePlayQueue(w http.ResponseWriter, r *http.Request) {
	id, u, ok := s.pqParam(w, r)
	if !ok {
		return
	}
	var snap playQueue
	if r.Method != http.MethodHead && r.URL.Query().Get("own") == "1" {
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
				p.Original, p.Shuffled, p.ShuffleSeed = nil, false, 0
				p.ReanchorAdded()
				p.Version++
			case "remove":
				idx := frontend.QueueItemIndex(p.Items, itemID)
				if idx < 0 {
					bad = true
					return
				}
				removedSelected = idx == p.Selected
				p.Items = append(p.Items[:idx], p.Items[idx+1:]...)
				if original := frontend.QueueItemIndex(p.Original, itemID); original >= 0 {
					p.Original = append(p.Original[:original], p.Original[original+1:]...)
				}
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
				lo, hi = center-min(center, n), center+1+min(len(pq.Items)-center-1, n)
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
	titles, usedWatchlist := s.visibleOrWatchlistTitles(ctx, pr, s.getTitles(withStoredPolicy(ctx), dedupeKeys(keys)))
	if usedWatchlist {
		ctx = withShelfMembers(ctx, titles)
	}
	ctx = s.withSeriesRows(ctx, pr.User, titles)
	byKey := make(map[frontend.RatingKey]*frontend.Title, len(titles))
	for i := range titles {
		t := &titles[i]
		// A flat single-file album shares its key with the playable child.
		// Queue rows must describe that child so music clients can open it.
		if s.isSpokenAlbum(ctx, t) && t.ChildCount <= 1 && isPlayable(t.Type) {
			t.SelfChild = true
			t.ParentKey, t.ParentTitle = t.Key, t.Title
		}
		byKey[t.Key] = t
	}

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
	// Use stored artwork for this response. A missing backdrop can refresh
	// the selected album in the background.
	if selected := byKey[selItem.Key]; selected != nil && selected.ItemRef.Plugin() == "ether.music" && selected.BackdropPath == "" {
		if track, ok := selected.MusicTrack(); ok && track.Album.Key != 0 && track.Album.BackdropPath == "" && track.Artist.BackdropPath == "" {
			albumCtx := frontend.WithColdDetail(frontend.WithLocalResponse(ctx), track.Album.Key)
			if album, err := s.kindItem(albumCtx, pr, track.Album.Key); err == nil && album.BackdropPath != "" {
				updated := *selected
				updated.MediaParents = append([]frontend.TitleParent(nil), selected.MediaParents...)
				for i := range updated.MediaParents {
					if updated.MediaParents[i].Key == album.Key {
						updated.MediaParents[i].BackdropPath = album.BackdropPath
						updated.MediaParents[i].UpdatedAt = album.UpdatedAt
					}
				}
				byKey[selItem.Key] = &updated
			}
		}
	}
	targetItem := selItem
	if center >= 0 && center < len(pq.Items) {
		targetItem = pq.Items[center]
	}
	// A plugin item is prepared by its own resolver when the client asks for
	// the playback decision; the catalogue warm-up below does not apply to it.
	var probeTitle *frontend.Title
	if targetTitle, ok := byKey[targetItem.Key]; ok && !s.isExpKindKey(targetItem.Key) && !pr.queueSourceFailed {
		probeTitle = targetTitle
		probeCtx := ctx
		if r.Method == http.MethodPost || q.Get("own") == "1" {
			probeCtx = frontend.WithExplicitPlay(ctx)
		}
		var play *playRequest
		if playIntent {
			queuePlay := r.Clone(probeCtx)
			queuePlay.URL.RawQuery = queueFeatureQuery(r, targetItem.Key, pq.SourceURI).Encode()
			if p, err := s.parsePlayRequest(queuePlay); err == nil && p.key == targetItem.Key {
				play = &p
				pr.sourceTrackSubtitles = p.subtitles
			}
		}
		if !(playIntent && s.probePlayIntent(probeCtx, pr, targetTitle, targetItem.ID, play)) {
			s.scheduleSingleDetailWarm(ctx, pr, targetTitle)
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
	// Keep the resume and scoped track reads pinned through slot rendering.
	ctx = reqmemo.WithPageSnapshot(ctx)
	state := s.stateFor(ctx, pr, page)
	ctx = s.withCachedPlexMeta(ctx, page)
	ctx = s.host.WithReleaseSummaryPage(ctx, page, now)
	ctx = s.withDetailedReleasePage(ctx, pr, page)
	ctx = s.withHubVersionPage(ctx, pr, page)
	ctx = s.withOwnerArtworkPage(ctx, page)
	s.sectionsForTitles(ctx, page)
	s.preloadUltraBlur(ctx, page)
	ctx = s.preloadPageStreams(ctx, pr, page, renderOpts{detail: true, media: true})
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
	catalogCtx := frontend.WithLocalResponse(s.exp().NoProviderWait(ctx))
	for i, row := range rows {
		md := &mc.Metadata[i]
		if row.extra != nil {
			*md = *row.extra
		} else {
			rowCtx := catalogCtx
			if s.isExpKindKey(row.t.Key) && !etherMusicTrack(row.t) {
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
	if probeTitle != nil && ctx.Err() == nil {
		s.watchDetailProbe(pr, probeTitle)
	}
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

const maxWatchOrderQueueItems = 8
