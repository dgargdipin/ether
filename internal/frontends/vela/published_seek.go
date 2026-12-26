package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type observationFence struct {
	source, seek, through uint64
}

func (s *playSession) observationFenced(sequence uint64) bool {
	f := s.observationFloor
	return f.source == s.source && f.seek == s.seek && sequence <= f.through
}

func (s *playSession) observationObsolete(sequence uint64) bool {
	return sequence <= s.sequence || s.observationFenced(sequence)
}

type publishedScope struct {
	session, path, url string
	source, seek       uint64
	origin, duration   time.Duration
	audioStream        int
}

type publishedCoverage struct {
	scope  publishedScope
	ranges []frontend.PublishedRange
}

func (s *playSession) publishedScope() publishedScope {
	if s.plan["publishedSeek"] != true || s.plan["purpose"] == "preview" || !s.ended.IsZero() ||
		s.stopping || s.archive != nil || s.channelID != "" || s.plan["live"] != nil {
		return publishedScope{}
	}
	id, _ := s.plan["sessionId"].(string)
	paths, _ := s.plan["paths"].([]object)
	path := selectedPlaybackPath(s.plan, paths)
	url, _ := path["url"].(string)
	name, _ := path["id"].(string)
	origin, ok := path["timelineOriginSeconds"].(float64)
	at, valid := seconds(origin)
	if id == "" || name == "" || url == "" || path["transport"] != "hls" || !ok || !valid {
		return publishedScope{}
	}
	durationSeconds, _ := s.plan["durationSeconds"].(float64)
	duration, _ := seconds(durationSeconds)
	audioStream := -1
	if audio, _ := s.plan["selectedAudioTrackId"].(string); audio != "" {
		track, valid := offeredTrack(s.plan, "audioTracks", audio)
		if !valid {
			return publishedScope{}
		}
		audioStream = track
	}
	return publishedScope{id, name, url, s.source, s.seek, at, duration, audioStream}
}

func (scope publishedScope) request() frontend.PublishedOutputRequest {
	req := frontend.PublishedOutputRequest{SessionID: scope.session, MediaURL: scope.url, Origin: scope.origin, Duration: scope.duration}
	if scope.audioStream >= 0 {
		req.AudioStream = &scope.audioStream
	}
	return req
}

func (s *playSession) snapshotPublishedRanges() []frontend.PublishedRange {
	if s.publishedCoverage.scope == s.publishedScope() && s.publishedCoverage.ranges != nil {
		return s.publishedCoverage.ranges
	}
	return []frontend.PublishedRange{}
}

// refreshPublishedCoverage runs under s.mu so the sampled ranges belong to
// the same plan as the snapshot. A coverage-only change advances the cursor.
func (i *instance) refreshPublishedCoverage(ctx context.Context, access frontend.SessionAccess, s *playSession) {
	port, ok := i.host.Sessions.(frontend.VelaPublishedOutput)
	if !ok || s.commandActive {
		return
	}
	scope := s.publishedScope()
	var ranges []frontend.PublishedRange
	if scope.session != "" {
		ranges = port.PublishedOutput(ctx, access, scope.request())
	}
	previous := s.publishedCoverage
	s.publishedCoverage = publishedCoverage{scope, ranges}
	if slices.Equal(previous.ranges, ranges) && (len(ranges) == 0 || previous.scope == scope) {
		return
	}
	// Keep ended terminal for replaying event clients.
	if !s.ended.IsZero() {
		return
	}
	s.cursor++
	snapshot, _ := json.Marshal(s.snapshot())
	s.appendEvent(object{"type": "snapshot", "cursor": strconv.FormatUint(s.cursor, 10), "revision": s.revision,
		"sessionId": s.plan["sessionId"], "snapshot": json.RawMessage(snapshot)})
}

func (i *instance) seekPublishedOutput(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, s *playSession, position *float64, source, seek *uint64, raw json.RawMessage) {
	// Let a report already in the host finish before authorizing the seek.
	// New reports wait here and then see the observation floor.
	s.observationMu.Lock()
	defer s.observationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var sourceGen, seekGen uint64
	if source != nil {
		sourceGen = *source
	}
	if seek != nil {
		seekGen = *seek
	}
	if stale(w, s, sourceGen, seekGen) {
		return
	}
	if !s.ended.IsZero() {
		problem(w, 409, "conflict", "session_ended")
		return
	}
	var want struct {
		ThroughObservationSequence *uint64 `json:"throughObservationSequence"`
	}
	if err := json.Unmarshal(raw, &want); err != nil || want.ThroughObservationSequence == nil || position == nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	pos, ok := seconds(*position)
	if !ok {
		problem(w, 400, "request", "invalid_position")
		return
	}
	scope := s.publishedScope()
	port, ok := i.host.Sessions.(frontend.VelaPublishedOutput)
	accepted := false
	if ok && scope.session != "" {
		req := scope.request()
		req.Target = &pos
		req.Accept = func() {
			floor := *want.ThroughObservationSequence
			if old := s.observationFloor; old.source == s.source && old.seek == s.seek {
				floor = max(floor, old.through)
			}
			s.observationFloor = observationFence{s.source, s.seek, floor}
			s.position = pos
			s.revision++
			s.plan["revision"] = s.revision
			s.plan["positionSeconds"] = pos.Seconds()
			accepted = true
		}
		port.PublishedOutput(r.Context(), i.access(r, v), req)
	}
	if !accepted {
		problemMessage(w, 409, "conflict", "seek_range_unavailable", "Start a new request.")
		return
	}
	s.publishPlanState("plan")
	send(w, 200, s.plan)
}
