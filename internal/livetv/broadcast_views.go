package livetv

import (
	"context"
	"errors"
	"fmt"
	"html"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

var errBroadcastFirstMediaPending = fmt.Errorf("broadcast still waiting for first media: %w", core.ErrNotAvailable)

// awaitBroadcastCushion waits for playable media before returning a tune URL.
// Handovers can gather a larger buffer while the previous rendition plays.
func awaitBroadcastCushion(ctx context.Context, lease *broadcastLease, firstPlayable bool, minSegments int) error {
	index, err := lease.renditionOutput(false)
	if err != nil {
		return err
	}
	segment := broadcastSegment(lease)
	targets := 0
	if !firstPlayable || core.LiveHandover(ctx) {
		targets = 3
		if lease.broadcast.pictureNow().quickStart {
			targets = 2
		}
	}
	firstLimit := max(12*time.Second, segment*4)
	cushionLimit := max(3*time.Second, segment*time.Duration(targets)+2*time.Second)
	if deadline, ok := ctx.Deadline(); ok {
		avail := time.Until(deadline) - 500*time.Millisecond
		firstLimit = min(firstLimit, avail)
		cushionLimit = min(cushionLimit, avail)
	}
	latest, ok := index.Latest()
	if !ok {
		if firstLimit <= 0 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return core.ErrNotAvailable
		}
		firstWait, cancel := context.WithTimeout(ctx, firstLimit)
		latest, err = index.Wait(firstWait, -1)
		waitErr := firstWait.Err()
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(waitErr, context.DeadlineExceeded) {
				return errBroadcastFirstMediaPending
			}
			return core.ErrNotAvailable
		}
	}
	if targets > 0 && cushionLimit > 0 {
		wait, cancel := context.WithTimeout(ctx, cushionLimit)
		first := index.Since(-1, 1)
		for len(first) > 0 && latest.Start.Add(latest.Duration).Sub(first[0].Start) < segment*time.Duration(targets) {
			next, err := index.Wait(wait, latest.Seq)
			if err != nil {
				break
			}
			latest = next
		}
		cancel()
	}
	// The browser must see a complete startup window in the first response.
	for minSegments > 1 && len(index.Since(-1, minSegments)) < minSegments {
		latest, err = index.Wait(ctx, latest.Seq)
		if err != nil {
			return err
		}
	}
	originWait, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	lease.mu.Lock()
	id := lease.rendition
	lease.mu.Unlock()
	lease.broadcast.awaitRenditionOrigin(originWait, id)
	cancel()
	_, err = lease.renditionOutput(false)
	return err
}

// broadcastSegment is the target duration of the output a lease reads.
func broadcastSegment(l *broadcastLease) time.Duration {
	if l == nil || l.broadcast == nil || l.broadcast.segment <= 0 {
		return segmentDuration
	}
	return l.broadcast.segment
}

func (s *Service) broadcastSegments(ctx context.Context, ss *session) (transcode.SegmentIndex, error) {
	ss.mu.Lock()
	lease := ss.broadcast
	ss.mu.Unlock()
	if lease == nil {
		return nil, core.ErrNotAvailable
	}
	index, err := lease.output()
	if err == nil {
		return index, nil
	}
	// A retained session URL can outlive its output (for example after a
	// lineup invalidation). Run rejoin under the session's lifetime so a
	// short playlist request timeout or abort never cancels a cold start.
	waitBudget := broadcastSegment(lease) / 2
	done := s.ensureBroadcastRejoin(ss, lease)
	if done == nil {
		ss.mu.Lock()
		closed := ss.closed
		lease = ss.broadcast
		ss.mu.Unlock()
		if closed {
			return nil, core.ErrNotFound
		}
		if lease == nil {
			return nil, core.ErrNotAvailable
		}
		return lease.output()
	}
	waitCtx, cancel := context.WithTimeout(ctx, waitBudget)
	defer cancel()
	select {
	case <-done:
		ss.mu.Lock()
		closed := ss.closed
		lease = ss.broadcast
		rejoinErr := ss.rejoinErr
		ss.mu.Unlock()
		if closed {
			return nil, core.ErrNotFound
		}
		if lease != nil {
			if index, err := lease.output(); err == nil {
				return index, nil
			}
		}
		if rejoinErr != nil {
			return nil, rejoinErr
		}
		return nil, core.ErrNotAvailable
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, core.ErrNotAvailable
	}
}

func (s *Service) ensureBroadcastRejoin(ss *session, stale *broadcastLease) <-chan struct{} {
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return nil
	}
	if ss.broadcast != nil && ss.broadcast != stale {
		current := ss.broadcast
		ss.mu.Unlock()
		if _, err := current.output(); err == nil {
			return nil
		}
		ss.mu.Lock()
		if ss.closed {
			ss.mu.Unlock()
			return nil
		}
	}
	if ss.rejoinDone != nil {
		done := ss.rejoinDone
		ss.mu.Unlock()
		return done
	}
	done := make(chan struct{})
	ss.rejoinDone = done
	ss.rejoinErr = nil
	base := ss.ctx
	if base == nil {
		base = s.serviceContext()
	}
	if base == nil {
		base = context.Background()
	}
	ss.mu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			ss.mu.Lock()
			if ss.rejoinDone == done {
				ss.rejoinDone = nil
			}
			ss.mu.Unlock()
		}()
		ss.prepareMu.Lock()
		defer ss.prepareMu.Unlock()
		ss.mu.Lock()
		if ss.closed {
			ss.rejoinErr = core.ErrNotFound
			ss.mu.Unlock()
			return
		}
		lease := ss.broadcast
		ss.mu.Unlock()
		if lease == nil {
			ss.mu.Lock()
			ss.rejoinErr = core.ErrNotAvailable
			ss.mu.Unlock()
			return
		}
		if _, err := lease.output(); err == nil {
			return
		}
		lease.close()
		rejoinCtx, cancel := context.WithTimeout(base, 15*time.Second)
		defer cancel()
		err := s.startBroadcast(rejoinCtx, ss)
		ss.mu.Lock()
		ss.rejoinErr = err
		ss.mu.Unlock()
		if err == nil {
			s.sessionLog(ss).Info("live retained session rejoined broadcast")
		}
	}()
	return done
}

// broadcastWindow lists the viewer's timeline for HLS and can wait for DASH,
// whose manifest describes actual media rather than an empty live window.
func (s *Service) broadcastWindow(ctx context.Context, ss *session, r *http.Request, lease *broadcastLease, hls bool) (transcode.SegmentIndex, []deliverySegment, error) {
	ctx, unbind := ss.bindContext(ctx)
	defer unbind()
	if !hls {
		ss.mu.Lock()
		lease = ss.broadcast
		ss.mu.Unlock()
	}
	var offset time.Duration
	rawOffset := r.URL.Query().Get("offset")
	if rawOffset != "" {
		seconds, err := strconv.ParseFloat(rawOffset, 64)
		if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 || seconds > max(broadcastDVR, s.broadcastTimeshift(lease)).Seconds() {
			return nil, nil, fmt.Errorf("invalid DVR offset")
		}
		offset = time.Duration(seconds * float64(time.Second))
	}
	var index transcode.SegmentIndex
	var err error
	if hls {
		index, err = lease.output()
		if err != nil {
			// What the viewer already has stays listed while the channel restarts.
			s.ensureBroadcastRejoin(ss, lease)
			index = nil
			if ss.delivery.started() {
				// So does the last piece the old encoder finished as it ended.
				lease.mu.Lock()
				ended := lease.attached
				lease.mu.Unlock()
				if ended != nil {
					s.followOutput(ss, ended.encoder.Segments())
				}
			}
		}
	} else {
		index, err = s.broadcastSegments(ctx, ss)
		if err != nil {
			return nil, nil, err
		}
		ss.mu.Lock()
		lease = ss.broadcast
		ss.mu.Unlock()
	}
	ss.mu.Lock()
	openingUntil, caps := ss.broadcastOpeningUntil, ss.caps
	ss.mu.Unlock()
	minSegments := 1
	if !openingUntil.IsZero() && browserRelayStartup(caps) {
		minSegments = browserOpeningSegments
	}
	if index != nil && !ss.delivery.started() {
		latest, ok := index.Latest()
		if !ok || (minSegments > 1 && len(index.Since(-1, minSegments)) < minSegments) {
			if hls {
				return index, nil, nil
			}
			deadline := time.Now().Add(broadcastSegment(lease) / 2)
			if openingUntil.After(deadline) {
				deadline = openingUntil
			}
			wait, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			after := int64(-1)
			if ok {
				after = latest.Seq
			}
			for {
				latest, err = index.Wait(wait, after)
				if err != nil || minSegments == 1 || len(index.Since(-1, minSegments)) >= minSegments {
					break
				}
				after = latest.Seq
			}
			if err != nil {
				// No playlist exists yet, including when a cold encoder exits before
				// publishing. Tell clients to retry rather than report a bad gateway.
				return nil, nil, core.ErrNotAvailable
			}
		}
	}
	fresh := !ss.delivery.started()
	s.followOutput(ss, index)
	if fresh && lease != nil && lease.broadcast.shared() && ss.delivery.started() {
		lease.mu.Lock()
		limit, first := lease.limit, lease.from
		lease.mu.Unlock()
		s.sessionLog(ss).Info("live viewer starts", "limit_kbps", limit, "first_segment", first)
	}
	end, _, ok := ss.delivery.end()
	if !ok {
		if hls {
			return index, nil, nil
		}
		return nil, nil, core.ErrNotAvailable
	}
	from, floor := s.deliveryStart(lease, end), s.deliveryFloor(lease, end)
	if rawOffset != "" {
		end = end.Add(-offset)
		if from = end.Add(-s.latencyPolicy().PlaylistWindow()); from.Before(floor) {
			from = floor
		}
	}
	segments, err := s.deliveryWindow(ctx, ss, from, end)
	if err != nil {
		return nil, nil, err
	}
	if len(segments) == 0 && !hls {
		return nil, nil, core.ErrNotAvailable
	}
	if openingUntil.IsZero() || index == nil {
		return index, segments, nil
	}
	media, checksPlayable := index.(interface {
		Playable([]transcode.Segment, bool, bool) bool
	})
	var current []transcode.Segment
	for _, segment := range segments {
		if segment.span.index == index {
			source := segment.Segment
			source.Seq -= segment.span.shift
			current = append(current, source)
		}
	}
	if len(segments) < minSegments || checksPlayable && !media.Playable(current, broadcastUsesFMP4(caps), false) {
		if hls {
			return index, nil, nil
		}
		return nil, nil, core.ErrNotAvailable
	}
	ss.mu.Lock()
	if ss.broadcast == lease && r.Method == http.MethodGet {
		ss.broadcastOpeningUntil = time.Time{}
	}
	ss.mu.Unlock()
	return index, segments, nil
}

// broadcastPlaylistWindow checks an output a viewer is about to join.
func (s *Service) broadcastPlaylistWindow(ctx context.Context, ss *session, index transcode.SegmentIndex, from, end time.Time) ([]transcode.Segment, error) {
	ss.mu.Lock()
	user := ss.user
	ss.mu.Unlock()
	ctx, err := s.broadcastPolicyContext(ctx, ss, &user)
	if err != nil {
		return nil, err
	}
	segments := index.Window(from, end)
	for _, seg := range segments {
		if !s.broadcastSegmentAllowed(ctx, ss, seg) {
			return nil, core.ErrUnauthorized
		}
	}
	return segments, nil
}

// broadcastUsesFMP4 reports whether a client requests fMP4 HLS segments and
// does not declare MPEG-TS support. Continuous broadcast encoders produce both
// TS and fMP4 from the same encode, so both viewers share one encoder.
func broadcastUsesFMP4(caps core.ClientCaps) bool {
	if len(caps.HLSContainers) == 0 {
		return false
	}
	wantsFMP4 := false
	for _, c := range caps.HLSContainers {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "ts", "mpegts":
			return false
		case "fmp4", "mp4", "m4s", "m4a":
			wantsFMP4 = true
		}
	}
	return wantsFMP4
}

func (s *Service) serveBroadcastPlaylist(w http.ResponseWriter, r *http.Request, ss *session) {
	ss.mu.Lock()
	lease, caps := ss.broadcast, ss.caps
	ss.mu.Unlock()
	if lease == nil {
		writeStreamError(w, core.ErrNotFound)
		return
	}
	index, segments, err := s.broadcastWindow(r.Context(), ss, r, lease, true)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	vela := caps.Protocol == "vela"
	if vela {
		window, err := ss.deliveryLiveWindow(r.Context(), lease, segments)
		if err == nil {
			writeLiveAnchor(w, window)
		}
	}
	// The same target applies to the empty opening, the short opening
	// cuts, and the full segments from the continuous encoder.
	target := max(1, int(math.Ceil(broadcastSegment(lease).Seconds())))
	var sequence int64
	if len(segments) > 0 {
		sequence = segments[0].Seq
	} else if _, next, ok := ss.delivery.end(); ok {
		sequence = next
	} else {
		lease.mu.Lock()
		if lease.attached != nil {
			sequence = lease.attached.startSeq
		}
		lease.mu.Unlock()
		if index != nil {
			if first := index.Since(-1, 1); len(first) > 0 {
				sequence = first[0].Seq
			}
		}
	}
	fmp4 := broadcastUsesFMP4(caps)
	version := 3
	ext := "ts"
	if fmp4 {
		version = 7
		ext = "m4s"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", version, target, sequence)
	var held time.Duration
	for _, seg := range segments {
		held += seg.Duration
	}
	offset := min(s.latencyPolicy().TargetLatencySeconds, held.Seconds())
	if offset > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%.3f,PRECISE=NO\n", offset)
	}
	if len(segments) > 0 && segments[0].span.number > 1 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", segments[0].span.number-1)
	}
	var span *deliverySpan
	for _, seg := range segments {
		if seg.span != span {
			if span != nil {
				b.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			span = seg.span
			if fmp4 {
				initURI := "resource/" + span.initName()
				if !strings.Contains(r.URL.Path, "/livetv/sessions/") {
					initURI = fmt.Sprintf("/livetv/sessions/%s/0/resource/%s", ss.info.ID, span.initName())
				}
				fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", withAuth(initURI, ss.streamGrant))
			}
		}
		uri := fmt.Sprintf("relay/%d.%s", seg.Seq, ext)
		if !strings.Contains(r.URL.Path, "/livetv/sessions/") {
			uri = fmt.Sprintf("/livetv/sessions/%s/0/relay/%d.%s", ss.info.ID, seg.Seq, ext)
		}
		uri = withAuth(uri, ss.streamGrant)
		precision := 6
		if vela {
			precision = 9
		}
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.*f,\n%s\n", seg.Start.UTC().Format(time.RFC3339Nano), precision, seg.Duration.Seconds(), uri)
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	s.writeManifest(w, r, ss, b.String())
}
func (s *Service) serveBroadcastInit(w http.ResponseWriter, r *http.Request, ss *session, name string) {
	number, ok := deliveryInitNumber(name)
	if !ok {
		number = 1
	}
	span, err := s.deliveredSpan(r.Context(), ss, number)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	span.serveInit(w, r)
}
func (s *Service) serveBroadcastFMP4(w http.ResponseWriter, r *http.Request, ss *session, number int64) {
	s.serveDelivered(w, r, ss, number, func(w http.ResponseWriter, span *deliverySpan, seq int64) { span.index.ServeFMP4(w, r, seq) })
}
func (s *Service) serveBroadcastTS(w http.ResponseWriter, r *http.Request, ss *session, number int64) {
	s.serveDelivered(w, r, ss, number, func(w http.ResponseWriter, span *deliverySpan, seq int64) { span.index.ServeTS(w, r, seq) })
}
func (s *Service) serveDelivered(w http.ResponseWriter, r *http.Request, ss *session, number int64, serve func(http.ResponseWriter, *deliverySpan, int64)) {
	span, seq, err := s.deliveredSegment(r.Context(), ss, number)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	s.touchMedia(ss)
	observed := s.observeRequestedMedia(w, r, ss)
	defer observed.done()
	serve(observed, span, seq)
}

// serveBroadcastDASH writes one Period for each encoder run in the window. A
// run keeps its own media clock, which the Period's offset maps to the session.
func (s *Service) serveBroadcastDASH(w http.ResponseWriter, r *http.Request, ss *session) error {
	_, segments, err := s.broadcastWindow(r.Context(), ss, r, nil, false)
	if err != nil {
		return err
	}
	ss.mu.Lock()
	lease := ss.broadcast
	ss.mu.Unlock()
	if lease == nil {
		return core.ErrNotAvailable
	}
	origin, err := ss.delivery.origin(func() (time.Time, error) { return lease.timelineOrigin(r.Context()) })
	if err != nil {
		return err
	}
	listed := make([]transcode.Segment, len(segments))
	for i, segment := range segments {
		listed[i] = segment.Segment
	}
	minBufSec, windowSec, delaySec := s.broadcastDASHWindow(ss, lease, listed...)
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" profiles="urn:mpeg:dash:profile:isoff-live:2011" availabilityStartTime="%s" publishTime="%s" minimumUpdatePeriod="PT2S" minBufferTime="PT%dS" timeShiftBufferDepth="PT%dS" suggestedPresentationDelay="PT%dS">`, origin.UTC().Format(time.RFC3339Nano), s.o.Now().UTC().Format(time.RFC3339Nano), minBufSec, windowSec, delaySec)
	for len(segments) > 0 {
		n := 1
		for n < len(segments) && segments[n].span == segments[0].span {
			n++
		}
		if err := writeBroadcastPeriod(&b, ss, origin, segments[:n]); err != nil {
			return err
		}
		segments = segments[n:]
	}
	b.WriteString(`</MPD>`)
	w.Header().Set("Content-Type", "application/dash+xml")
	w.Header().Set("Cache-Control", "no-store")
	s.writeManifest(w, r, ss, b.String())
	return nil
}

func writeBroadcastPeriod(b *strings.Builder, ss *session, origin time.Time, segments []deliverySegment) error {
	span := segments[0].span
	tracks, separate, err := span.tracks()
	if err != nil {
		return err
	}
	zero, start, offset, initQuery := origin, "PT0S", "", ""
	if span.number > 1 {
		if at, ok := span.mediaZero(); ok {
			zero = at
		}
		start = "PT" + strconv.FormatFloat(span.start.Sub(origin).Seconds(), 'f', 9, 64) + "S"
		offset = fmt.Sprintf(` presentationTimeOffset="%d"`, span.start.Sub(zero).Nanoseconds())
		initQuery = "?run=" + strconv.Itoa(span.number)
	}
	fmt.Fprintf(b, `<Period id="%d" start="%s">`, span.number-1, start)
	template := func(rep int) {
		init := withAuth(fmt.Sprintf("/livetv/sessions/%s/0/dash/%d/header%s", ss.info.ID, rep, initQuery), ss.streamGrant)
		media := withAuth(fmt.Sprintf("/livetv/sessions/%s/0/dash/%d/$Number$.m4s", ss.info.ID, rep), ss.streamGrant)
		fmt.Fprintf(b, `<SegmentTemplate timescale="1000000000"%s startNumber="%d" initialization="%s" media="%s"><SegmentTimeline>`, offset, segments[0].Seq, html.EscapeString(init), html.EscapeString(media))
		for _, seg := range segments {
			fmt.Fprintf(b, `<S t="%d" d="%d"/>`, seg.Start.Sub(zero).Nanoseconds(), seg.Duration.Nanoseconds())
		}
		b.WriteString(`</SegmentTimeline></SegmentTemplate></Representation></AdaptationSet>`)
	}
	if !separate {
		codecs, width, height, bandwidth := span.format()
		fmt.Fprintf(b, `<AdaptationSet mimeType="video/mp4" segmentAlignment="true"><Representation id="0" codecs="%s" width="%d" height="%d" bandwidth="%d">`, html.EscapeString(codecs), width, height, bandwidth)
		template(0)
	}
	// Separate AdaptationSets give browser capability checks real audio parameters.
	// Older clients otherwise guess a 1 Hz sample rate for multiplexed video/audio.
	for rep, t := range tracks {
		fmt.Fprintf(b, `<AdaptationSet contentType="%s" mimeType="%s/mp4" segmentAlignment="true"><Representation id="%d" codecs="%s" bandwidth="%d"`, t.Kind, t.Kind, rep, html.EscapeString(t.Codec), t.Bandwidth)
		if t.Kind == "audio" {
			fmt.Fprintf(b, ` audioSamplingRate="%d">`, t.SampleRate)
			fmt.Fprintf(b, `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="%d"/>`, t.Channels)
		} else {
			fmt.Fprintf(b, ` width="%d" height="%d">`, t.Width, t.Height)
		}
		template(rep)
	}
	b.WriteString(`</Period>`)
	return nil
}

func (s *Service) serveBroadcastDASHPart(w http.ResponseWriter, r *http.Request, ss *session, rep int, number int64, init bool) {
	if init {
		run := 1
		if raw := r.URL.Query().Get("run"); raw != "" {
			var err error
			if run, err = strconv.Atoi(raw); err != nil {
				writeStreamError(w, core.ErrNotFound)
				return
			}
		}
		span, err := s.deliveredSpan(r.Context(), ss, run)
		if err != nil {
			writeStreamError(w, err)
			return
		}
		if media, ok := span.index.(transcode.GenerationIndex); ok {
			media.ServeGenerationTrackInit(w, r, span.generation, rep)
		} else if media, ok := span.index.(transcode.DASHSegmentIndex); ok {
			media.ServeDASHTrack(w, r, rep, 0, true)
		} else if rep == 0 {
			span.index.ServeInit(w, r)
		} else {
			writeStreamError(w, core.ErrNotFound)
		}
		return
	}
	s.serveDelivered(w, r, ss, number, func(w http.ResponseWriter, span *deliverySpan, seq int64) {
		if media, ok := span.index.(transcode.DASHSegmentIndex); ok {
			media.ServeDASHTrack(w, r, rep, seq, false)
		} else if rep == 0 {
			span.index.ServeFMP4(w, r, seq)
		} else {
			writeStreamError(w, core.ErrNotFound)
		}
	})
}

// broadcastDASHWindow returns MPD timing attributes (minBufferTime,
// timeShiftBufferDepth, suggestedPresentationDelay) in seconds matching the
// session's actual segment length and live playlist window.
func (s *Service) broadcastDASHWindow(ss *session, lease *broadcastLease, segments ...transcode.Segment) (minBufSec, windowSec, delaySec int) {
	policy := s.latencyPolicy()
	minBufSec = max(2, int(math.Ceil(broadcastSegment(lease).Seconds())))
	delaySec = max(minBufSec, int(math.Ceil(policy.TargetLatency().Seconds())))
	if ss.info.Channel.Kind == "virtual" {
		windowSec = 1800
	} else {
		windowSec = max(minBufSec*3, int(math.Ceil(policy.PlaylistWindow().Seconds())))
	}
	if s.broadcastTimeshift(lease) > 0 && len(segments) != 0 {
		// A rewind window publishes every segment it keeps.
		last := segments[len(segments)-1]
		windowSec = max(windowSec, int(math.Ceil(last.Start.Add(last.Duration).Sub(segments[0].Start).Seconds())))
	}
	return minBufSec, windowSec, delaySec
}
