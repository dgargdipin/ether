package sessions

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func admissionPolicyName(err error, remote bool, lookupDenied bool) string {
	var bedtime *core.ErrBedtime
	switch {
	case errors.As(err, &bedtime):
		return "bedtime"
	case errors.Is(err, core.ErrUnreleased):
		return "unreleased"
	case lookupDenied:
		return "content_policy"
	case remote:
		return "remote_access"
	default:
		return "access_policy"
	}
}

func admissionClientLabel(caps core.ClientCaps, device core.Device, protocol string) string {
	if p := strings.TrimSpace(caps.Product); p != "" {
		return p
	}
	if n := strings.TrimSpace(caps.DeviceName); n != "" {
		return n
	}
	if id := strings.TrimSpace(device.ID); id != "" {
		return id
	}
	return strings.TrimSpace(protocol)
}

func (b *Broker) emitAdmissionDenied(v *core.Viewer, key core.RatingKey, titleName string, caps core.ClientCaps, device core.Device, protocol string, lookupDenied bool, err error) {
	if b == nil || b.deps.DomainEvents == nil || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	var viewerID int64
	var username string
	if v != nil {
		viewerID = v.ID
		username = v.Username
	}
	titleKey := ""
	if key != 0 {
		titleKey = key.String()
	}
	reason := strings.TrimSpace(err.Error())
	if reason == "" {
		reason = "playback admission denied"
	}
	_ = b.deps.DomainEvents.PublishTyped(
		events.EventPlaybackAdmissionDenied,
		events.PlaybackAdmissionDeniedPayload{
			TitleKey:  titleKey,
			TitleName: titleName,
			ViewerID:  viewerID,
			Username:  username,
			Client:    admissionClientLabel(caps, device, protocol),
			Remote:    caps.Remote,
			Policy:    admissionPolicyName(err, caps.Remote, lookupDenied),
			Reason:    reason,
		},
		events.WithCorrelation(events.Correlation{
			ViewerID: viewerID,
			TitleID:  titleKey,
			DeviceID: device.ID,
		}),
	)
}

func (b *Broker) reportPlaybackFailure(ctx context.Context, stage string, req frontend.PlanRequest, title *core.Title, err error, requested time.Time) {
	if req.Viewer == nil || errors.Is(ctx.Err(), context.Canceled) || b.deps.DomainEvents == nil || req.Intent.Estimate || req.Intent.Queued || errors.Is(err, frontend.ErrSessionBusy) || !events.ReportablePlaybackFailure(ctx, req.Caps, err) {
		return
	}
	if req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding {
		err = frontend.ReportClientConversionRefusal(err, b.videoTranscodingOff())
	}
	caps := req.Caps
	caps.Protocol = req.Protocol
	caps.ClientAttemptID = cmp.Or(caps.ClientAttemptID, req.Intent.PlaybackID)
	caps.ClientID = cmp.Or(caps.ClientID, req.Device.ID)
	caps.DeviceName = cmp.Or(caps.DeviceName, req.Device.DeviceName)
	caps.Product = cmp.Or(caps.Product, req.Device.Product, req.Device.Client)
	caps.Platform = cmp.Or(caps.Platform, req.Device.Platform)
	if (title == nil || title.Key == 0) && req.Item != 0 && b.deps.StoredTitle != nil {
		stored, _ := b.deps.StoredTitle(ctx, req.Item)
		if stored != nil {
			title = stored
		}
		if stored != nil && errors.Is(err, core.ErrNotFound) {
			err = core.ErrPlaybackContentPolicy
			if frontend.PlaybackRatingBlocked(ctx, req.Viewer, title, b.deps.StoredTitle) {
				err = core.ErrContentRating
			}
		}
	}
	if title == nil && (req.Channel != "" || req.DirectLive != nil) {
		title = liveAttemptTitle(req)
	}
	b.deps.DomainEvents.PublishPlaybackAttemptFailure(ctx, stage, req.Viewer, req.Item, title, caps, err, err.Error(), requested)
}
