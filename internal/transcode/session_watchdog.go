package transcode

import (
	"fmt"
	"time"
)

// runWatchdog observes actual encoder advancement, not periodic progress
// reports with the same values. A paused encoder is deliberately excluded.
// Its state belongs only to the watch goroutine.
type runWatchdog struct {
	at       time.Time
	frame    int64
	out      time.Duration
	segments int

	startupCheckedAt time.Time
	startupInputWait time.Duration
}

func (w *runWatchdog) check(s *Session, r *run) {
	s.mu.Lock()
	var stop Process
	defer func() {
		s.mu.Unlock()
		if stop != nil {
			stop.Stop()
		}
	}()
	// Reserve half the request budget for a replacement encoder. Progress frames
	// alone do not satisfy DASH startup: a driver may advance forever without
	// publishing a playable fragment. This applies only to the active,
	// unpaused hardware run. The session excludes each timed-out device.
	budget := min(s.m.opts.manifestWait, s.m.opts.segmentTimeout) / 2
	timeout := s.m.opts.stallTimeout
	now := time.Now()
	age := now.Sub(r.started)
	r.progressMu.Lock()
	progress := r.progress
	r.progressMu.Unlock()
	// The subtitle track is staged before launch. Keep the startup grace
	// for a text-burn encoder still consuming its input before frame 0.
	readTimeout := timeout
	if readTimeout <= 0 {
		readTimeout = budget // DASH startup still runs with stall detection disabled.
	}
	burnPreload := r.textBurn && readTimeout > 0 && progress.Frame == 0 && r.produced == 0 &&
		age < burnPreloadGrace && r.burnInput.flowing(now, r.started, readTimeout)
	decodeFlowing := r.decodeCorruption != nil && timeout > 0 && r.decodeInput.flowing(now, timeout)
	startup := s.isDASH() && !s.liveInput && !s.closed && s.cur == r && !r.finished && !r.stopped &&
		!r.stalled && !r.paused && r.hw && !s.forceCPU && !s.inputFailed && r.produced == 0 && budget > 0
	deviceFailed := false
	if startup {
		if w.startupCheckedAt.IsZero() {
			w.startupCheckedAt = r.started
		}
		var inputWaiting bool
		if r.inputWait != nil {
			inputWaiting = r.inputWait.EncoderInputWaitingForData()
		} else {
			inputWaiting = s.stalledInputLocked(r.startSeg)
		}
		if inputWaiting {
			// A response with no source bytes ready cannot feed FFmpeg.
			// Leave its encoder running and exclude the wait from its budget.
			w.startupInputWait += now.Sub(w.startupCheckedAt)
			deviceFailed = age >= budget && r.stderr != nil && r.hardwareInit.failed(r.stderr.String())
			if !deviceFailed {
				w.startupCheckedAt = now
				w.at = now
				return
			}
		}
	}
	w.startupCheckedAt = now
	if startup && (deviceFailed || !burnPreload && age-w.startupInputWait >= budget) {
		select {
		case <-r.proc.Done():
			return
		default:
		}
		err := fmt.Errorf("transcode: hardware DASH startup exceeded %s", budget)
		coolDownWatchdogDevice(r)
		if progress.Frame == 0 && decodeFlowing && s.fallbackDecodeLocked(r, stalledDecodeFallback, err.Error()) {
			stop = r.proc
			return
		}
		r.hardwareFailure = err.Error()
		r.stalled = true
		if !s.deferVAAPIRungLocked(r, "VAAPI DASH startup timed out", err) {
			s.gpuFailover.reject(r.spec.Accel, "hardware DASH startup timed out")
			s.log.Warn("hardware encoder startup timed out; retrying", "run", r.seq, "segment", r.startSeg)
		}
		r.proc = failedProc{Process: r.proc, err: err}
		stop = r.proc
		return
	}
	liveVideoCopy := s.liveInput && !s.archiveInput && r.spec.Decision.VideoCopy && r.spec.Info.Video() != nil
	if timeout <= 0 || (s.liveInput && !liveVideoCopy && r.decodeCorruption == nil) || s.closed || s.cur != r || r.finished || r.stopped || r.stalled {
		return
	}
	if liveVideoCopy {
		// Audio and muxer progress can continue while live video stops. Wait
		// for a positive frame counter before using it as a video clock.
		if w.at.IsZero() || r.paused || progress.Frame <= 0 || progress.Frame != w.frame {
			w.at, w.frame = now, progress.Frame
			return
		}
		if now.Sub(w.at) >= timeout {
			select {
			case <-r.proc.Done():
				return
			default:
			}
			err := fmt.Errorf("live video made no progress for %s", timeout)
			r.stalled = true
			s.log.Warn("stalled live video; reconnecting", "run", r.seq, "segment", r.next(), "timeout", timeout)
			r.proc = failedProc{Process: r.proc, err: err}
			stop = r.proc
		}
		return
	}
	// A subtitle request waiting on this run is a client waiting too.
	waiting := decodeFlowing || len(s.inflight) > 0 || s.subtitleDemandLocked(r.track) >= r.next()
	if w.at.IsZero() || !waiting || r.paused || progress.Frame > w.frame || (!decodeFlowing && progress.OutTime > w.out) || r.produced > w.segments {
		w.at = now
		w.frame = progress.Frame
		w.out = progress.OutTime
		w.segments = r.produced
		return
	}
	if burnPreload || now.Sub(w.at) < timeout {
		return
	}
	select {
	case <-r.proc.Done():
		return
	default:
	}
	err := fmt.Errorf("transcode: encoder made no progress for %s", timeout)
	if decodeFlowing && s.fallbackDecodeLocked(r, stalledDecodeFallback, err.Error()) {
		coolDownWatchdogDevice(r)
		stop = r.proc
		return
	}
	if s.liveInput {
		return
	}
	r.stalled = true
	s.log.Warn("stalled encoder; restarting", "run", r.seq, "segment", r.next(), "timeout", timeout)
	coolDownWatchdogDevice(r)
	r.proc = failedProc{Process: r.proc, err: err}
	stop = r.proc
}

// A timeout can come from the input, muxer or host. Keep the watchdog's
// playback recovery, but share a cooldown only with explicit device evidence.
func coolDownWatchdogDevice(r *run) {
	if r.stderr != nil && r.hardwareInit.failed(r.stderr.String()) {
		coolDownHardwareProcess(r.proc)
	}
}

// takeStallRetry caps even short-progress/repeated-stall cycles.
func (s *Session) takeStallRetry(now time.Time) bool {
	kept := s.stallRestarts[:0]
	for _, at := range s.stallRestarts {
		if now.Sub(at) < 2*time.Minute {
			kept = append(kept, at)
		}
	}
	s.stallRestarts = kept
	if len(kept) >= 3 {
		return false
	}
	s.stallRestarts = append(kept, now)
	return true
}

// burnPreloadGrace caps how long a text-burn run may stay frameless while its
// input is still being read.
const burnPreloadGrace = 4 * time.Minute
