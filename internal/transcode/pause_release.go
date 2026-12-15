package transcode

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var errPauseDraining = errors.New("transcode: paused source reads are draining")

func (s *Session) releasePausedResources(now time.Time, after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.pausedAt.Load()
	if at == 0 || now.Sub(time.Unix(0, at)) < after || s.closed || s.stoppedAt.Load() != 0 ||
		s.liveInput || s.archiveInput || s.proto != core.ProtocolHLS || s.pauseReleased ||
		s.pendingStart || s.encoder == nil || s.encoder.isSealed() {
		return
	}
	if !s.encoder.encoding.Load() && s.encoder.runs.Load() == 0 {
		return
	}
	s.pauseRunLocked()
	s.resumeAt = -1
	// A segment already waiting when release begins cannot wake the run.
	// A player that needs more data retries through the original media URL.
	s.movedBy = s.reqSeq + 1
	s.runSeq++
	s.stopRunForLocked("long player pause")
	s.releaseContinuationLocked()
	s.broadcastLocked()
	s.log.Info("releasing encoder after long player pause")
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
