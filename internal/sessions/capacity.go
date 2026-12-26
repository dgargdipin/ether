package sessions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func capacityError(err error) error {
	var delivery interface{ PlaybackDeliveryDetail() string }
	if errors.As(err, &delivery) && !errors.Is(err, core.ErrNotAvailable) {
		return &frontend.TranscodeCapacityError{RetryAfter: 5 * time.Second, Cause: err}
	}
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
	var delivery interface{ PlaybackDeliveryDetail() string }
	switch {
	case errors.As(err, &delivery):
		return delivery.PlaybackDeliveryDetail()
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

func (b *Broker) withSourceDecision(ctx context.Context, req frontend.PlanRequest, title *core.Title) context.Context {
	candidate := copyRequest(req)
	var decoderProfiles core.ClientCapabilityProfiles
	if p := candidate.Caps.Profiles; p != nil {
		decoderProfiles.Codecs = slices.DeleteFunc(slices.Clone(p.Codecs), func(c core.ClientCodecProfile) bool {
			return !strings.EqualFold(c.MediaType, "video") || len(c.Containers) != 0 || len(c.SubContainers) != 0
		})
	}
	return core.WithSourceDecision(ctx, core.SourceDecision{
		Options: candidate.Intent.Options,
		VideoCompatible: func(info core.MediaInfo, caps core.ClientCaps) bool {
			v := info.Video()
			return v == nil || profileRestrictions(&decoderProfiles, info, v.Codec, "", -1, caps)
		},
		Compatibility: func(info core.MediaInfo, res *core.Resolution, caps core.ClientCaps) core.Decision {
			request := candidate
			b.clearRememberedSDRViewport(ctx, &request.Intent.Options, res, title, candidate.Viewer.ID)
			request.Caps = caps
			request.Intent.Options.MaxWidth = 0
			request.Intent.Options.MaxHeight = 0
			request.Intent.Options.MaxBitrateKbps = 0
			decision, _ := b.decideTracks(&core.PlaySession{Info: info, Resolution: res}, &request)
			return decision
		},
		Decide: func(info core.MediaInfo, res *core.Resolution) core.Decision {
			probe := &core.PlaySession{Info: info, Resolution: res}
			request := candidate
			b.clearRememberedSDRViewport(ctx, &request.Intent.Options, res, title, candidate.Viewer.ID)
			if info.Estimated {
				d, _ := b.decideProfile(probe, request)
				return d
			}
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

func (b *Broker) withVideoCopyAdmission(ctx context.Context, req frontend.PlanRequest, title *core.Title, cap clientCapPolicy) context.Context {
	selection, _ := core.PlaybackSourceDecision(ctx)
	candidate := copyRequest(req)
	selection.CheckVideoCopy = func(ctx context.Context, ps *core.PlaySession) error {
		request := copyRequest(candidate)
		b.clearRememberedSDRViewport(ctx, &request.Intent.Options, ps.Resolution, title, candidate.Viewer.ID)
		request.Caps.NoVideoTranscode = true
		if err := b.selectPlanTracks(ctx, &request, title, ps); err != nil {
			return err
		}
		_, _, err := b.admitWithClientCap(ps, &request, cap, b.admitPlanDecision)
		return err
	}
	return core.WithSourceDecision(ctx, selection)
}

func (b *Broker) withOriginalSource(ctx context.Context, req frontend.PlanRequest, title *core.Title) context.Context {
	selection, ok := core.PlaybackSourceDecision(ctx)
	if !ok {
		selection.Options = req.Intent.Options
	}
	selection.DirectPlayCheck = func(info core.MediaInfo, release core.Release, caps core.ClientCaps) (string, bool) {
		request := req
		b.clearRememberedSDRViewport(ctx, &request.Intent.Options, &core.Resolution{Release: release}, title, req.Viewer.ID)
		request.Caps = caps
		if err := bindSourceTracks(&request.Intent, info); err != nil {
			return "", false
		}
		// Release estimates are only hints for ranking. Source preflight
		// and delivery both require the actual probed tracks.
		info.Estimated = false
		return "", b.allowsOriginalRuntime(info, request, velaImageSubtitleSeparate(info, request))
	}
	return core.WithSourceDecision(ctx, selection)
}

func (b *Broker) recordPlanLimit(ctx context.Context, viewer *core.Viewer, title *core.Title, caps core.ClientCaps, started time.Time) {
	b.recordAdmissionAttempt(ctx, viewer, title, caps, started, fmt.Errorf("%w: too many playback requests in progress", core.ErrStreamLimit))
}

func (b *Broker) recordAdmissionAttempt(ctx context.Context, viewer *core.Viewer, title *core.Title, caps core.ClientCaps, started time.Time, err error) {
	if recorder, ok := b.deps.Playback.(interface {
		NoteRefusedAttempt(context.Context, *core.User, *core.Title, core.ClientCaps, time.Time, error, string)
	}); ok {
		if reason := admissionRefusalReason(err); reason != "" {
			recorder.NoteRefusedAttempt(ctx, viewer, title, caps, started, err, reason)
		}
	}
}
