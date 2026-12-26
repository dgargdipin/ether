package livetv

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// One cursor per input rendition keeps demuxed audio and video on their own
// provider clocks across credential renewal or a producer handoff.
type relaySourcePositions struct {
	video sourcePosition
	audio []sourcePosition
}

var errRenewalChangedInputFormat = errors.New("renewed input is no longer HLS")

func (h *hlsInput) rememberRenewalWindow(l *hlsList, body []byte, m *hlsMedia) {
	if h.g.refreshable && h.g.ownedRelay.Load() && l.renewalEnd.body == nil {
		l.renewalWindow, _ = parseMediaPlaylist(body, m.base)
		l.renewalListed = hlsAlignedSnap{body: body, base: m.base}
	}
}

// deliveredForRenewal records complete responses only. A failed request or
// speculative prefetch cannot advance the splice point.
func (h *hlsInput) deliveredForRenewal(raw string, digest [sha256.Size]byte, length, offset int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.lists {
		if l.renewalEnd.body != nil {
			continue
		}
		for _, seg := range l.renewalWindow.segments {
			if seg.uri == raw && seg.rangeLen == length && seg.rangeOff == offset &&
				(!l.renewalPosition.valid || seg.msn >= l.renewalPosition.segment.msn) {
				l.renewalPosition = sourcePosition{segment: seg, valid: true, hasMSN: l.renewalWindow.hasSequence, digest: digest}
				l.renewalRead = l.renewalListed
			}
		}
	}
}

// Keep in-flight reads on the old side of the boundary, including reads
// served from the prefetch cache.
func (h *hlsInput) trackRenewalRead(raw string) (func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, segment := h.segs[raw]; !segment {
		return nil, true
	}
	if h.renewalClosing {
		return nil, false
	}
	if h.renewalReaders == 0 {
		h.renewalIdle = make(chan struct{})
	}
	h.renewalReaders++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.renewalReaders--
		if h.renewalReaders == 0 {
			close(h.renewalIdle)
			h.renewalIdle = nil
		}
	}, true
}

// Keep a separate lifetime for each known playlist's upstream reloads.
// Sealing a rendition stops those requests while its muxer drains locally.
func (h *hlsInput) renewalReloadContext(raw string) context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.lists[raw]
	if l == nil || !l.renewalPosition.valid {
		return nil
	}
	if l.renewalReload == nil {
		l.renewalReload, l.stopReload = context.WithCancel(h.g.ctx)
		if l.renewalEnd.body != nil {
			l.stopReload()
		}
	}
	return l.renewalReload
}

// sealRenewal ends the old input at the last segment its muxer has read.
// The muxer can flush its open cut from those bytes while the timeline keeps
// publishing its queued media. Never let it fetch another live window after
// the replacement's splice point has been set.
func (h *hlsInput) sealRenewal(ctx context.Context) bool {
	h.mu.Lock()
	h.renewalClosing = true
	idle := h.renewalIdle
	h.mu.Unlock()
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			h.mu.Lock()
			h.renewalClosing = false
			h.mu.Unlock()
			return false
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sealed := false
	for _, l := range h.lists {
		if !l.renewalPosition.valid || l.renewalRead.body == nil {
			continue
		}
		// Health polls can move the live window past a slow reader. Seal
		// the playlist that actually contained the last delivered segment.
		m := parseHLSMedia(l.renewalRead.body, l.renewalRead.base)
		last := l.renewalPosition.segment.msn
		// Leave one prior segment in the window. A reader already beyond
		// the last segment sees ENDLIST and flushes its remaining packets.
		floor := max(m.seq, last-1)
		if last < floor {
			continue
		}
		body := m.windowLimit(floor, int(last-floor+1))
		if body == nil {
			body = l.renewalRead.body
		}
		body = append(append([]byte(nil), body...), "\n#EXT-X-ENDLIST\n"...)
		l.renewalEnd = hlsAlignedSnap{body: shiftMediaSequence(body, l.seqShift), base: m.base}
		if l.stopReload != nil {
			l.stopReload()
		}
		sealed = true
	}
	h.renewalClosing = sealed
	return sealed
}

func (h *hlsInput) renewalPositions() relaySourcePositions {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out relaySourcePositions
	if h.demux.videoURL != "" {
		if l := h.lists[h.demux.videoURL]; l != nil {
			out.video = l.renewalPosition
		}
		for _, raw := range h.demux.audioURLs {
			var pos sourcePosition
			if l := h.lists[raw]; l != nil {
				pos = l.renewalPosition
			}
			out.audio = append(out.audio, pos)
		}
		return out
	}
	for _, l := range h.lists {
		if l.renewalPosition.valid {
			return relaySourcePositions{video: l.renewalPosition}
		}
	}
	return out
}

func (p *relayProducer) drainForRenewal(ctx context.Context, h *hlsInput) relaySourcePositions {
	if h.sealRenewal(ctx) {
		p.ingestRenewalTail(ctx)
	}
	return h.renewalPositions()
}

func (p *relayProducer) ingestRenewalTail(ctx context.Context) {
	// ffmpeg can be sleeping until the next input playlist reload. Let it
	// observe ENDLIST and publish the final fragment before retiring it.
	wait := min(max(p.tl.targetDuration()+time.Second, 3*time.Second), 10*time.Second)
	drain, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for drain.Err() == nil {
		if _, err := p.ingest.step(drain); errors.Is(err, errOriginEnded) || !sleepCtx(drain, 100*time.Millisecond) {
			return
		}
	}
}

func (p *relayProducer) overlapRenewal(ctx context.Context, ss *session, src StreamSource, headers http.Header, old *hlsInput) error {
	s := p.s
	ss.mu.Lock()
	next := &session{ctx: ss.ctx, info: ss.info, user: ss.user, caps: ss.caps, ephemeral: ss.ephemeral, direct: ss.direct,
		copyFirst: ss.copyFirst, inputURL: src.URL, inputSource: src, inputHeaders: headers.Clone()}
	ss.mu.Unlock()
	if err := s.grantInputForContext(ctx, next, src, headers, true, s.latencyPolicy().TargetLatency()); err != nil {
		return err
	}
	defer s.revokeInput(next)
	// This is the same tune. Its renewal should not wait out the gap for
	// unrelated channel opens while the existing credential expires.
	s.markInputPaced(next)
	if _, _, err := s.sniffInput(ctx, next, 7); err != nil {
		return err
	}
	g := s.sessionGrant(next)
	if g == nil {
		return core.ErrNotAvailable
	}
	cm := next.sniffedManifestFor(g.rootURL())
	if cm == nil || !cm.hls {
		return errRenewalChangedInputFormat
	}
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	p.mu.Lock()
	info, dec, cut, closed := p.info, p.dec, p.cut, p.closed
	p.mu.Unlock()
	if closed || !old.sealRenewal(ctx) {
		return core.ErrNotAvailable
	}
	p.renewalPositions = old.renewalPositions()
	positions := p.renewalPositions
	type replacement struct {
		id     string
		hls    core.HLSSession
		cancel context.CancelFunc
		err    error
	}
	ready := make(chan replacement, 1)
	go func() {
		if err := s.prepareRenewal(ctx, g, cm, positions); err != nil {
			ready <- replacement{err: err}
			return
		}
		id, hls, cancel, err := p.launchFrom(ctx, next, info, dec, cut, false)
		ready <- replacement{id, hls, cancel, err}
	}()
	p.ingestRenewalTail(ctx)
	result := <-ready
	if errors.Is(result.err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil && p.retireForReplacement() {
		result.id, result.hls, result.cancel, result.err = p.launchFrom(ctx, next, info, dec, cut, false)
	}
	if result.err != nil {
		return result.err
	}
	if err := p.adopt(result.id, result.hls, result.cancel, info, dec, cut, false); err != nil {
		return err
	}
	ss.mu.Lock()
	if err := ss.live(context.Background()); err != nil {
		ss.mu.Unlock()
		return err
	}
	previous := s.transferInput(next, ss)
	ss.inputURL, ss.inputSource, ss.inputHeaders = src.URL, src, headers.Clone()
	ss.sniffedManifest = cm
	ss.info.ActiveSourceID = src.ID
	ss.mu.Unlock()
	s.inputRelay.releaseGrant(previous)
	if g := s.sessionGrant(ss); g != nil {
		p.provider.set(g.provider)
	}
	p.renewalPositions = relaySourcePositions{}
	return nil
}

// prepareRenewal sets all reader floors before FFmpeg sees the new grant.
// Waiting for a segment after the splice avoids exposing a replay window or
// making FFmpeg open an empty playlist during a token-only refresh.
func (s *Service) prepareRenewal(ctx context.Context, g *inputGrant, sniffed *cachedManifest, positions relaySourcePositions) error {
	if g == nil {
		return errOriginStalled
	}
	root := g.rootURL()
	cm := g.peekManifest(root)
	if cm == nil {
		cm = sniffed
	}
	if cm == nil || !cm.hls {
		return nil // continuous or non-HLS input
	}
	type rendition struct {
		raw  string
		last sourcePosition
	}
	renditions := []rendition{{root, positions.video}}
	if cm.isMaster {
		master := parseMasterPlaylist(cm.body, cm.base)
		v, ok := pickVariant(master, g.variantCaps)
		if !ok {
			return errMasterSource
		}
		renditions[0].raw = v.uri
		for i, raw := range master.audioGroupURIs(v.audio, v.uri) {
			var last sourcePosition
			if i < len(positions.audio) {
				last = positions.audio[i]
			}
			renditions = append(renditions, rendition{raw, last})
		}
	}

	h := g.hlsState()
	for _, r := range renditions {
		var seed *cachedManifest
		if !cm.isMaster {
			seed = cm
		}
		floor, err := s.waitRenewalFloor(ctx, g, r.raw, seed, r.last)
		if err != nil {
			return err
		}
		h.mu.Lock()
		l := h.ensureListLocked(r.raw)
		l.floor, l.resumed = floor, true
		h.mu.Unlock()
	}
	g.renewalBacklog.Store(true)
	return nil
}

func (s *Service) waitRenewalFloor(ctx context.Context, g *inputGrant, raw string, seed *cachedManifest, last sourcePosition) (int64, error) {
	origin, headers, public := g.requestScope()
	o := &providerOrigin{s: s, policy: g.policy, source: origin, headers: headers, public: public}
	var floor int64
	floorKnown := false
	for ctx.Err() == nil {
		var body []byte
		var base *url.URL
		if seed != nil {
			body, base = seed.body, seed.base
			seed = nil
		} else {
			r := s.fetchRelayPlaylist(ctx, g, raw)
			if r.err != nil {
				return 0, r.err
			}
			if !r.hls {
				return 0, providerResponseError(r.status)
			}
			body, base = r.body, r.base
		}
		m, ok := parseMediaPlaylist(body, base)
		if !ok {
			return 0, errMasterSource
		}
		if len(m.segments) > 0 {
			if !floorKnown {
				probe, cancel := context.WithTimeout(ctx, 2*time.Second)
				match := matchRenewal(probe, last, m, func(ctx context.Context, seg playlistSegment) [sha256.Size]byte {
					data, err := o.get(ctx, seg.uri, seg.rangeLen, seg.rangeOff)
					if err != nil {
						return [sha256.Size]byte{}
					}
					return sha256.Sum256(data)
				})
				cancel()
				floor = m.segments[0].msn + int64(match.from)
				// If this endpoint is still serving an older timestamped
				// window, keep comparing dates until it reaches the splice.
				tail := m.segments[len(m.segments)-1]
				floorKnown = !match.matched || last.segment.pdt.IsZero() || tail.pdt.IsZero() ||
					!tail.pdt.Add(tail.dur).Before(last.segment.pdt.Add(last.segment.dur-renewalClockSlop))
			}
			if floorKnown && m.segments[len(m.segments)-1].msn >= floor {
				if raw == g.rootURL() {
					g.mu.Lock()
					g.manifest = newCachedManifest(raw, body, base, true)
					g.mu.Unlock()
				}
				return floor, nil
			}
		}
		if m.ended {
			return 0, errOriginEnded
		}
		if !sleepCtx(ctx, 300*time.Millisecond) {
			break
		}
	}
	return 0, firstErr(ctx.Err(), errors.New("renewed live playlist did not advance"))
}
