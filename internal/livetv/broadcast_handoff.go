package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// SteadyFeed is a channel's Steady output handed to a direct session that
// keeps its own owned timeline: one more producer the direct side splices
// in (with a discontinuity: its codec parameters differ from a copy relay).
type SteadyFeed interface {
	// Playlist is a live media playlist: TARGETDURATION of the segment
	// length, URIs "N.ts" with N the feed's media sequence, PDT per segment.
	Playlist(ctx context.Context) ([]byte, error)
	// Segment is segment N's MPEG-TS bytes.
	Segment(ctx context.Context, seq int64) ([]byte, error)
	// Ready returns once two segments (the client cushion) are published.
	Ready(ctx context.Context) error
	// Close releases the lease, the input grant and the capacity.
	Close()
}

// steadyHandoff starts or joins the channel's Steady output for a direct
// session already playing, adopting that session's input: the same resolved
// URL and headers on a Steady grant, so a transport stream joins the
// session's tap (one provider connection) and the provider reservation counts
// both as one. It never pre-empts a running viewer: it fails with an
// ErrStreamLimit error when capacity or allocation refuses, and with
// core.ErrNotAvailable when the session may not use Steady at all.
func (s *Service) steadyHandoff(ctx context.Context, ss *session) (SteadyFeed, error) {
	return s.steadyHandoffFrom(ctx, ss, sourcePosition{})
}

func (s *Service) steadyHandoffFrom(ctx context.Context, ss *session, position sourcePosition) (SteadyFeed, error) {
	if !s.steadyAllowed(ss) {
		return nil, core.ErrNotAvailable
	}
	runner, ok := s.transcoder().(transcode.ContinuousRunner)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	ss.mu.Lock()
	c, user, caps := ss.info.Channel, ss.user, ss.caps
	src, input, headers := ss.inputSource, ss.inputURL, ss.inputHeaders.Clone()
	ss.mu.Unlock()
	if input == "" {
		return nil, core.ErrNotAvailable
	}
	key := broadcastKey{channelID: c.ID}
	if position.valid {
		// An existing broadcast has its own clock and may be behind the
		// passthrough that is handing off. Start a positioned feed instead.
		key.recoveryID = randomID()
	}
	var admitted *steadyAdmission
	var format transcode.RawFormat
	var full int
	class := ""
	if running := s.broadcasts.running(key); running != nil {
		// Joining a running output needs no capacity.
		format, full = running.format, running.steadyBitrate
	} else {
		link, err := s.linkSessionInput(ss, c, src, input, headers)
		if err != nil {
			return nil, err
		}
		info := s.cachedProbe(link.ss)
		if code, detail := steadyRefusal(info); code != "" {
			link.close(s)
			return nil, fmt.Errorf("%w: %s", core.ErrNotAvailable, detail)
		}
		shape := s.steadyShapeFor(info)
		var code, detail string
		class, code, detail = s.steadyAllocation(c, src, shape.format)
		if code != "" {
			link.close(s)
			return nil, fmt.Errorf("live TV hand-off refused (%s): %s: %w", code, detail, core.ErrStreamLimit)
		}
		link.format = steadyInputFormat(info)
		if position.valid {
			if err := s.prepareSteadyHandoffInput(ctx, link, position); err != nil {
				link.close(s)
				return nil, err
			}
		}
		admitted = &steadyAdmission{shape: shape, link: link, info: info}
		format, full = shape.format, shape.bitrateKbps
	}
	outputHeight, bitrate := steadyRendition(format, full, caps)
	lease, _, err := s.launchBroadcast(ctx, ss, broadcastLaunch{channel: c, user: user, caps: caps, key: key, runner: runner, format: format, outputHeight: outputHeight, bitrate: bitrate, admitted: admitted, logAttrs: []any{"handoff", true, "allocation", class}})
	if err != nil {
		return nil, err
	}
	s.sessionLog(ss).Info("live input handed off to steady", "input", src.ID, "allocation", class)
	return &steadyFeed{s: s, ss: ss, lease: lease}, nil
}

func (s *Service) prepareSteadyHandoffInput(ctx context.Context, link *steadyLink, position sourcePosition) error {
	if _, _, err := s.sniffInput(ctx, link.ss, 7); err != nil {
		return err
	}
	g := s.sessionGrant(link.ss)
	if g == nil {
		return core.ErrNotAvailable
	}
	cm := link.ss.sniffedManifestFor(g.rootURL())
	if cm == nil || !cm.hls {
		return core.ErrNotAvailable
	}
	if err := s.prepareRenewal(ctx, g, cm, relaySourcePositions{video: position}); err != nil {
		return err
	}
	link.format = "hls"
	link.handoffPosition = position
	return nil
}

// linkSessionInput grants a direct session's current input to a new Steady
// link without resolving it again (a plugin input could resolve elsewhere).
func (s *Service) linkSessionInput(ss *session, c Channel, src StreamSource, input string, headers http.Header) (*steadyLink, error) {
	account := providerSourceID(c, src)
	release, err := s.trackBroadcastProvider(account, c.ID, "broadcast-"+c.ID+"-handoff-"+randomID())
	if err != nil {
		return nil, err
	}
	inputCtx, cancel := context.WithCancel(s.serviceContext())
	linked := false
	var link *session
	defer func() {
		if !linked {
			s.revokeInput(link)
			cancel()
			release()
		}
	}()
	ss.mu.Lock()
	ephemeral := ss.ephemeral
	direct := ss.direct
	ss.mu.Unlock()
	var directGen uint64
	cm := ss.cachedMasterFor(input)
	if direct != nil {
		dURL, dRawHdrs, dHdrs, dCM, dGen, _, _ := direct.current()
		if dURL != "" && (dURL == input || ephemeral) {
			input = dURL
			src.URL = dURL
			src.Headers = dRawHdrs
			headers = dHdrs
			cm = dCM
			directGen = dGen
		}
	}
	link = &session{ctx: inputCtx, cancel: cancel, info: SessionInfo{ID: "broadcast-" + c.ID, Channel: c}, ephemeral: ephemeral, direct: direct, sniffedManifest: cm, inputSource: src, inputURL: input, inputHeaders: headers}
	grant := src
	grant.URL = input
	if err := s.grantSteadyInput(link, grant, headers); err != nil {
		return nil, err
	}
	s.retainProbedTap(ss, link)
	sl := newSteadyLink(src, link, release, s.cachedInputFormat(link))
	sl.directGen = directGen
	linked = true
	return sl, nil
}

// cachedProbe is a granted input's cached probe, without probing.
func (s *Service) cachedProbe(ss *session) *core.MediaInfo {
	key := probeCacheKey(ss)
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if entry, ok := s.probeCache[key]; ok {
		info := entry.info
		return &info
	}
	return nil
}

type steadyFeed struct {
	s     *Service
	ss    *session
	lease *broadcastLease
	// media is the direct session's own view of the output, apart from the
	// viewer playlists of ss.
	media broadcastTimeline
}

func (f *steadyFeed) follow() error {
	index, err := f.lease.output()
	if err != nil {
		return err
	}
	f.media.follow(index, 0, nil)
	if end, _, ok := f.media.end(); ok {
		f.media.keepFrom(f.s.deliveryFloor(f.lease, end))
	}
	return nil
}

func (f *steadyFeed) Playlist(ctx context.Context) ([]byte, error) {
	if err := f.follow(); err != nil {
		return nil, err
	}
	end, _, ok := f.media.end()
	if !ok {
		return nil, core.ErrNotAvailable
	}
	from := end.Add(-f.s.latencyPolicy().PlaylistWindow())
	segments := f.media.window(from, end)
	if len(segments) == 0 {
		return nil, core.ErrNotAvailable
	}
	for _, seg := range segments {
		if !f.s.broadcastSegmentAllowed(ctx, f.ss, seg.Segment) {
			return nil, core.ErrUnauthorized
		}
	}
	target := int(math.Ceil(broadcastSegment(f.lease).Seconds()))
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", target, segments[0].Seq)
	fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%.3f,PRECISE=NO\n", f.s.latencyPolicy().TargetLatencySeconds)
	if n := segments[0].span.number; n > 1 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", n-1)
	}
	for i, seg := range segments {
		if i > 0 && seg.span != segments[i-1].span {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.6f,\n%d.ts\n", seg.Start.UTC().Format(time.RFC3339Nano), seg.Duration.Seconds(), seg.Seq)
	}
	return []byte(b.String()), nil
}

func (f *steadyFeed) Segment(ctx context.Context, seq int64) ([]byte, error) {
	// A fetch alone moves the window on. Media already listed outlives an
	// output that just ended.
	if err := f.follow(); err != nil && !f.media.started() {
		return nil, err
	}
	span, seg, ok := f.media.find(seq)
	if !ok {
		return nil, core.ErrNotFound
	}
	if !f.s.broadcastSegmentAllowed(ctx, f.ss, seg) {
		return nil, core.ErrUnauthorized
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	if err != nil {
		return nil, err
	}
	w := &bufferResponse{header: http.Header{}}
	span.index.ServeTS(w, req, seg.Seq)
	if w.status != 0 && w.status != http.StatusOK {
		return nil, core.ErrNotFound
	}
	return w.body.Bytes(), nil
}

func (f *steadyFeed) Ready(ctx context.Context) error {
	index, err := f.lease.output()
	if err != nil {
		return err
	}
	segment := broadcastSegment(f.lease)
	latest, ok := index.Latest()
	if !ok {
		if latest, err = index.Wait(ctx, -1); err != nil {
			return err
		}
	}
	first := index.Since(-1, 1)
	for len(first) > 0 && latest.Start.Add(latest.Duration).Sub(first[0].Start) < 2*segment {
		if latest, err = index.Wait(ctx, latest.Seq); err != nil {
			return err
		}
	}
	if len(first) == 0 {
		return errors.New("live TV hand-off: no segment published")
	}
	return nil
}

func (f *steadyFeed) Close() {
	f.lease.close()
	f.media.close()
}

// bufferResponse collects one served segment.
type bufferResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *bufferResponse) Header() http.Header { return w.header }
func (w *bufferResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *bufferResponse) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(b)
}
