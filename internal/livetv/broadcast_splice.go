package livetv

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// A codec or stream-set change on a live input starves one elementary
// stream while the other keeps flowing. Waiting for the decoder to give up
// (ErrInputChanged) and only then reopening costs about a second of held
// picture. Instead, once one stream has starved for spliceOpenAfter, a
// candidate decoder opens on the same input at its live edge; the clock
// switches to it as soon as it has a picture while the old one is still
// starved (or reported the change). If the old decoder recovers first, the
// candidate closes again. The provider connection is the same shared tap.
//
// With decoder errors during the wait (a codec change floods them) the
// splice is quick; without, it waits out interleave jitter (a long-GOP
// stream's big keyframes can hold pictures back half a second).
const (
	spliceOpenAfter   = 200 * time.Millisecond
	spliceSwitchAfter = 250 * time.Millisecond
	quietOpenAfter    = 500 * time.Millisecond
	quietSwitchAfter  = 700 * time.Millisecond
	spliceRecovered   = time.Second
	spliceRetryAfter  = 2 * time.Second
	splicePoll        = 40 * time.Millisecond
)

type pumped struct {
	frame transcode.RawFrame
	err   error
}

type decoderPump struct {
	dec          transcode.Decoder
	ch           chan pumped
	cancel       context.CancelFunc
	held         *pumped // a candidate's first picture, kept until the switch
	opened       time.Time
	changeNoted  bool // debounce this decoder's selected-stream starvation signature
	forSlowVideo bool
}

func startPump(parent context.Context, dec transcode.Decoder) *decoderPump {
	ctx, cancel := context.WithCancel(parent)
	p := &decoderPump{dec: dec, ch: make(chan pumped), cancel: cancel, opened: time.Now()}
	go func() {
		for {
			frame, err := dec.Next(ctx)
			select {
			case p.ch <- pumped{frame, err}:
			case <-ctx.Done():
				frame.ReleaseVideo()
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *decoderPump) close() {
	if p != nil {
		p.cancel()
		if p.held != nil {
			p.held.frame.ReleaseVideo()
			p.held = nil
		}
		go p.dec.Close()
	}
}

type starving interface {
	StarvingErrors() (time.Duration, bool)
}

type slowLiveVideoRetrier interface {
	RetrySlowLiveVideo() (requested, hardwareTrial bool)
}

// pull is the next picture of the current decoder, splicing a live-edge
// candidate in when the current one starves.
func (d *providerBroadcastDecoder) pull(ctx context.Context) (transcode.RawFrame, error) {
	if d.reopen == nil {
		return d.currentDecoder().Next(ctx)
	}
	if d.cur == nil {
		d.cur = startPump(d.life, d.currentDecoder())
	}
	tick := time.NewTicker(splicePoll)
	defer tick.Stop()
	failed := d.cur.ch == nil
	for {
		if d.cand != nil && time.Since(d.cand.opened) >= steadyFirstFrameRejoin {
			d.cand.close()
			d.cand = nil
			if failed {
				return transcode.RawFrame{}, errSteadyStarved
			}
		}
		if !failed && d.cand == nil {
			if epoch := d.slowVideo.Swap(0); epoch == d.decodeEpoch.Load()+1 {
				if source, ok := d.cur.dec.(slowLiveVideoRetrier); ok {
					d.slowPending, d.hardwareTrial = source.RetrySlowLiveVideo()
				}
			}
			if d.slowPending && (d.slowAttempts == 0 || time.Since(d.lastCandidate) >= spliceRetryAfter) {
				d.lastCandidate = time.Now()
				d.slowAttempts++
				d.slowPending = !d.hardwareTrial && d.slowAttempts < 2
				open := d.reopen
				if d.reopenSlow != nil {
					open = func() (transcode.Decoder, error) { return d.reopenSlow(d.lastDecodedPTS) }
				}
				if dec, err := open(); err == nil {
					d.cand = startPump(d.life, dec)
					d.cand.forSlowVideo = true
				}
			}
		}
		// The outgoing pump may have queued pictures well ahead of playout.
		// Match the incoming PCM to its last queued tick, not the aired one.
		if d.cand != nil && d.cand.forSlowVideo && d.cand.held != nil && !failed {
			delta := d.cand.held.frame.SourcePTS - (d.lastDecodedPTS + d.frame)
			const tolerance = time.Second / 48000 // one sample of timestamp rounding
			switch {
			case delta < -tolerance:
				d.cand.held.frame.ReleaseVideo()
				d.cand.held = nil
			case delta <= tolerance:
				return d.switchPump(false, 0), nil
			}
		}
		var candidate chan pumped
		if d.cand != nil && d.cand.held == nil {
			candidate = d.cand.ch
		}
		select {
		case <-ctx.Done():
			return transcode.RawFrame{}, ctx.Err()
		case <-d.life.Done():
			return transcode.RawFrame{}, d.life.Err()
		case r := <-d.cur.ch:
			if r.err == nil {
				return r.frame, nil
			}
			if !errors.Is(r.err, transcode.ErrInputChanged) {
				return r.frame, r.err
			}
			// Even an early change belongs to this splice, not to a new
			// planner attempt. Keep the output clock and source grant alive.
			failed = true
			d.cur.ch = nil
			if d.cand != nil && d.cand.forSlowVideo && d.cand.held != nil && d.replayed(d.cand.held.frame) {
				d.cand.held.frame.ReleaseVideo()
				d.cand.held = nil
			}
			if d.cand != nil && d.cand.held != nil {
				return d.switchPump(true, 0), nil
			}
			if d.noteChange(d.cur) {
				return transcode.RawFrame{}, errSteadyChangeStorm
			}
		case r := <-candidate:
			if r.err != nil {
				storm := !d.cand.forSlowVideo && errors.Is(r.err, transcode.ErrInputChanged) && d.noteChange(d.cand)
				d.cand.close()
				d.cand = nil
				if storm {
					return transcode.RawFrame{}, errSteadyChangeStorm
				}
				if failed && !errors.Is(r.err, transcode.ErrInputChanged) {
					return transcode.RawFrame{}, r.err
				}
				continue
			}
			if r.frame.SourcePTSValid && (d.cand.forSlowVideo && !failed || !d.replayed(r.frame)) {
				d.cand.held = &r
				if d.cand.forSlowVideo && !failed {
					continue
				}
			} else {
				r.frame.ReleaseVideo()
			}
		case <-tick.C:
		}
		var starved time.Duration
		var errored bool
		if source, ok := d.currentDecoder().(starving); ok {
			starved, errored = source.StarvingErrors()
		}
		open, switchAfter := quietOpenAfter, quietSwitchAfter
		if errored {
			open, switchAfter = spliceOpenAfter, spliceSwitchAfter
		}
		switch {
		case d.cand != nil && d.cand.held != nil && (failed || !d.cand.forSlowVideo && starved >= switchAfter):
			// The replacement already has a usable picture. Count only
			// changes for which no decoder can deliver a new picture.
			return d.switchPump(failed, starved), nil
		case d.cand == nil && (failed || starved >= open) && time.Since(d.lastCandidate) >= spliceRetryAfter:
			d.lastCandidate = time.Now()
			if dec, err := d.reopen(); err == nil {
				d.cand = startPump(d.life, dec)
			} else if failed {
				return transcode.RawFrame{}, err
			}
		case d.cand != nil && !d.cand.forSlowVideo && !failed && starved == 0 && time.Since(d.cand.opened) >= spliceRecovered:
			d.cand.close()
			d.cand = nil
		}
	}
}

// switchPump preserves the output-facing decoder and its PCM clock.
func (d *providerBroadcastDecoder) switchPump(failed bool, starved time.Duration) transcode.RawFrame {
	reason := "stream change"
	if d.cand.forSlowVideo && !failed {
		reason = "decoder could not keep up with live video"
		if d.hardwareTrial {
			reason = "CPU could not keep up with live video"
		}
	}
	frame := d.cand.held.frame
	d.cand.held = nil
	d.cur.close()
	d.decoderMu.Lock()
	d.decoder = d.cand.dec
	d.decodeEpoch.Add(1)
	d.decoderMu.Unlock()
	d.cur, d.cand = d.cand, nil
	d.slowPending = false
	d.slowAttempts = 0
	d.planner.logger().Info("live input spliced to a new decoder", "input", d.sourceID, "reason", reason, "starved", starved, "confirmed", failed)
	return frame
}

// noteChange debounces repeated observations of the same failed selected
// streams on one decoder. Extra PIDs and PMT versions never enter this path:
// only starvation of the mapped video/audio or ErrInputChanged does. A new
// decoder failing again is a new event, even with the same codec signature.
func (d *providerBroadcastDecoder) noteChange(pump *decoderPump) bool {
	if pump.changeNoted {
		return false
	}
	pump.changeNoted = true
	pictures := d.decodedPairs.Load()
	productive := pictures > d.changePictures
	d.changePictures = pictures
	p := d.planner
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ladder.changed(d.sourceID, productive, p.s.o.Now())
}

// replayed reports a candidate picture this source already aired.
func (d *providerBroadcastDecoder) replayed(frame transcode.RawFrame) bool {
	if !frame.SourcePTSValid {
		return true
	}
	d.planner.mu.Lock()
	floor, seen := d.planner.lastAired[d.sourceID]
	d.planner.mu.Unlock()
	return seen && frame.SourcePTS <= floor && floor-frame.SourcePTS < steadyClockReset
}

// Close stops the current decoder and any candidate.
func (d *providerBroadcastDecoder) Close() error {
	if d.cancel != nil {
		d.cancel()
	}
	if d.reopen != nil {
		d.nextMu.Lock()
		defer d.nextMu.Unlock()
	}
	d.cand.close()
	if d.cur != nil {
		d.cur.cancel()
	}
	return d.currentDecoder().Close()
}
