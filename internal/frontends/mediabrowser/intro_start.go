package mediabrowser

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

type introPlayer struct {
	viewer int64
	device string
}

type introStart struct {
	mu         sync.Mutex
	plan       frontend.PlanRequest
	stream     frontend.StreamRequest
	originalID string
	grant      string
	resource   string
	sessionID  string
	path       string
	expires    time.Time
	stopped    bool
	playing    bool
	requested  time.Time
	handoff    bool
}

type introStarts struct {
	mu        sync.Mutex
	bySession *lru.Cache[string, *introStart]
	byPlayer  *lru.Cache[introPlayer, *introStart]
}

// Keep the exact negotiated request long enough for players that retain the
// URL from PlaybackInfo through the trailers. Reopening requires that URL's
// original media grant (or an authenticated, matching feature alias).
const introStartTTL = 30 * time.Minute

func (i *instance) rememberIntroStart(plan frontend.PlanRequest, stream frontend.StreamRequest, id, path string, requested time.Time) {
	if plan.Viewer == nil {
		return
	}
	now := time.Now()
	if !i.introsPlaying.Feature(plan.Viewer.ID, plan.Device.ID, plan.Item, now) {
		return
	}
	scope, ok := strings.CutPrefix(path, "/sessions/media/")
	session, rest, _ := strings.Cut(scope, "/")
	grant, resource, _ := strings.Cut(rest, "/")
	if !ok || session != id || grant == "" {
		return
	}
	viewer := *plan.Viewer
	plan.Viewer = &viewer
	entry := &introStart{plan: plan, stream: stream, originalID: id, grant: grant, resource: resource, sessionID: id, path: path, expires: now.Add(introStartTTL), requested: requested}
	x := &i.introStarts
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.bySession == nil {
		x.bySession = lru.New(lru.Options[string, *introStart]{MaxEntries: 1024})
		x.byPlayer = lru.New(lru.Options[introPlayer, *introStart]{MaxEntries: 1024})
	}
	x.bySession.Add(id, entry)
	x.byPlayer.Add(introPlayer{viewer.ID, plan.Device.ID}, entry)
}

func (x *introStarts) lookup(id string, player introPlayer) *introStart {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.bySession == nil {
		return nil
	}
	if id == "" {
		entry, _ := x.byPlayer.Get(player)
		return entry
	}
	entry, _ := x.bySession.Get(id)
	if entry != nil {
		current, _ := x.byPlayer.Peek(introPlayer{entry.plan.Viewer.ID, entry.plan.Device.ID})
		if current == entry {
			return entry
		}
	}
	return nil
}

func (i *instance) introProgress(r *http.Request, viewer *frontend.Viewer, clip frontend.RatingKey) {
	dev := device(r)
	sequence, ok := i.introsPlaying.Report(viewer.ID, dev.ID, clip, time.Now())
	if !ok {
		return
	}
	control, ok := i.host.Sessions.(frontend.PrerollSessionControl)
	if !ok {
		return
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: i.protocol}
	control.KeepPrerollAlive(access, sequence.Feature, sequence.Source, false)
	if entry := i.introStarts.lookup("", introPlayer{viewer.ID, dev.ID}); entry != nil && entry.plan.Item == sequence.Feature {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if !entry.stopped && !entry.playing && time.Now().Before(entry.expires) {
			entry.expires = time.Now().Add(introStartTTL)
			control.KeepPrerollAlive(access, sequence.Feature, entry.sessionID, true)
		}
	}
}

func (i *instance) introFeatureTimeline(r *http.Request, viewer *frontend.Viewer, body *timelineRequest, stopped, started bool) {
	player := introPlayer{viewer.ID, device(r).ID}
	entry := i.introStarts.lookup(body.PlaySessionId, player)
	if entry == nil || entry.plan.Viewer.ID != player.viewer || entry.plan.Device.ID != player.device {
		return
	}
	if item, ok := timelineItem(*body); (ok && item != entry.plan.Item) || (!ok && body.PlaySessionId == "") {
		return
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.stopped || !time.Now().Before(entry.expires) {
		return
	}
	if body.PlaySessionId != "" {
		body.PlaySessionId = entry.sessionID
	}
	ticks, err := timelineTicks(body.PositionTicks)
	progressing := err == nil && ticks > 0
	if !stopped && !body.IsPaused && (started || progressing) {
		i.noteIntroHandoff(entry, time.Now())
	}
	if stopped {
		entry.stopped = true
		i.introsPlaying.Forget(player.viewer, player.device, entry.plan.Item)
	} else if progressing {
		access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}
		if control, ok := i.host.Sessions.(frontend.PrerollSessionControl); ok &&
			control.PrerollSessionReady(access, entry.plan.Item, entry.sessionID) {
			entry.playing = true
			entry.expires = time.Now().Add(introStartTTL)
			i.introsPlaying.Forget(player.viewer, player.device, entry.plan.Item)
		}
	}
}

func (i *instance) introMediaPath(r *http.Request, item, id, grant, resource string) string {
	entry := i.introStarts.lookup(id, introPlayer{})
	if entry == nil || entry.originalID != id || subtle.ConstantTimeCompare([]byte(entry.grant), []byte(grant)) != 1 || (item != "" && !sameItemID(item, entry.plan.Item)) {
		return ""
	}
	// Only the initial stream and playlist URLs may trigger a new start.
	// Segments from an old encoder must keep their original generation.
	switch {
	case resource == "master.m3u8" || resource == "index.m3u8" || resource == "base/index.m3u8":
		if entry.stream.Format != frontend.StreamHLS {
			return ""
		}
	case strings.HasPrefix(resource, "subtitles/"):
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if entry.sessionID != entry.originalID && !entry.stopped && time.Now().Before(entry.expires) {
			if base, _, ok := strings.Cut(strings.TrimPrefix(entry.path, "/sessions/media/"+entry.sessionID+"/"), "/"); ok {
				return "/sessions/media/" + entry.sessionID + "/" + base + "/" + resource
			}
		}
		return ""
	default:
		if resource != entry.resource {
			return ""
		}
	}
	return i.resumeIntroStart(r, entry, resource, false)
}

func (i *instance) resumeIntroStart(r *http.Request, entry *introStart, resource string, allowCurrent bool) string {
	requested := time.Now()
	control, ok := i.host.Sessions.(frontend.PrerollSessionControl)
	if !ok {
		return ""
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.stopped || !time.Now().Before(entry.expires) {
		return ""
	}
	request := entry.plan
	access := frontend.SessionAccess{Viewer: request.Viewer, Device: request.Device, Protocol: i.protocol}
	if !entry.playing && !control.PrerollSessionReady(access, request.Item, entry.sessionID) {
		if r.Method != http.MethodGet {
			return ""
		}
		// A new admission repeats the viewer, item and version checks. Session
		// policy and stream capacity are evaluated again at the new start.
		request.Intent.RetrySessionID = ""
		ctx := frontend.WithPlaybackRequestTime(frontend.WithPlaybackDelivery(r.Context()), requested)
		plan, err := i.host.Sessions.Plan(ctx, request)
		if err != nil || plan.Estimated {
			return ""
		}
		session, err := i.host.Sessions.Open(r.Context(), frontend.OpenRequest{
			Viewer: request.Viewer, Device: request.Device, Protocol: i.protocol, PlanID: plan.ID,
		})
		if err != nil {
			return ""
		}
		i.noteFeatureRequest(access, request.Item, session.ID, time.Time{}, requested)
		stream := entry.stream
		stream.StartedDecision = &plan.Decision
		path, err := i.host.Sessions.StartStream(r.Context(), access, session.ID, stream)
		if err != nil {
			_ = i.host.Sessions.Stop(r.Context(), access, session.ID)
			return ""
		}
		entry.sessionID, entry.path = session.ID, path
		entry.handoff = true
	}
	if r.Method == http.MethodGet {
		i.noteIntroHandoff(entry, requested)
	}
	if !allowCurrent && entry.sessionID == entry.originalID {
		return ""
	}
	if resource == "index.m3u8" || resource == "base/index.m3u8" {
		if base, ok := strings.CutSuffix(entry.path, "/master.m3u8"); ok {
			return base + "/" + resource
		}
	}
	return entry.path
}

// noteIntroHandoff runs with the intro entry locked. The first feature
// request or playback start ends the time spent in the trailers.
func (i *instance) noteIntroHandoff(entry *introStart, at time.Time) {
	if entry.handoff {
		return
	}
	sequence, ok := i.introsPlaying.FeatureSequence(entry.plan.Viewer.ID, entry.plan.Device.ID, entry.plan.Item, at)
	if !ok || sequence.LastClipAt.Before(entry.requested) || !at.After(sequence.LastClipAt) {
		return
	}
	access := frontend.SessionAccess{Viewer: entry.plan.Viewer, Device: entry.plan.Device, Protocol: i.protocol}
	i.noteFeatureRequest(access, entry.plan.Item, entry.sessionID, sequence.FirstClipAt, at)
	entry.handoff = true
}

func (i *instance) noteFeatureRequest(access frontend.SessionAccess, item frontend.RatingKey, id string, clipAt, at time.Time) {
	if timing, ok := i.host.Sessions.(frontend.PrerollPlaybackTiming); ok {
		timing.NotePrerollHandoff(access, item, id, clipAt, at)
	}
}

func (i *instance) noteRenegotiatedFeature(access frontend.SessionAccess, item frontend.RatingKey, id string, at time.Time) {
	entry := i.introStarts.lookup("", introPlayer{access.Viewer.ID, access.Device.ID})
	if entry == nil || entry.plan.Item != item {
		return
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.playing || entry.stopped || !at.Before(entry.expires) {
		return
	}
	sequence, ok := i.introsPlaying.FeatureSequence(access.Viewer.ID, access.Device.ID, item, at)
	if ok && !sequence.LastClipAt.Before(entry.requested) && at.After(sequence.LastClipAt) {
		i.noteFeatureRequest(access, item, id, time.Time{}, at)
	}
}

func (i *instance) introExtraKey(body timelineRequest, credential string) frontend.RatingKey {
	for _, value := range []string{body.MediaSourceId, body.ItemId} {
		if key, err := ids.ParseRatingKeyGUID(value); err == nil && key.Kind() == frontend.KindExtra {
			return key
		}
	}
	if grant, ok := i.extraGrants.lookup(body.MediaSourceId); ok && grant.credential == credential {
		return grant.key
	}
	return 0
}

func (x *introStarts) supersede(viewer int64, device, sessionID string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	key := introPlayer{viewer, device}
	if x.byPlayer != nil {
		if entry, ok := x.byPlayer.Peek(key); ok && entry.originalID != sessionID {
			x.byPlayer.Remove(key)
		}
	}
}
