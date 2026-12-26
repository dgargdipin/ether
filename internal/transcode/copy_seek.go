package transcode

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A video copy restart must begin on the keyframe before its seek point:
// that is where the run's first segment (and a progressive stream's first
// picture) decodes from. Containers with a keyframe index (Matroska cues,
// MP4 sample tables) seek there by themselves. MPEG transport and program
// streams carry none: their timestamp seek lands on whichever packet holds
// the seek time, usually inside a GOP, and stream copy then discards
// pictures up to the next keyframe. Mid-title that starts the picture up to
// a GOP late; inside a title's last GOP there is no next keyframe and the
// copy has no video at all.
//
// Without an Ether keyframe index, copyKeyframeBefore reads the packet
// headers of a short window before the seek point and returns the last
// keyframe in it, so the run's input seeks there instead. Audio keeps its
// own cut at the seek point (buildArgs).
var copyKeyframeWindows = []time.Duration{6 * time.Second, 20 * time.Second}

const copyKeyframeProbeTimeout = 3 * time.Second

func isMP4Container(container string) bool {
	switch NormalizeContainer(strings.ToLower(strings.TrimSpace(container))) {
	case "mp4", "mov", "m4v":
		return true
	}
	return false
}

// The scoped source serves the complete file with byte ranges. Declare that
// explicitly so MOV can jump over mdat to a trailing moov and back to the
// first sample. Leave seekability detection alone for external HTTP servers.
func appendMP4SeekArgs(args []string, s runSpec) []string {
	if !s.LiveInput && !s.RelayCopyStream && isNetworkURL(s.Input) &&
		len(s.InputScopeHeaders) != 0 && isMP4Container(s.Info.Container) {
		return append(args, "-seekable", "1")
	}
	return args
}

func isSelfIndexedCopyContainer(container string) bool {
	switch NormalizeContainer(strings.ToLower(strings.TrimSpace(container))) {
	case "mp4", "mov", "m4v", "mkv", "matroska":
		return true
	}
	return false
}

// canBoundCopyOriginProbe reports whether reduced ffprobe probesize and
// analyzeduration cannot alter format.start_time. Only a non-fragmented MP4
// with a full moov qualifies (libavformat reads every track's start_time from
// moov headers without scanning media packets). Fragmented MP4, Matroska, and
// transport streams must keep default probe limits so late streams and moof
// start_time discovery remain exact.
func canBoundCopyOriginProbe(info core.MediaInfo) bool {
	if !isMP4Container(info.Container) {
		return false
	}
	// KeyframeIndexMP4STSS is tagged only for non-fragmented MP4 moov/stss
	// tables (no mvex). Native MP4 probing also rejects mvex and requires a
	// full moov before setting Has64bitOffsets and OptimizedForStreaming.
	return info.KeyframesSource == core.KeyframeIndexMP4STSS ||
		(info.Has64bitOffsets != nil && info.OptimizedForStreaming != nil)
}

// indexedCopyOrigin resolves the copy presentation origin and opening GOP
// boundary directly from a complete non-fragmented MP4 stss keyframe index,
// rebasing by format.start_time to match ffmpeg -start_at_zero. When the index
// provenance or format start offset cannot be proved exact, it returns false so
// callers fall back to continuousCopyOrigin.
func indexedCopyOrigin(info core.MediaInfo, at time.Duration) (copyOpening, bool) {
	if !isMP4Container(info.Container) || info.KeyframesSource != core.KeyframeIndexMP4STSS ||
		len(info.Keyframes) == 0 || info.FormatStartTime == nil {
		return copyOpening{}, false
	}
	startOffset := *info.FormatStartTime
	// Match copyKeyframes, which rebases every packet PTS by format.start_time.
	// Allow 1ms tolerance for ffprobe's 6-decimal formatting vs float64 ticks.
	first := info.Keyframes[0].Time - startOffset
	if first < -time.Millisecond || first > 100*time.Millisecond {
		return copyOpening{}, false
	}
	var origin time.Duration
	found := false
	for _, k := range info.Keyframes {
		t := k.Time - startOffset
		if t < -time.Millisecond {
			continue
		}
		if t < 0 {
			t = 0
		}
		if (at == 0 && (!found || t < origin)) || (t <= at && (!found || t > origin)) {
			origin, found = t, true
		}
	}
	if !found || at-origin > 20*time.Second {
		return copyOpening{}, false
	}
	var next time.Duration
	for _, k := range info.Keyframes {
		t := k.Time - startOffset
		if t < -time.Millisecond {
			continue
		}
		if t < 0 {
			t = 0
		}
		if t > origin && (next == 0 || t < next) {
			next = t
		}
	}
	if next == 0 && info.Duration > origin && info.Duration-origin <= 20*time.Second {
		next = info.Duration
	}
	if next <= origin || next-origin > 20*time.Second {
		return copyOpening{}, false
	}
	return copyOpening{origin: origin, next: next}, true
}

// needsCopyKeyframe reports whether s is a video copy restart whose input
// cannot seek to a keyframe by itself.
func needsCopyKeyframe(s runSpec) bool {
	if s.Start <= 0 || s.HasSeekFrom || s.CopyOrigin || !s.Decision.VideoCopy || s.LiveInput || s.LoopInput || s.RTXTimeline || len(s.Info.Keyframes) > 0 || s.Info.Video() == nil || !s.titleClock() {
		return false
	}
	if _, _, ok := pceSeekInput(s); ok {
		return false
	}
	switch s.Info.Container {
	case "mpegts", "mpeg":
		return true
	}
	return false
}

func (m *Manager) copyKeyframeBeforeFor(ctx context.Context, ffprobe string, s runSpec) (time.Duration, bool) {
	if !needsCopyKeyframe(s) || ffprobe == "" {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, copyKeyframeProbeTimeout)
	defer cancel()
	v := s.Info.Video()
	for _, window := range copyKeyframeWindows {
		from := max(0, s.Start-window)
		args := []string{"-hide_banner", "-v", "error"}
		args = append(args, inputSafetyArgs(s.Input, false)...)
		args = append(args, httpInputArgs(s.Input, false)...)
		args = appendMP4SeekArgs(args, s)
		args = appendInputHeaders(args, s.commandHeaders())
		// A leading + is relative to the input's start time: the clock
		// -start_at_zero gives the run.
		args = append(args, "-select_streams", strconv.Itoa(v.Index),
			"-read_intervals", "+"+secs(from)+"%+"+secs(s.Start-from+time.Millisecond),
			"-show_entries", "packet=pts_time,dts_time,flags:format=start_time", "-of", "csv", "-i", s.Input)
		var out cappedProbeBuffer
		if m.runner.Run(ctx, Command{Path: ffprobe, Args: args, Stdout: &out}) != nil {
			return 0, false
		}
		if at, ok := lastKeyframeAtOrBefore(out.buf.Bytes(), s.Start); ok {
			return at, true
		}
		if from == 0 {
			break
		}
	}
	return 0, false
}

// lastKeyframeAtOrBefore reads ffprobe's CSV packet listing (absolute
// times: "packet,<pts>[,<dts>],<flags>" lines and one "format,<start>") into
// the title-time input seek for the last keyframe at or before at. An MPEG
// timestamp seek lands on the last packet whose DTS is at or before the
// target, and a keyframe followed by reordered pictures decodes before it is
// presented: seeking just below its presentation time lands after it, and
// the copy then starts a GOP late. Seek just below its decode time instead.
func lastKeyframeAtOrBefore(listing []byte, at time.Duration) (time.Duration, bool) {
	best, found := copyKeyframePresentation(listing, at)
	if !found {
		return 0, false
	}
	return copyKeyframeSeek(best, copyKeyframeDecodeLead(listing, best)), true
}

// copyKeyframeSeek is the input seek that lands before the keyframe packet
// presented at pts and decoded lead earlier.
func copyKeyframeSeek(pts, lead time.Duration) time.Duration {
	return max(0, (pts-lead).Truncate(time.Millisecond)-time.Millisecond)
}

type copyKey struct{ pts, dts time.Duration }

func copyKeyframes(listing []byte) []copyKey {
	type raw struct{ pts, dts float64 }
	var keys []raw
	origin, haveOrigin := 0.0, false
	for line := range strings.Lines(string(listing)) {
		f := strings.Split(strings.TrimSpace(line), ",")
		switch {
		case len(f) >= 3 && f[0] == "packet" && copyProbeKey(f):
			if pts, err := strconv.ParseFloat(f[1], 64); err == nil {
				dts := pts
				if len(f) >= 4 {
					if d, err := strconv.ParseFloat(f[2], 64); err == nil && d <= pts && pts-d <= 1 {
						dts = d
					}
				}
				keys = append(keys, raw{pts, dts})
			}
		case len(f) >= 2 && f[0] == "format":
			if start, err := strconv.ParseFloat(f[1], 64); err == nil {
				origin, haveOrigin = start, true
			}
		}
	}
	if !haveOrigin {
		return nil
	}
	out := make([]copyKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, copyKey{time.Duration((k.pts - origin) * float64(time.Second)), time.Duration((k.dts - origin) * float64(time.Second))})
	}
	return out
}

func copyKeyframeTimes(listing []byte) []time.Duration {
	keys := copyKeyframes(listing)
	if keys == nil {
		return nil
	}
	times := make([]time.Duration, len(keys))
	for i, k := range keys {
		times[i] = k.pts
	}
	return times
}

// copyKeyframeDecodeLead is how long before its presentation the keyframe
// presented at pts is decoded, from a listing that carries dts_time.
func copyKeyframeDecodeLead(listing []byte, pts time.Duration) time.Duration {
	for _, k := range copyKeyframes(listing) {
		if k.pts == pts {
			return k.pts - k.dts
		}
	}
	return 0
}

func copyKeyframePresentation(listing []byte, at time.Duration) (time.Duration, bool) {
	best, found := time.Duration(0), false
	for _, t := range copyKeyframeTimes(listing) {
		if t >= 0 && ((at == 0 && (!found || t < best)) || (t <= at && (!found || t > best))) {
			best, found = t, true
		}
	}
	return best, found
}

// stopContext is a context canceled when stop closes (never, for nil).
func stopContext(stop <-chan struct{}) (context.Context, context.CancelFunc) {
	return cancelOnStop(context.Background(), stop)
}

func cancelOnStop(parent context.Context, stop <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if stop == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// continuousCopyOrigin measures presentation time, not decode time or the
// requested seek. Bounded packet headers are enough; no frame decoding or
// whole-title index is needed. A failed proof must not publish a false origin.
func (m *Manager) continuousCopyOrigin(ctx context.Context, s runSpec, life *encoderLifetime) (copyOpening, error) {
	return m.continuousCopyOriginFor(ctx, m.currentHardware().ffprobe, s, life)
}

func (m *Manager) continuousCopyOriginFor(ctx context.Context, ffprobe string, s runSpec, life *encoderLifetime) (copyOpening, error) {
	ctx, cancel := context.WithTimeout(ctx, copyKeyframeProbeTimeout)
	defer cancel()
	var sample copyOpening
	haveMeasured := false
	entries := "packet=pts_time,dts_time,flags:format=start_time"
	selfIndexed := isSelfIndexedCopyContainer(s.Info.Container)
	boundProbe := canBoundCopyOriginProbe(s.Info)
	for i, window := range copyKeyframeWindows {
		from := max(0, s.Start-window)
		span := s.Start - from + window
		if selfIndexed {
			if i == 0 {
				// Self-indexed containers (MP4/MOV/MKV) seek backward to the
				// keyframe at or before the interval start. Seeking directly
				// to s.Start avoids downloading prior GOPs and prevents a
				// backward snap from ending the interval before the next keyframe.
				from = s.Start
				span = window + 500*time.Millisecond
			} else if haveMeasured {
				// Origin is already known; extend forward from it rather than
				// re-reading a wide prefix before the seek target. Round past
				// millisecond truncation so ffprobe does not snap back to the
				// previous GOP and omit the next keyframe.
				if sample.origin > 0 {
					from = copyOriginSeek(sample.origin)
				} else {
					from = 0
				}
				span = window
			}
		}
		args := []string{"-hide_banner", "-v", "error"}
		if boundProbe {
			args = append(args, "-probesize", "524288", "-analyzeduration", "500000")
		}
		args = append(args, inputSafetyArgs(s.Input, false)...)
		args = append(args, httpInputArgs(s.Input, false)...)
		args = appendMP4SeekArgs(args, s)
		args = appendInputHeaders(args, s.commandHeaders())
		// A demuxer may seek earlier than from; allow one extra window so a
		// later keyframe before the target is not accidentally omitted.
		args = append(args, "-select_streams", strconv.Itoa(s.Info.Video().Index),
			"-read_intervals", "+"+secs(from)+"%+"+secs(span),
			"-show_entries", entries, "-of", "csv", "-i", s.Input)
		var out cappedProbeBuffer
		if err := m.runEncoderPreflight(ctx, life, Command{Path: ffprobe, Args: args, Stdout: &out}); err != nil {
			if haveMeasured {
				return sample, nil
			}
			return copyOpening{}, errors.New("transcode: cannot prove copy presentation origin")
		}
		if origin, ok := copyKeyframePresentation(out.buf.Bytes(), s.Start); ok {
			next := time.Duration(0)
			for _, k := range copyKeyframeTimes(out.buf.Bytes()) {
				if k > origin && (next == 0 || k < next) {
					next = k
				}
			}
			if s.AdaptiveHLS {
				sample = inspectCopyOpening(out.buf.Bytes())
			}
			sample.origin, sample.next, haveMeasured = origin, next, true
			sample.originLead = copyKeyframeDecodeLead(out.buf.Bytes(), origin)
			if next > 0 {
				return sample, nil
			}
		}
	}
	if haveMeasured {
		if s.Info.Duration > sample.origin && s.Info.Duration-sample.origin <= 20*time.Second {
			sample.next = s.Info.Duration
		}
		return sample, nil
	}
	return copyOpening{}, errors.New("transcode: no keyframe in bounded copy seek window")
}

type copyOpening struct {
	origin, next time.Duration
	closed       bool
	decodeLead   time.Duration
	// originLead is how long before its presentation the origin keyframe
	// is decoded; an unindexed input seeks below that decode time.
	originLead time.Duration
}

func copyProbeKey(fields []string) bool {
	return len(fields) >= 3 && (strings.HasPrefix(fields[2], "K") ||
		(len(fields) >= 4 && strings.HasPrefix(fields[3], "K")))
}

// inspectCopyOpening checks sampled decode order for leading pictures and
// measures the reorder delay at a random access point.
func inspectCopyOpening(listing []byte) copyOpening {
	var key, lead float64
	keys := 0
	for line := range strings.Lines(string(listing)) {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 3 || f[0] != "packet" {
			continue
		}
		pts, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			return copyOpening{}
		}
		if copyProbeKey(f) {
			key = pts
			keys++
			if len(f) >= 4 {
				if dts, err := strconv.ParseFloat(f[2], 64); err == nil && pts-dts <= 1 {
					lead = max(lead, pts-dts)
				}
			}
		} else if keys > 0 && pts < key {
			return copyOpening{}
		}
	}
	return copyOpening{closed: keys >= 2, decodeLead: time.Duration(lead * float64(time.Second))}
}

// Millisecond command precision must not round the keyframe seek backwards
// into the previous GOP. Keep the plan itself at the measured exact PTS.
func copyOriginSeek(at time.Duration) time.Duration {
	return ((at+time.Millisecond-1)/time.Millisecond)*time.Millisecond + time.Millisecond
}
