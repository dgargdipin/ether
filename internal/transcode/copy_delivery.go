package transcode

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type copyDeliveryWindow struct {
	lastSegment int
	lastAt      time.Time
	media       time.Duration
	write       time.Duration
	bytes       int64
	count       int
	pressure    core.HLSCopyDelivery
}

// CopyDeliveryPressure exposes fresh copy pressure for clients whose existing
// playback protocol can explicitly reopen on a different presentation.
func (s *Session) CopyDeliveryPressure() (core.HLSCopyDelivery, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.isDASH() || s.liveInput || s.pausedAt.Load() != 0 || s.stoppedAt.Load() != 0 || s.qualityPinned || len(s.rungs) == 0 ||
		s.wantTrack != 0 || !s.rungs[0].decision.VideoCopy {
		return core.HLSCopyDelivery{}, false
	}
	p := s.copyDelivery.pressure
	if s.goodput.now().Sub(p.At) > 30*time.Second {
		p = core.HLSCopyDelivery{}
	}
	return p, true
}

// Observe actual completed media, excluding init, range probes, retries and
// seek jumps. Request cadence alone can describe an idle or full player buffer,
// so use it as a recovery signal only when it falls behind the media clock.
func (s *Session) noteCopyDeliveryLocked(track, n int, bytes int64, write time.Duration, seek bool) core.HLSCopyDelivery {
	if s.isDASH() || s.liveInput || s.pausedAt.Load() != 0 || s.stoppedAt.Load() != 0 || len(s.rungs) == 0 || !s.rungs[0].decision.VideoCopy ||
		track != s.wantTrack || track < 0 || track >= len(s.rungs) || s.qualityPinned {
		return core.HLSCopyDelivery{}
	}
	now := s.goodput.now()
	w := &s.copyDelivery
	if (seek && track == 0) || now.Sub(w.lastAt) > 30*time.Second {
		*w = copyDeliveryWindow{}
	}
	if track != 0 {
		p := w.pressure
		*w = copyDeliveryWindow{}
		if !p.At.IsZero() && s.rungs[track].decision.EncodesVideo(s.info) {
			p.Switched, p.Segment = true, n
			return p
		}
		return core.HLSCopyDelivery{}
	}
	if w.count > 0 && n <= w.lastSegment {
		return core.HLSCopyDelivery{}
	}
	media := s.segStart(n+1) - s.segStart(n)
	if media <= 0 {
		return core.HLSCopyDelivery{}
	}
	if w.count == 0 || n != w.lastSegment+1 {
		*w = copyDeliveryWindow{lastSegment: n, lastAt: now, count: 1}
		return core.HLSCopyDelivery{}
	}
	w.lastSegment, w.lastAt = n, now
	w.count++
	w.bytes += bytes
	w.media += media
	w.write += write
	if w.count < 4 {
		return core.HLSCopyDelivery{}
	}
	p := core.HLSCopyDelivery{At: now, Segment: n, MediaKbps: int(float64(w.bytes) * 8 / w.media.Seconds() / 1000)}
	if w.write >= 300*time.Millisecond {
		p.GoodputKbps = int(float64(w.bytes) * 8 / w.write.Seconds() / 1000)
	}
	if pull := s.clientPull; !pull[0].request.at.IsZero() && pull[len(pull)-1].segment == n && pull[len(pull)-1].track == track {
		var pullBytes int64
		var pullMedia time.Duration
		for _, sample := range pull {
			pullBytes += sample.bytes
			pullMedia += sample.media
		}
		if elapsed := now.Sub(pull[0].request.at); elapsed > pullMedia*5/4 {
			p.PullKbps = int(float64(pullBytes) * 8 / elapsed.Seconds() / 1000)
		}
	}
	if (p.GoodputKbps > 0 && p.GoodputKbps < p.MediaKbps) || p.PullKbps > 0 {
		w.pressure = p
	} else {
		w.pressure = core.HLSCopyDelivery{}
	}
	w.count, w.bytes, w.media, w.write = 1, 0, 0, 0
	return w.pressure
}
