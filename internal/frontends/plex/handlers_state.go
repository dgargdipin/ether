package plex

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// stateKey reads the item key from ratingKey= or key=.
func stateKey(r *http.Request) frontend.RatingKey {
	q := r.URL.Query()
	if k, err := frontend.ParseRatingKey(q.Get("ratingKey")); err == nil {
		return k
	}
	return keyFromPath(q.Get("key"))
}

func msParam(v string) time.Duration {
	return durationParam(v, time.Millisecond)
}

// durationParam parses a non-negative count of unit. NaN, infinities and
// values past the time.Duration range read as 0: converting them would
// yield an implementation-defined (typically negative) duration.
func durationParam(v string, unit time.Duration) time.Duration {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || !(n >= 0) || n*float64(unit) >= float64(math.MaxInt64) {
		return 0
	}
	return time.Duration(n * float64(unit))
}

// handleTimeline is /:/timeline: playback progress from the client.
func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	received := s.now()
	if s.handleLiveTimeline(w, r) || s.catchUpTimeline(w, r) {
		return
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	origin := frontend.WatchOrigin{
		SuppressMetadataRefresh: true, TimelinePositionOmitted: !q.Has("time"),
		Surface: "plex", SessionID: pr.SessionID, ClientID: pr.ClientID,
		DeviceID: s.dashboard().SeeDevice(pr.ClientID, pr.DeviceName, pr.Platform).ID,
	}
	ctx = frontend.WithWatchOrigin(ctx, origin)
	offline := r.Method == http.MethodPost && q.Get("offline") == "1" && q.Has("updated")
	state := q.Get("state")
	var ownerLocked bool
	if !offline {
		if pr.User == nil {
			writeHTTPError(w, http.StatusUnauthorized)
			return
		}
		// Only stopped timelines serialize against decision/start via the
		// per-user/client owner lock; ordinary progress updates (playing,
		// paused, buffering) must not block behind a slow prepare/resolve.
		if state == "stopped" {
			unlockOwner, locked := s.lockPlaybackRequest(w, r)
			if !locked {
				return
			}
			ownerLocked = true
			defer unlockOwner()
		}
	}
	key := stateKey(r)
	if pr.User == nil {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if key == 0 {
		s.write(w, r, &model.MediaContainer{Extra: []model.Attr{model.A("playbackState", "ignore"), model.A("viewOffset", -1)}})
		return
	}
	switch state {
	case "playing", "paused", "stopped", "buffering":
	default:
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	// Reject malformed positions before they can affect playback or watch state.
	// Keep the existing handling of late positions from source switches below.
	for _, name := range []string{"time", "duration"} {
		if q.Has(name) {
			n, err := strconv.ParseInt(q.Get(name), 10, 64)
			if err != nil || n < 0 || n > math.MaxInt64/int64(time.Millisecond) {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
	}
	var queueItem int64
	if !offline {
		key, queueItem = s.queues.TimelineQueue(pr.User.ID, pr.ClientID, key, q.Get("playQueueItemID"), q.Has("playQueueItemID"))
	}
	// Pre-rolls and trailers are synthetic extras, not catalog titles.
	// Acknowledge their timelines without writing feature watch progress.
	if key.Kind() == frontend.KindExtra {
		if key.IsPreroll() {
			if _, _, ok := s.prerollExtra(ctx, key); !ok {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
		} else {
			e, ok := s.extrasLookup(key)
			if !ok {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			title, err := s.catalog().Get(ctx, e.ParentKey)
			if err != nil || !s.visibleOrWatchlistTitle(ctx, pr, title) {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
		}
		s.writeEmpty(w, r)
		return
	}
	var title *frontend.Title
	if key.Kind() == frontend.KindPlaylist {
		if _, err := s.playlist(ctx, pr.User, key); err != nil {
			s.writeErr(w, r, err)
			return
		}
	} else {
		var err error
		title, err = s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, key)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if title == nil {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		ctx = frontend.WithHistoryTitle(ctx, title)
		visible := s.titleVisible(ctx, pr.User, title)
		if s.isExpKindKey(key) {
			visible = s.canSeePluginTitle(ctx, pr.User, title)
		}
		if !visible {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
	}
	if offline {
		s.storeOfflineTimeline(w, r.WithContext(ctx), pr, key, title, received)
		return
	}
	// A stopped old encoder can arrive after the next version's decision
	// within the SAME public player session. Reject it before reporting a
	// stop to the broker, clearing the arm, or closing the new encoder.
	owner := decisionOwner(pr)
	owner.Generation = sanitizeSessionID(q.Get("session"))
	if state == "stopped" && !s.decisionArms.Current(owner, key) {
		s.writeEmpty(w, r)
		return
	}
	s.rememberStreamRequest(r, pr.User, key)
	// A late stop from an explicitly superseded playback must not stop the
	// replacement source or overwrite its progress. Unknown/omitted IDs keep
	// the historical behavior for clients with different request identities.
	if s.playbackOwners.Stale(pr.User.ID, pr.ClientID, key, pr.SessionID) {
		if ownerLocked {
			s.cleanSupersededEncoders(ctx, pr.User.ID, pr.ClientID, key, pr.SessionID)
		}
		s.sessions.remove(trackID(pr.User.ID, pr.ClientID, pr.SessionID))
		s.writeEmpty(w, r)
		return
	}
	offset := msParam(q.Get("time"))
	duration := msParam(q.Get("duration"))
	user := pr.User
	s.log.Debug("playback timeline", "user", user.ID, "client", pr.ClientID, "key", key, "state", state, "position", offset, "duration", duration)
	var ps *frontend.PlaySession
	nativeClient := ""
	if pb := s.playback(); pb != nil {
		if p, ok := pb.SessionFor(user.ID, pr.ClientID, key); ok {
			ps = p
		} else if id := s.nativePlayerClient(pr, key); id != "" {
			ps, _ = pb.SessionFor(user.ID, id, key)
			nativeClient = id
		}
	}
	tids := s.transcodes.forClient(user.ID, pr.ClientID, key)
	tid := trackID(user.ID, pr.ClientID, pr.SessionID)
	// A broken progressive response must not turn a client's terminal EOF
	// estimate into a completion. Keep the last client-reported playhead;
	// encoder output can be buffered ahead of what the viewer actually saw.
	failedProgressive := false
	for _, id := range tids {
		if s.transcoder() != nil {
			if session, ok := s.plexHLSSession(id); ok {
				if failed, ok := session.(frontend.ProgressiveFailureSession); ok && failed.ProgressiveFailed() {
					failedProgressive = true
				}
			}
		}
	}
	if failedProgressive {
		found := false
		for _, activity := range s.sessions.list() {
			if activity.id == tid && activity.key == key {
				offset, duration, found = activity.offset, activity.duration, true
				break
			}
		}
		if !found && s.state() != nil {
			if previous, err := s.state().Get(ctx, user.ID, key); err == nil {
				offset, duration = previous.ViewOffset, previous.Duration
			}
		}
	}
	if saved, ok := s.progressiveStops.get(user.ID, pr.ClientID, pr.SessionID, key, s.now()); ok {
		offset, duration = saved.offset, saved.duration
	}
	if ps != nil {
		// Client duration can be a stale queue estimate. Only a probed duration is
		// authoritative for an active source; estimates cannot establish completion.
		if !ps.Info.Estimated && ps.Info.Duration > 0 {
			duration = ps.Info.Duration
		} else {
			duration = 0
		}
	}
	// When Ether serves this client none of this title's media, the duration
	// is the client's own. One far shorter than the title's runtime is other
	// media reported against it (a detail-page trailer, theme or preview): it
	// never moves the title's resume point, completion or taste.
	foreign := ps == nil && len(tids) == 0 && title != nil && frontend.ForeignMediaDuration(title.Runtime, duration)
	// Some clients carry the previous queue item's playhead into the first
	// timeline for the next item. A position past the item's end is not
	// evidence of watching it: keep the last real position for this item and
	// handle the report (session, stop, encoders) as usual without mutating
	// watch state. Small overshoots near EOF clamp to duration, matching other
	// frontends' progress reports.
	impossible := impossiblePlayhead(offset, duration)
	if impossible {
		s.log.Debug("ignoring impossible playhead", "key", key, "position", offset, "duration", duration)
		offset = s.lastKnownOffset(ctx, user.ID, tid, key)
	} else if duration > 0 && offset > duration {
		offset = duration
	}
	// A failed start cannot write a resume point or consume the completion latch.
	// Source bytes include ffmpeg read-ahead; conversions require output evidence.
	stalled := s.checkStartStall(pr, key, state, offset, tids)
	undelivered := !impossible && !failedProgressive && stalled == "" && s.playbackNeverDelivered(ps, tids)
	if foreign {
		// The session still shows what the client reports; only the
		// title's watch state, history and taste are left untouched.
		ctx = context.WithValue(ctx, noPlaybackDelivery{}, true)
		s.log.Debug("timeline not saved: duration is not this title's media", "key", key, "state", state, "position", offset, "duration", duration, "runtime", title.Runtime)
	}
	if impossible || failedProgressive || stalled != "" || undelivered {
		ctx = context.WithValue(ctx, noPlaybackDelivery{}, true)
		reported := offset
		offset = s.lastKnownOffset(ctx, user.ID, tid, key)
		if undelivered {
			// Never silent: a session that ends here saved no progress (#780).
			level := slog.LevelDebug
			if state == "stopped" {
				level = slog.LevelInfo
			}
			s.log.Log(ctx, level, "timeline not saved: no playback delivered", "key", key, "session", tid, "state", state, "position", reported, "kept", offset)
		}
	}
	if ps != nil && state == "stopped" {
		// EOF after a decoder crash is not a played position. The last nonterminal
		// report is the evidence of where this viewer actually got to.
		offset = min(offset, s.lastKnownOffset(ctx, user.ID, tid, key))
	}
	ctx, watchResult, watchErr := s.timelineWatch(ctx, pr, key, offset, duration, state, queueItem, title, r)
	if watchErr != nil {
		s.writeErr(w, r, watchErr)
		return
	}
	// Foreign media is not playback of this title: no progress, prefetch or
	// session-intent signal reaches the broker for it.
	if !foreign && stalled == "" && !s.reportBrokerTimeline(ctx, pr, key, offset, duration, state, sanitizeSessionID(q.Get("session"))) {
		s.log.Warn("timeline report", "key", key, "state", state)
	}
	if nativeClient != "" {
		// The app's timeline is the only viewer report its native player's
		// session gets: its liveness, stop and viewing time follow it.
		if progress, ok := s.playback().(frontend.PlaybackTimeline); ok {
			progress.PlaybackProgress(user.ID, nativeClient, key, offset, state)
		}
	}
	if reason := stalled; reason != "" {
		// The player took the media and never started. End this attempt
		// with the reason; the stop below closes its encoder and source.
		s.setTermination(tid, reason)
		if failed, ok := s.playback().(frontend.FailedStartRecorder); ok && ps != nil {
			failed.NoteFailedStart(ps.ID, reason)
		}
		s.reportBrokerTimeline(ctx, pr, key, offset, duration, "stopped", sanitizeSessionID(q.Get("session")), true)
	}
	for _, id := range tids {
		if e, ok := s.transcodes.get(id); ok {
			if s.playbackOwners.Stale(user.ID, pr.ClientID, key, e.playbackID) {
				if ownerLocked {
					s.cleanSupersededEncoders(ctx, user.ID, pr.ClientID, key, e.playbackID)
				}
				// Unowned progress must not wait for an encoder transition.
				// Stop or the expiry sweep will retire this stale binding.
				continue
			}
			// An HLS encoder can be restarted under the same binding. Retain
			// the playlist capabilities until playback actually stops.
			if state != "stopped" && e.started && e.requested.protocol != "hls" && !s.transcodeEntryLive(e) {
				s.dropTranscode(id)
				continue
			}
		}
		s.transcodes.touch(id, s.now())
		frontend.NotifyTranscodeActivity(s.transcoder(), id, state)
	}
	pqItem, _ := strconv.ParseInt(q.Get("playQueueItemID"), 10, 64)

	mc := &model.MediaContainer{}
	mc.Bandwidths = s.timelineBandwidths(pr, key, tids, ps)
	mc.TranscodeSess = s.timelineTranscodeSessions(pr, key, tids)
	mc.Size = len(mc.Bandwidths) + len(mc.TranscodeSess)
	if reason, killed := s.takeTermination(tid); killed {
		mc.Extra = []model.Attr{model.A("terminationCode", 2006), model.A("terminationText", reason)}
		state = "stopped"
	}
	if state == "stopped" {
		if !ownerLocked {
			unlockOwner, locked := s.lockPlaybackRequest(w, r)
			if !locked {
				return
			}
			defer unlockOwner()
		}
		if q.Get("state") == "stopped" {
			s.decisionArms.Disarm(owner, key)
		}
		s.endVersionFlow(ctx, s.playIdentityFor(pr, key))
		if e, ok := s.sessions.remove(tid); ok {
			e.offset = offset
			s.notifyPlaying(e, "stopped")
			s.cl.poke()
		} else if s.cl != nil && ps == nil && len(tids) == 0 {
			// The client switched nodes mid-play: the node serving it ends it.
			s.cl.forwardStop(r.Context(), tid, offset)
		}
		if ps != nil {
			s.cancelTrickplayIfIdle(ps)
		}
		for _, id := range tids {
			unlock, err := s.lockEncoder(ctx, id)
			if err != nil {
				return
			}
			if e, ok := s.transcodes.get(id); ok && e.userID == user.ID && e.clientID == pr.ClientID && e.key == key {
				if s.transcoder() != nil {
					s.stopPlexHLS(id)
				}
				s.dropTranscode(id)
			}
			unlock()
		}
	} else {
		if s.versionFlows != nil {
			if _, err := s.versionFlows.call(ctx, s.playIdentityFor(pr, key), nil, versionTouch, s.now(), 0); err != nil {
				s.log.Warn("refresh version flow", "err", err)
			}
		}
		client := *pr
		client.User = nil
		fresh := !s.sessions.has(tid)
		if fresh && s.cl != nil {
			s.sessions.ensure(tid, s.cl.allocSessionKey())
		}
		armed := s.decisionArmed(pr, 0)
		var changed bool
		e := s.sessions.update(tid, func(e *playEntry) {
			nextTranscodeID := ""
			if te, ok := s.activeTranscodeForClient(user.ID, pr.ClientID, pr.SessionID, key, e.transcodeID); ok {
				nextTranscodeID = te.id
			}
			changed = fresh || e.key != key || e.state != state || e.transcodeID != nextTranscodeID
			if e.key != key {
				e.startedAt = s.now()
			}
			e.user = *user
			e.client = client
			e.decisionSeen = e.decisionSeen || armed
			e.playingSeen = e.playingSeen || state == "playing"
			e.key = key
			e.state = state
			e.offset = offset
			e.duration = duration
			e.playQueueItemID = pqItem
			e.transcodeID = nextTranscodeID
			e.updatedAt = s.now()
		})
		s.notifyPlaying(e, state)
		if changed {
			s.cl.poke() // share starts and state changes now; positions ride the heartbeat
		}
	}
	timelineWatchAttrs(mc, watchResult)
	s.observePlaybackReported(pr)
	s.write(w, r, mc)
}

// impossiblePlayhead reports a position more than two seconds past the
// reported duration, which no real playback of the item can produce.
func impossiblePlayhead(offset, duration time.Duration) bool {
	return duration > 0 && offset-duration > 2*time.Second
}

// lastKnownOffset is the item's last real position: this session's report,
// else the viewer's saved state, else the start.
func (s *Server) lastKnownOffset(ctx context.Context, userID int64, tid string, key frontend.RatingKey) time.Duration {
	for _, activity := range s.sessions.list() {
		if activity.id == tid && activity.key == key {
			return activity.offset
		}
	}
	if s.state() != nil {
		if previous, err := s.state().Get(ctx, userID, key); err == nil && previous.ViewOffset <= previous.Duration {
			return previous.ViewOffset
		}
	}
	return 0
}

// handleProgress is the legacy /:/progress?key=&time=&state=.
func (s *Server) handleProgress(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	ctx = frontend.WithWatchOrigin(ctx, frontend.WatchOrigin{SuppressMetadataRefresh: true, Surface: "plex", SessionID: pr.SessionID, ClientID: pr.ClientID})
	q := r.URL.Query()
	if q.Get("key") == "" || q.Get("identifier") == "" || pr.User == nil || s.state() == nil {
		writeHTTPError(w, 400)
		return
	}
	raw, err := strconv.ParseInt(q.Get("key"), 10, 64)
	if err != nil {
		writeHTTPError(w, 500)
		return
	}
	if q.Get("identifier") != "com.plexapp.plugins.library" {
		writeHTTPError(w, 404)
		return
	}
	key := frontend.RatingKey(raw)
	n, err := strconv.ParseInt(q.Get("time"), 10, 64)
	if err != nil || n > math.MaxInt64/int64(time.Millisecond) {
		writeHTTPError(w, 500)
		return
	}
	if n < 0 {
		writeStateMutationOK(w)
		return
	}
	// Unknown integer keys are accepted by this legacy writer but create no row.
	known := false
	var pluginTitle *frontend.Title
	switch key.Kind() {
	case frontend.KindPlaylist:
		if s.playlists() != nil {
			_, err = s.playlists().Get(ctx, pr.User.ID, key)
			known = err == nil
		}
	case frontend.KindCollection, frontend.KindSmart:
		_, err = s.collectionRaw(ctx, pr.User, key)
		known = err == nil
	default:
		if s.isExpKindKey(key) {
			var e error
			pluginTitle, e = s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, key)
			known = e == nil && pluginTitle != nil && s.canSeePluginTitle(ctx, pr.User, pluginTitle)
		} else if s.catalog() != nil {
			var title *frontend.Title
			var e error
			if stored, ok := s.catalog().(frontend.StoredTitleLookup); ok {
				title, e = stored.StoredTitle(ctx, key)
			} else {
				title, e = s.catalog().Get(ctx, key)
			}
			known = e == nil && title != nil && s.titleVisible(ctx, pr.User, title)
		}
	}
	if !known {
		writeStateMutationOK(w)
		return
	}
	offset := time.Duration(n) * time.Millisecond
	if pluginTitle != nil && spokenAudioClass(pluginTitle.MediaClass) {
		status := q.Get("state")
		if status == "" {
			status = "paused"
		}
		_, result, writeErr := s.timelineWatch(frontend.WithHistoryTitle(ctx, pluginTitle), pr, key, offset, pluginTitle.Runtime, status, 0, pluginTitle, r)
		if writeErr != nil {
			s.writeErr(w, r, writeErr)
			return
		}
		if result != nil {
			s.observePlaybackReported(pr)
			writeStateMutationOK(w)
			return
		}
	}
	if legacy, ok := s.state().(frontend.LegacyProgressWriter); ok {
		err = legacy.LegacyProgress(ctx, pr.User.ID, key, offset)
	} else {
		err = s.state().Progress(ctx, pr.User.ID, key, offset, 0, q.Get("state"))
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.observePlaybackReported(pr)
	writeStateMutationOK(w)
}

func (s *Server) handleScrobble(w http.ResponseWriter, r *http.Request)   { s.scrobble(w, r, true) }
func (s *Server) handleUnscrobble(w http.ResponseWriter, r *http.Request) { s.scrobble(w, r, false) }

func (s *Server) scrobble(w http.ResponseWriter, r *http.Request, watched bool) {
	ctx := r.Context()
	pr := FromContext(ctx)
	if s.catchUpScrobble(w, r, watched) {
		return
	}
	ctx = frontend.WithWatchOrigin(ctx, frontend.WatchOrigin{SuppressMetadataRefresh: true, Surface: "plex", SessionID: pr.SessionID, ClientID: pr.ClientID})
	key, ok := s.mutationKey(w, r, false)
	if !ok {
		return
	}
	noExpandCtx := frontend.WithNoContainerExpand(ctx)
	title, titleErr := s.metadataTitle(noExpandCtx, pr, key)
	if titleErr == nil && title != nil {
		ctx = frontend.WithHistoryTitle(ctx, title)
		noExpandCtx = frontend.WithHistoryTitle(noExpandCtx, title)
	}
	if book, span, ok := s.spokenPartState(ctx, pr, title); ok {
		if watched && !span.last {
			// Clients may scrobble every completed track. Only the final
			// track can mark the whole book watched.
			writeStateMutationOK(w)
			return
		}
		if watched {
			st, err := s.state().Get(ctx, pr.User.ID, book.book.Key)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			if st.ViewCount > 0 && st.ViewOffset == 0 {
				writeStateMutationOK(w)
				return
			}
		}
		key, title = book.book.Key, book.book
		ctx = frontend.WithHistoryTitle(ctx, title)
	}
	// Containers mark every episode.
	keys := []frontend.RatingKey{key}
	if key.Kind() == frontend.KindShow || key.Kind() == frontend.KindSeason || (s.isExpKindKey(key) && title != nil && !s.isSpokenAlbum(ctx, title) && (title.Type == frontend.TypeShow || title.Type == frontend.TypeSeason)) {
		episodes, err := s.expandKey(noExpandCtx, pr, key)
		if err != nil {
			s.log.Warn("could not load episodes for watch state change", "key", key, "err", err)
			writeHTTPError(w, http.StatusInternalServerError)
			return
		}
		if len(episodes) == 0 {
			writeStateMutationOK(w)
			return
		}
		keys = episodes
	}
	if native, ok := s.state().(frontend.TreeScrobbler); ok {
		if err := native.ScrobbleTree(ctx, pr.User.ID, key, keys, watched); err != nil {
			s.writeErr(w, r, err)
			return
		}
	} else {
		for _, k := range keys {
			var err error
			if watched {
				err = s.state().Scrobble(ctx, pr.User.ID, k)
			} else {
				err = s.state().Unscrobble(ctx, pr.User.ID, k)
			}
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
		}
	}
	s.log.Info("watch state changed", "user", pr.User.ID, "client", pr.ClientID,
		"key", key, "watched", watched, "items", len(keys))
	// An empty body has no Content-Type. tvOS treats that PUT as a failure
	// and leaves the button on the label it had when the detail opened.
	writeStateMutationOK(w)
}

// handleRate is /:/rate?key=&rating= (0-10, -1 clears).
func (s *Server) handleRate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	ctx = frontend.WithWatchOrigin(ctx, frontend.WatchOrigin{SuppressMetadataRefresh: true, Surface: "plex", SessionID: pr.SessionID, ClientID: pr.ClientID})
	rating, err := strconv.ParseFloat(r.URL.Query().Get("rating"), 64)
	if err != nil || math.IsNaN(rating) || math.IsInf(rating, 0) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	key, ok := s.mutationKey(w, r, true)
	if !ok {
		return
	}
	if rating > 0 {
		promoter := s.vibeSearch()
		if promoter == nil {
			promoter, _ = s.collections().(frontend.VibeSearcher)
		}
		if promoter != nil {
			if _, promoted, err := promoter.PromoteEphemeral(ctx, pr.User, key); err != nil {
				s.writeErr(w, r, err)
				return
			} else if promoted {
				w.WriteHeader(http.StatusOK)
				return
			}
		}
	}
	if native, ok := s.state().(frontend.ExactRater); ok {
		err = native.RateExact(ctx, pr.User.ID, key, rating)
	} else {
		err = s.state().Rate(ctx, pr.User.ID, key, math.Max(0, math.Min(10, rating)))
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeStateMutationOK(w)
}

// handleRemoveFromContinueWatching hides the home row while preserving resume state.
func (s *Server) handleRemoveFromContinueWatching(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	ctx = frontend.WithWatchOrigin(ctx, frontend.WatchOrigin{SuppressMetadataRefresh: true, Surface: "plex", SessionID: pr.SessionID, ClientID: pr.ClientID})
	key, _ := frontend.ParseRatingKey(r.URL.Query().Get("ratingKey"))
	if key == 0 || pr.User == nil || s.state() == nil {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if title, err := s.metadataTitle(ctx, pr, key); err != nil || !s.visibleOrWatchlistTitle(ctx, pr, title) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if hidden, ok := s.state().(frontend.ContinueHider); ok {
		if err := hidden.HideContinue(ctx, pr.User.ID, key); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	if err := s.discoveryRemoveContinue(ctx, pr, key); err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// ---------------------------------------------------------------------------
// Sessions

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	ctx = frontend.WithWatchOrigin(ctx, frontend.WatchOrigin{SuppressMetadataRefresh: true, Surface: "plex", SessionID: pr.SessionID, ClientID: pr.ClientID})
	entries := s.sessionEntries(ctx)
	sort.Slice(entries, func(i, j int) bool { return entries[i].sessionKey < entries[j].sessionKey })
	mc := &model.MediaContainer{}
	for _, e := range entries {
		if !e.playingSeen {
			continue
		}
		if !pr.User.IsOwner && e.user.ID != pr.User.ID {
			continue
		}
		viewer := &Request{
			User:     &e.user,
			ClientID: e.client.ClientID,
			Product:  e.client.Product,
			Platform: e.client.Platform,
			Device:   e.client.Device,
			Model:    e.client.Model,
			Version:  e.client.Version,
		}
		var md model.Metadata
		var sessionTitle *frontend.Title
		if e.key.Kind() == frontend.KindPlaylist {
			pl, err := s.playlist(ctx, &e.user, e.key)
			if err != nil {
				continue
			}
			md = s.playlistMetadata(withRequest(ctx, viewer), pl, false)
		} else {
			t, err := s.metadataTitle(frontend.WithNoContainerExpand(ctx), viewer, e.key)
			if err != nil || t == nil {
				continue
			}
			sessionTitle = t
			md = s.metadata(ctx, viewer, t, renderOpts{media: true, session: true})
		}
		var activeTE *transcodeEntry
		if e.node == "" {
			if te, ok := s.activeTranscodeForSession(e); ok {
				activeTE = te
				if sessionTitle != nil {
					if m, ok := s.sessionTranscodeMedia(sessionTitle, te, viewer, md.LibrarySectionTitle); ok {
						md.Media = []model.Media{m}
					}
				}
			}
		}
		sessionItem(&md)

		md.SessionKey = strconv.Itoa(e.sessionKey)
		md.ViewOffset = ms(e.offset)
		sessionUserID := s.plexAccountIDFor(ctx, &e.user)
		md.User = &model.SessionUser{ID: strconv.FormatInt(sessionUserID, 10), Thumb: s.accountAvatarURL(r, &e.user), Title: e.user.Title}
		if md.User.Title == "" {
			md.User.Title = e.user.Username
		}
		state := e.state
		if state == "" {
			state = "playing"
		}
		title := e.client.DeviceName
		if title == "" {
			title = e.client.Device
		}
		var addr, remotePublic string
		if e.client.RemoteIP.IsValid() {
			addr = e.client.RemoteIP.Unmap().String()
			if e.client.Remote {
				remotePublic = addr
			}
		}
		md.Player = &model.Player{
			Address:             addr,
			Device:              e.client.Device,
			MachineIdentifier:   e.client.ClientID,
			Model:               e.client.Model,
			Platform:            e.client.Platform,
			PlatformVersion:     e.client.PlatformVersion,
			Product:             e.client.Product,
			Profile:             resolvedPlayerProfile(&e.client),
			RemotePublicAddress: remotePublic,
			State:               state,
			Title:               title,
			Version:             e.client.Version,
			Local:               !e.client.Remote,
			Secure:              e.client.Secure,
			UserID:              sessionUserID,
		}
		loc := "lan"
		if e.client.Remote {
			loc = "wan"
		}
		md.Session = &model.Session{ID: e.client.SessionID, Location: loc}
		if md.Session.ID == "" {
			md.Session.ID = e.client.ClientID
		}
		if e.node != "" {
			md.TranscodeSession = e.remoteTS
		} else if activeTE != nil {
			ts := s.servedTranscodeSessionModel(activeTE)
			md.TranscodeSession = &ts
		}
		md.Session.Bandwidth = s.sessionBandwidth(e, activeTE, md)
		sessionClient := e.client
		sessionClient.User = &e.user
		if !e.decisionSeen && !s.decisionArmed(&sessionClient, 0) {
			md.Session = nil
		}
		mc.Metadata = append(mc.Metadata, md)
	}
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

// handleTerminate is the owner's "stop this stream" (sessionId, reason):
// delivered as terminationCode/Text on the client's next timeline.
func (s *Server) handleTerminate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sid := q.Get("sessionId")
	if sid == "" {
		// An empty id would match every session that has no session
		// identifier and stop an arbitrary one.
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	reason := q.Get("reason")
	if reason == "" {
		reason = "The server owner has ended this stream."
	}
	if s.terminateLocal(sid, reason) {
		w.WriteHeader(http.StatusOK)
		return
	}
	// Another node may serve it: that node applies the kill.
	if s.cl != nil {
		for _, e := range s.cl.remoteEntries(r.Context()) {
			if matchesSession(e, sid) {
				s.cl.publish(topicTerminate, terminateEvent{Scope: "plex", ID: sid, Reason: reason, Node: e.node})
				w.WriteHeader(http.StatusOK)
				return
			}
		}
	}
	writeHTTPError(w, http.StatusNotFound)
}

func matchesSession(e playEntry, sid string) bool {
	id := e.client.SessionID
	if id == "" {
		id = e.client.ClientID
	}
	return sid != "" && id == sid
}

// terminateLocal ends a session this node tracks: the stop is delivered as
// terminationCode/Text on the client's next timeline and the source closes.
func (s *Server) terminateLocal(sid, reason string) bool {
	for _, e := range s.sessions.list() {
		if matchesSession(e, sid) {
			unlock, err := s.lockPlaybackOwner(s.ctx, e.user.ID, e.client.ClientID)
			if err != nil {
				return false
			}
			defer unlock()
			if s.playbackOwners.Stale(e.user.ID, e.client.ClientID, e.key, e.client.SessionID) {
				s.cleanSupersededEncoders(s.ctx, e.user.ID, e.client.ClientID, e.key, e.client.SessionID)
				return true
			}

			s.setOwnerTermination(e.id, reason)
			tids := s.transcodes.forClient(e.user.ID, e.client.ClientID, e.key)
			if e.transcodeID != "" && !slices.Contains(tids, e.transcodeID) {
				tids = append(tids, e.transcodeID)
			}
			for _, id := range tids {
				unlockEnc, encErr := s.lockEncoder(s.ctx, id)
				if encErr != nil {
					continue
				}
				if te, ok := s.transcodes.get(id); ok && te.userID == e.user.ID && te.clientID == e.client.ClientID && te.key == e.key {
					if s.transcoder() != nil {
						s.stopPlexHLS(id)
					}
					s.dropTranscode(id)
				}
				unlockEnc()
			}
			if pb := s.playback(); pb != nil {
				if ps, ok := pb.SessionFor(e.user.ID, e.client.ClientID, e.key); ok && ps != nil {
					if stop := s.brokerRuntime(); stop != nil {
						if !stop.StopPlayback(s.ctx, ps.ID) {
							s.adoptBrokerTimeline(s.ctx, &Request{User: &e.user, ClientID: e.client.ClientID, SessionID: e.client.SessionID}, e.key)
							stop.StopPlayback(s.ctx, ps.ID)
						}
					}
				}
			}
			if removed, ok := s.sessions.remove(e.id); ok {
				s.notifyPlaying(removed, "stopped")
				s.cl.poke()
			}
			return true
		}
	}
	return false
}

// termination is an owner stream kill awaiting the client's next timeline.
type termination struct {
	reason    string
	at        time.Time
	delivered bool
	ownerKill bool
}

// terminationTTL bounds how long a kill waits for its client: one that
// never reports again (closed app, lost network) would otherwise keep its
// entry forever.
const terminationTTL = 10 * time.Minute

func (s *Server) setTermination(tid, reason string) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.terms == nil {
		s.terms = map[string]termination{}
	}
	if current, ok := s.terms[tid]; ok && current.ownerKill && s.now().Sub(current.at) <= terminationTTL {
		return
	}
	s.terms[tid] = termination{reason: reason, at: s.now()}
}

// clearAttemptTermination drops a failed attempt's undelivered reason when
// the same player starts a new playback. Plex for Roku keeps one session
// identifier for the whole app run and sends no timeline after a failed
// decision, so the stale reason would otherwise end the next title on its
// first timeline. An owner kill outlives new attempts until its TTL.
func (s *Server) clearAttemptTermination(tid string) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if t, ok := s.terms[tid]; ok && !t.ownerKill {
		delete(s.terms, tid)
	}
}

func (s *Server) takeTermination(tid string) (string, bool) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	t, ok := s.terms[tid]
	if !ok || t.delivered {
		return "", false
	}
	if t.ownerKill {
		t.delivered = true
		s.terms[tid] = t
	} else {
		delete(s.terms, tid)
	}
	return t.reason, true
}

func (s *Server) expireTerminations(now time.Time, ttl time.Duration) {
	s.decisionArms.Expire(now)
	s.termMu.Lock()
	defer s.termMu.Unlock()
	for tid, t := range s.terms {
		if now.Sub(t.at) > ttl {
			delete(s.terms, tid)
		}
	}
}

// playbackTerminated remains true after the one-shot timeline notice, preventing
// a stopped player's byte requests from reopening the same playback session.
func (s *Server) playbackTerminated(pr *Request) bool {
	if pr == nil || pr.User == nil {
		return false
	}
	s.termMu.Lock()
	defer s.termMu.Unlock()
	t, ok := s.terms[trackID(pr.User.ID, pr.ClientID, pr.SessionID)]
	return ok && t.ownerKill && s.now().Sub(t.at) <= terminationTTL
}

func (s *Server) setOwnerTermination(tid, reason string) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.terms == nil {
		s.terms = map[string]termination{}
	}
	s.terms[tid] = termination{reason: reason, at: s.now(), ownerKill: true}
}
