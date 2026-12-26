package transcode

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var errPauseDraining = errors.New("transcode: paused source reads are draining")

func (s *Session) releasePausedResources(now time.Time, after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.pausedAt.Load()
	if at == 0 || now.Sub(time.Unix(0, at)) < after || s.closed || s.stoppedAt.Load() != 0 ||
		s.liveInput || s.archiveInput || (s.proto != core.ProtocolHLS && s.proto != core.ProtocolDASH) || s.pauseReleased ||
		s.pendingStart || s.activitySnapshot(now).busy || s.encoder == nil || s.encoder.isSealed() {
		return
	}
	if !s.encoder.encoding.Load() && s.encoder.runs.Load() == 0 {
		return
	}
	s.releasePausedRunLocked("long player pause")
	s.log.Info("releasing encoder after long player pause")
}

// ReleaseAwayResources stops any running encoder and deletes buffered segment
// files once the shared session layer marks a paused session "away". A later
// media pull restarts encoding on the same representation via reservePausedRunLocked.
func (s *Session) ReleaseAwayResources() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stoppedAt.Load() != 0 || s.liveInput || s.archiveInput ||
		(s.proto != core.ProtocolHLS && s.proto != core.ProtocolDASH) {
		return
	}
	if !s.pauseReleased && !s.pendingStart && s.mediaReads.Load() == 0 &&
		s.encoder != nil && !s.encoder.isSealed() &&
		(s.encoder.encoding.Load() || s.encoder.runs.Load() > 0) {
		s.releasePausedRunLocked("away player pause")
		s.log.Info("releasing encoder for away session")
	}
	if s.mediaReads.Load() == 0 {
		s.pruneAwayBuffersLocked()
	}
}

func (s *Session) pruneAwayBuffersLocked() {
	landing := s.velaLanding
	holdLanding := !landing.until.IsZero() && s.m.now().Before(landing.until)
	for t, done := range s.done {
		if s.total == 0 && !s.isDASH() {
			s.listedLocked(t)
		}
		for n := range done {
			if s.inflightTracks[n][t] > 0 || (holdLanding && t == landing.track && n >= landing.first && n <= landing.last) {
				continue
			}
			if t == 0 && n < replayOpeningCount && s.replayKey != ([32]byte{}) {
				continue
			}
			if err := os.Remove(s.trackSegPath(t, n)); err == nil || errors.Is(err, os.ErrNotExist) {
				delete(done, n)
				delete(s.velaAliases, [2]int{t, n})
			}
		}
	}
}

// A reopened DASH tab can ask for init and a few media segments before
// reporting that it is paused. Keep those files and release the producer
// once its requests drain. A later media GET can restart on the same MPD.
func (s *Session) releasePausedDASHOpeningLocked() bool {
	if s.dash == nil || s.dash.pms || s.dash.played || s.startupSegment == 0 ||
		s.liveInput || s.archiveInput || s.info.Duration <= 0 || s.pausedAt.Load() == 0 ||
		s.closed || s.stoppedAt.Load() != 0 || s.pauseReleased || s.pendingStart ||
		s.encoder == nil || s.encoder.isSealed() || s.cur == nil || s.cur.finished || s.cur.stopped ||
		s.cur.produced == 0 || s.mediaReads.Load() != 0 || s.subtitleDemandLocked(s.cur.track) >= 0 {
		return false
	}
	s.releasePausedRunLocked("paused DASH opening")
	s.log.Info("releasing encoder after paused DASH opening")
	return true
}

func (s *Session) releasePausedRunLocked(reason string) {
	s.pauseRunLocked()
	s.resumeAt = -1
	// Fence off requests from before the release. Subsequent media demand
	// restarts on the same representation and media clock.
	s.movedBy = s.reqSeq + 1
	s.runSeq++
	s.stopRunForLocked(reason)
	s.releaseContinuationLocked()
	s.broadcastLocked()
}

func (s *Session) pauseRunLocked() {
	s.pauseReleased = true
	if input, ok := s.inputLease.(core.PausableEncoderInput); ok {
		s.pauseInputDrained = input.PauseInput()
	}
	// Process retirement continues to own its run tickets until Stop and
	// reaping finish. Only the persistent session reservation is dropped here.
	s.encoder.decisionEncoding(false)
	s.m.mu.Lock()
	s.m.notifySlotsLocked()
	s.m.mu.Unlock()
}

func (s *Session) pausedResourcesDrainedLocked() bool {
	if s.encoder.runs.Load() != 0 {
		return false
	}
	if s.reaping != nil {
		select {
		case <-s.reaping:
		default:
			return false
		}
	}
	return s.pausedInputDrainedLocked()
}

func (s *Session) pausedInputDrainedLocked() bool {
	if s.pauseInputDrained == nil {
		return true
	}
	select {
	case <-s.pauseInputDrained:
		return true
	default:
		return false
	}
}

// reservePausedRunLocked keeps the negotiated representation on its original
// clock. The requested media sequence already accounts for the frontend's
// offset, resume coordinates and any segments still buffered by the player.
func (s *Session) reservePausedRunLocked(ctx context.Context, sequence, segment int, encoding bool) error {
	if !s.pausedInputDrainedLocked() {
		return errPauseDraining
	}
	if encoding {
		if err := s.reserveMediaRunLocked(ctx, sequence, segment, false); err != nil {
			return err
		}
	}
	if input, ok := s.inputLease.(core.PausableEncoderInput); ok {
		input.ResumeInput()
	}
	s.pauseInputDrained = nil
	s.pauseReleased = false
	return nil
}
