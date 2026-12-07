package sessions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func capacityError(err error) error {
	if errors.Is(err, transcode.ErrEncoderCapacity) {
		return &frontend.TranscodeCapacityError{RetryAfter: time.Second, Cause: err}
	}
	if errors.Is(err, transcode.ErrTooManyTranscodes) || errors.Is(err, transcode.ErrVAAPIToneCapacity) {
		return &frontend.TranscodeCapacityError{RetryAfter: 5 * time.Second, Cause: err}
	}
	var graphErr *transcode.GraphError
	if errors.As(err, &graphErr) {
		return &frontend.NoCompatiblePathError{
			RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "video", Reasons: []string{graphErr.Error()}}},
			Cause:         err,
		}
	}
	return err
}

func admissionRefusalReason(err error) string {
	var capacity *transcode.EncoderCapacityError
	switch {
	case errors.As(err, &capacity):
		msg := "the only video conversion slot is in use"
		if capacity.Running != 1 {
			msg = fmt.Sprintf("all %d video conversion slots in use", capacity.Running)
		}
		if len(capacity.Viewers) > 0 {
			msg += " (" + strings.Join(capacity.Viewers, ", ") + ")"
		}
		return msg
	case errors.Is(err, transcode.ErrEncoderCapacity), errors.Is(err, transcode.ErrVAAPIToneCapacity):
		return err.Error()
	case errors.Is(err, transcode.ErrTooManyTranscodes), errors.Is(err, frontend.ErrTranscodeCapacity):
		return "all video conversion slots in use"
	case errors.Is(err, core.ErrStreamLimit):
		return err.Error()
	default:
		return ""
	}
}

func (b *Broker) recordEncoderFailure(playID string, err error) error {
	if recorder, ok := b.deps.Playback.(interface{ NoteAdmissionRefusal(string, string) }); ok {
		if reason := admissionRefusalReason(err); reason != "" {
			recorder.NoteAdmissionRefusal(playID, reason)
		}
	}
	return capacityError(err)
}

func (b *Broker) withSourceDecision(ctx context.Context, req frontend.PlanRequest) context.Context {
	candidate := copyRequest(req)
	return core.WithSourceDecision(ctx, core.SourceDecision{
		Options: candidate.Intent.Options,
		Compatibility: func(info core.MediaInfo, res *core.Resolution, caps core.ClientCaps) core.Decision {
			request := candidate
			request.Caps = caps
			request.Intent.Options.MaxWidth = 0
			request.Intent.Options.MaxHeight = 0
			request.Intent.Options.MaxBitrateKbps = 0
			decision, _ := b.decideTracks(&core.PlaySession{Info: info, Resolution: res}, &request)
			return decision
		},
		Decide: func(info core.MediaInfo, res *core.Resolution) core.Decision {
			probe := &core.PlaySession{Info: info, Resolution: res}
			if info.Estimated {
				d, _ := b.decideProfile(probe, candidate)
				return d
			}
			request := candidate
			d, err := b.admitPlanDecision(probe, &request)
			if err != nil {
				// A forbidden video encode still qualifies the source for
				// replacement. Other rejected delivery paths stay rejected.
				if rejected, _ := b.decideProfile(probe, request); rejected.EncodesVideo(info) && rejected.Kind != "" {
					return rejected
				}
			}
			return d
		},
	})
}

func (b *Broker) recordPlanLimit(viewer *core.Viewer, title *core.Title, caps core.ClientCaps, started time.Time) {
	b.recordAdmissionAttempt(viewer, title, caps, started, fmt.Errorf("%w: too many playback requests in progress", core.ErrStreamLimit))
}

func (b *Broker) recordAdmissionAttempt(viewer *core.Viewer, title *core.Title, caps core.ClientCaps, started time.Time, err error) {
	if recorder, ok := b.deps.Playback.(interface {
		NoteRefusedAttempt(*core.User, *core.Title, core.ClientCaps, time.Time, string)
	}); ok {
		if reason := admissionRefusalReason(err); reason != "" {
			recorder.NoteRefusedAttempt(viewer, title, caps, started, reason)
		}
	}
}
