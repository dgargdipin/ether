package transcode

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type velaRead struct {
	end            time.Time
	lead           time.Duration
	track, segment int
	kbps, slow     int
	epoch          uint64
}

// noteVelaReadLocked uses independent, unpaced, full reads of ready media.
// The player owns rendition selection. Prepare the viable next boundary on
// the spare slot, and keep serving the foreground while it gets there.
func (s *Session) noteVelaReadLocked(req pullRequest, end time.Time, t, n int, d segmentDeliveryResult) int {
	if s.velaOpening == nil || s.fixedVelaQuality() || d.accepted < goodputMinBytes || d.duration < goodputMinDur ||
		req.epoch != s.clientPullEpoch || t != s.wantTrack || req.at.IsZero() ||
		s.cur == nil || s.cur.track != t || s.plan == nil {
		return 0
	}
	previous := s.velaLastRead
	if previous.epoch == req.epoch && previous.track == t && !previous.end.IsZero() &&
		(n <= previous.segment || req.at.Before(previous.end)) {
		return 0
	}
	kbps := int(float64(d.accepted) * 8 / d.duration.Seconds() / 1000)
	if !core.ValidClientThroughput(float64(kbps) * 1000) {
		return 0
	}
	s.velaLastRead = velaRead{end: end, lead: -1, track: t, segment: n, kbps: kbps, epoch: req.epoch}
	consecutive := previous.epoch == req.epoch && previous.track == t &&
		n == previous.segment+1 && req.at.Sub(previous.end) <= adjacentTimelineAge &&
		previous.kbps > 0
	// Route history only sees capacity corroborated by another completed
	// read. A warmup fragment or one slow response cannot lower it.
	confirmedKbps := 0
	if consecutive {
		confirmedKbps = max(kbps, previous.kbps)
	}
	reportAge := s.m.now().Sub(s.playbackReportedAt)
	if s.playbackReportedAt.IsZero() || reportAge < 0 || reportAge > adjacentTimelineAge ||
		n+1 >= s.total || d.revision != s.cur.seq {
		return confirmedKbps
	}
	position := s.playbackPosition + s.velaOpening.EpisodeOffset
	if !s.playbackBuffering {
		position += reportAge
	}
	lead := s.segStart(n+1) - position
	s.velaLastRead.lead = lead
	// Project delivery time at the next boundary using the observed media
	// bytes per second and the actual write time of this full fragment.
	projected := time.Duration(float64(d.duration) * float64(s.plan.Dur(n+1)) / float64(s.plan.Dur(n)))
	slow := projected > s.plan.Dur(n+1) && (s.playbackBuffering || lead <= projected+2*time.Second)
	if slow {
		s.velaLastRead.slow = 1
		if consecutive {
			s.velaLastRead.slow += previous.slow
		}
		if s.velaLastRead.slow >= 3 {
			s.prepareVelaBoundaryLocked(t, n+1, kbps, lead, true)
		}
	} else if consecutive && previous.lead >= 0 && lead > previous.lead && lead >= 2*time.Second && !s.playbackBuffering {
		s.prepareVelaBoundaryLocked(t, n+1, min(kbps, previous.kbps), lead, false)
	}
	return confirmedKbps
}

func (s *Session) prepareVelaBoundaryLocked(track, segment, kbps int, lead time.Duration, down bool) {
	if source := s.velaOpening.SourceRouteKbps; source > 0 {
		kbps = min(kbps, source)
	}
	rungs, _ := s.adaptiveRungsLocked()
	current := s.rungPeakKbpsLocked(track)
	target, targetPeak := -1, 0
	for _, r := range rungs {
		peak := (r.Bandwidth + 999) / 1000
		if r.VideoCopy || (down && peak >= current) || (!down && (peak <= current || peak*6 > kbps*5)) {
			continue
		}
		candidate := s.rungTrack(r.ID)
		if candidate >= 0 && (target < 0 || down && peak > targetPeak || !down && betterVelaOpening(s.rungs[candidate], s.rungs[target])) {
			target, targetPeak = candidate, peak
		}
	}
	if target < 0 {
		return
	}
	if s.segmentPublishedLocked(target, segment) && (!hasInitSegment(s.container) || s.initFileLocked(target) != "") {
		return
	}
	if !down {
		speed, _ := s.ladderRungSpeedLocked(target)
		if speed < ladderAdmissionSpeed || lead < 2*time.Second+time.Duration(float64(s.plan.Dur(segment))/speed) {
			return
		}
	}
	now, reason := s.adjacentWarmTimeLocked(true, nil)
	if reason != "" {
		return
	}
	if reason, _ := s.queueRungWarmLocked(target, segment, now, automaticRungWarm); reason == "" {
		s.log.Debug("Vela prepared boundary rendition", "from", s.rungs[track].id,
			"to", s.rungs[target].id, "segment", segment, "down", down, "deliveryKbps", kbps)
	}
}
