package plex

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

const (
	// playIntentProbeWait caps non-queue play probes and the version work
	// associated with a queue probe.
	playIntentProbeWait = 4 * time.Second
	// playIntentVersionWait bounds the extra wait for header probes on other
	// versions after Auto's probe, on queue and pre-play metadata reads.
	playIntentVersionWait = 1500 * time.Millisecond
	// playIntentActiveQueueWindow bounds how long a client's active PlayQueue
	// classifies a lean pre-play /library/metadata/<id> fetch as play intent
	// for the selected or upcoming queue item.
	playIntentActiveQueueWindow = 30 * time.Minute
	// playIntentSelectedJoinWindow bounds how long a full metadata fetch for
	// the currently selected queue item joins an in-flight play probe right
	// after POST /playQueues without turning later detail-page browsing into a
	// play probe.
	playIntentSelectedJoinWindow = 30 * time.Second
)

const (
	queuePlayProbeWait       = 8 * time.Second
	coldTVQueuePlayProbeWait = time.Second
)

// Fire TV 2026.24.1 uses the queue's audio row in the player even when
// /decision later returns real tracks. Only use a shared preparation when
// playback can validate the same pick against the eventual playback profile.
func (s *Server) androidTrackPicker(pr *Request) bool {
	if plexAndroidClient(pr) {
		return true
	}
	if pr == nil || !strings.EqualFold(pr.Product, "Plex for Amazon FireTV") {
		return false
	}
	_, ok := s.playback().(plexPlayHeaderProber)
	return ok
}

func (s *Server) usesSharedSubtitleProbe(pr *Request) bool {
	if googleTVStreamer(pr) {
		// Profile-less queues need a pick that /decision can validate.
		_, ok := s.playback().(plexPlayHeaderProber)
		return ok
	}
	if plexFireTV(pr) {
		return s.androidTrackPicker(pr)
	}
	return plexMobileOrTVBedrockClient(pr)
}

func plexFireTV(pr *Request) bool {
	return pr != nil && (frontend.IsFireTV(pr.Product, pr.Device) || frontend.IsFireTV("", pr.Model))
}

func preferFireTVSource(caps frontend.ClientCaps) frontend.ClientCaps {
	// A Fire TV 4K Max fetched 20–25 MB remux segments at roughly
	// 49–84 Mbps and repeatedly emptied its buffer. Give Auto enough
	// headroom for bitrate peaks and gaps between segment requests.
	// Apply this only to release selection, where oversized releases
	// remain fallbacks. The delivery decision uses the original caps.
	if strings.EqualFold(caps.Product, "Plex for Amazon FireTV") && caps.MaxBitrateKbps == 0 && !caps.NoVideoTranscode {
		caps.MaxBitrateKbps = 40_000
	}
	return caps
}

// Queue item IDs survive re-centering and ownership changes.
type queueProbeKey struct {
	userID   int64
	clientID string
	itemID   int64
}

// queueProbeWaits keeps the first play-intent deadline for each item and client.
type queueProbeWaits struct {
	mu       sync.Mutex
	items    *lru.Cache[queueProbeKey, time.Time]
	creating map[queueProbeKey]chan struct{}
}

// beginCreation lets a metadata read join a queue that is visible before
// its first render has registered the source selection with playback.
func (w *queueProbeWaits) beginCreation(key queueProbeKey) func() {
	w.mu.Lock()
	if w.creating == nil {
		w.creating = make(map[queueProbeKey]chan struct{})
	}
	done := make(chan struct{})
	w.creating[key] = done
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		delete(w.creating, key)
		close(done)
		w.mu.Unlock()
	}
}

func (w *queueProbeWaits) creationDone(key queueProbeKey) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.creating[key]
}

func (w *queueProbeWaits) deadline(key queueProbeKey, now time.Time, wait time.Duration) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.items == nil {
		w.items = lru.New(lru.Options[queueProbeKey, time.Time]{MaxEntries: 4 * frontend.MaxPlayQueues})
	}
	if deadline, ok := w.items.Get(key); ok {
		return deadline
	}
	deadline := now.Add(wait)
	w.items.Add(key, deadline)
	return deadline
}

type activePrepareObserver interface {
	HasActivePrepare(*frontend.User, frontend.RatingKey, frontend.ClientCaps) bool
}

// plexPlayHeaderProber can wait for a probe already reading the selected
// file. It leaves discovery, validation and source opening in the play flight.
type plexPlayHeaderProber interface {
	ProbePlexPlayHeaders(context.Context, *frontend.User, frontend.RatingKey, frontend.ClientCaps, string, bool) error
}

// probePlayIntent shares one header deadline across the queue item's
// pre-play reads. Each response renders using its own request context.
func (s *Server) probePlayIntent(ctx context.Context, pr *Request, t *frontend.Title, itemID int64, play *playRequest) bool {
	if pr == nil || pr.User == nil || t == nil || !isPlayable(t.Type) || s.isExpKindKey(t.Key) || s.playback() == nil || libraryToolClient(pr) {
		return false
	}
	if isRokuClient(pr.Platform, pr.Product) {
		return true
	}
	exact := s.playTracksKnown(ctx, pr, t)
	sharedTracks := s.usesSharedSubtitleProbe(pr)
	if !exact && !sharedTracks && googleTVStreamer(pr) && (play == nil || pr.ProfileExtra == "") {
		return s.joinActivePrepare(ctx, pr, t)
	}
	caps := s.clientCapsForKey(pr, t.Key)
	var release string
	if play != nil {
		selector := s.resolveVariantSelection(ctx, pr, play)
		if isReleaseChoice(selector) || (play.mediaIndex > 0 && selector == "" && play.requestedPart == 0) {
			return true
		}
		if !frontend.IsAutoVersionSelector(selector) {
			offer, _ := s.issuedVersion(s.playIdentityFor(pr, t.Key), selector)
			release = frontend.ExactVersionRelease(selector, offer)
			if release == "" {
				release = selector
			}
			if offer.Release.ID == release {
				ctx = frontend.WithExactReleaseChoice(ctx, offer.Release)
			}
		}
		caps = play.sourceSelectionCaps()
	}
	if !s.cfg().Transcode.VideoTranscodingOff() {
		caps = preferFireTVSource(caps)
	}
	wait := queuePlayProbeWait
	if _, canShare := s.playback().(plexPlayHeaderProber); sharedTracks && canShare {
		// Plex can freeze the track menu before it asks for a decision.
		// Keep the selected queue and metadata on the same file lookup
		// through validation. An earlier caller deadline still wins.
		wait = frontend.SelectedSourcePreparationTimeout
	} else if !sharedTracks && plexMobileOrTVBedrockClient(pr) {
		wait = playIntentProbeWait
	}
	if !exact && !sharedTracks && (plexFireTV(pr) || googleTVStreamer(pr)) {
		wait = coldTVQueuePlayProbeWait
	}
	deadline := s.queueProbeWaits.deadline(queueProbeKey{pr.User.ID, pr.ClientID, itemID}, time.Now(), wait)
	probeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if probeCtx.Err() != nil {
		return true
	}
	var autoProbe func(context.Context) error
	if !exact || release != "" {
		switch prober := s.playback().(type) {
		case plexPlayHeaderProber:
			autoProbe = func(c context.Context) error {
				if sharedTracks {
					c = frontend.WithQueuePlayProbe(c)
				}
				return prober.ProbePlexPlayHeaders(c, pr.User, t.Key, caps, release, true)
			}
		case frontend.PlayMetadataProber:
			autoProbe = func(c context.Context) error {
				return prober.ProbePlayMetadata(frontend.WithQueuePlayProbe(c), pr.User, t.Key, caps)
			}
		case frontend.MetadataProber:
			autoProbe = func(c context.Context) error {
				return prober.ProbeMetadata(c, pr.User, t.Key, caps)
			}
		default:
			return false
		}
	} else if sharedTracks && s.androidTrackPicker(pr) {
		// Cached tracks can describe a source the decision is replacing.
		// On a queue reread, join the existing preparation without starting
		// one from an otherwise complete row.
		prober, canJoin := s.playback().(plexPlayHeaderProber)
		observer, canObserve := s.playback().(activePrepareObserver)
		if canJoin && canObserve && observer.HasActivePrepare(pr.User, t.Key, caps) {
			autoProbe = func(c context.Context) error {
				return prober.ProbePlexPlayHeaders(frontend.WithQueuePlayProbe(c), pr.User, t.Key, caps, "", false)
			}
		}
	}
	versionTail := playIntentVersionWait
	if s.androidTrackPicker(pr) {
		versionTail = outsideJoinWait
	}
	s.runPlayIntentProbes(probeCtx, pr, t, autoProbe, playIntentProbeWait, versionTail)
	return true
}

func googleTVStreamer(pr *Request) bool {
	if !strings.EqualFold(pr.Product, "Plex for Android (TV)") {
		return false
	}
	for _, name := range []string{pr.Model, pr.Device} {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "kirkwood", "google tv streamer", "google tv streamer (4k)":
			return true
		}
	}
	return false
}

// joinActivePrepare lets a metadata read get the probed streams from this
// client and title's existing foreground flight or tap (#758). It never
// starts a probe or runs version discovery.
func (s *Server) joinActivePrepare(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if pr == nil || pr.User == nil || t == nil || !isPlayable(t.Type) || s.isExpKindKey(t.Key) || s.playback() == nil || libraryToolClient(pr) {
		return false
	}
	obs, ok := s.playback().(activePrepareObserver)
	if !ok {
		return false
	}
	caps := s.clientCapsForKey(pr, t.Key)
	if !obs.HasActivePrepare(pr.User, t.Key, caps) {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, outsideJoinWait)
	defer cancel()
	switch prober := s.playback().(type) {
	case plexPlayHeaderProber:
		_ = prober.ProbePlexPlayHeaders(probeCtx, pr.User, t.Key, caps, "", false)
	default:
		// Only a join-only interface is safe after the observation. The
		// flight can finish before this call and a scheduling probe could
		// then create another preparation.
		return true
	}
	return true
}

// playIntentFirstPlay handles a player's pre-play or startup-time
// /library/metadata/<id> fetch:
//   - for non-Plezy clients, uses the queue item's shared probe deadline for
//     the selected item or its immediate next episode on lean requests;
//   - outside those queue requests, waits briefly for any active Prepare.
//
// Ordinary detail browsing returns false immediately without starting a
// foreground probe.
func (s *Server) playIntentFirstPlay(ctx, reqCtx context.Context, pr *Request, t *frontend.Title, q url.Values) bool {
	if pr == nil || pr.User == nil || t == nil || libraryToolClient(pr) || s.isExpKindKey(t.Key) {
		return false
	}
	if reqCtx == nil {
		reqCtx = ctx
	}
	sharedTracks := s.usesSharedSubtitleProbe(pr)
	if !sharedTracks && s.joinActivePrepare(reqCtx, pr, t) {
		return true
	}
	if plezyClient(pr) || s.queues == nil {
		return sharedTracks && s.joinActivePrepare(reqCtx, pr, t)
	}
	detailPage := metadataOptionOn(q.Get("includeRelated")) || metadataOptionOn(q.Get("includeExtras"))
	maxAge := playIntentActiveQueueWindow
	if detailPage {
		maxAge = playIntentSelectedJoinWindow
	}
	role, previous, itemID := s.queues.ActiveQueueRole(pr.User.ID, pr.ClientID, t.Key, maxAge)
	switch role {
	case 1:
		if sharedTracks {
			if prober, ok := s.playback().(plexPlayHeaderProber); ok {
				// The queue owns source selection, including any explicit version.
				// Join its preparation or the decision within the same window.
				key := queueProbeKey{pr.User.ID, pr.ClientID, itemID}
				done := s.queueProbeWaits.creationDone(key)
				deadline := s.queueProbeWaits.deadline(key, time.Now(), frontend.SelectedSourcePreparationTimeout)
				probeCtx, cancel := context.WithDeadline(reqCtx, deadline)
				defer cancel()
				probeCtx = frontend.WithQueuePlayProbe(probeCtx)
				caps := s.clientCapsForKey(pr, t.Key)
				if err := prober.ProbePlexPlayHeaders(probeCtx, pr.User, t.Key, caps, "", false); err != nil && done != nil {
					select {
					case <-done:
						_ = prober.ProbePlexPlayHeaders(probeCtx, pr.User, t.Key, caps, "", false)
					case <-probeCtx.Done():
					}
				}
				return true
			}
		}
		// Queue creation (or ownership) admits the selected source. Metadata
		// can join it above, or render the currently available facts while
		// the queue request is still reaching the playback manager.
		if _, ok := s.playback().(plexPlayHeaderProber); ok {
			return true
		}
		if s.playTracksKnown(ctx, pr, t) {
			return true
		}
		reqCtx = frontend.WithExplicitPlay(reqCtx)
	case 2:
		if detailPage || t.Key.Kind() != frontend.KindEpisode || previous.Kind() != frontend.KindEpisode {
			return sharedTracks && s.joinActivePrepare(reqCtx, pr, t)
		}
		if _, _, exact := s.mediaInfoWithSource(ctx, pr, t); exact {
			return true
		}
		reqCtx = frontend.WithNextEpisodePreparation(reqCtx, previous)
	default:
		return sharedTracks && s.joinActivePrepare(reqCtx, pr, t)
	}
	return s.probePlayIntent(reqCtx, pr, t, itemID, nil)
}
